package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/fsutil"
	"github.com/max-zit/backupzit/internal/repo"
)

// Single files brought back over the API (0.84, asked for by FullZit): "somebody
// saved an empty version over Prices.xlsx". A connection needs a right of its
// own for it, off until an administrator allows it. It may look into a backup of
// files (names, never content) and restore named files into a new folder beside
// the original. It cannot choose where, overwrite anything or restore everything.
//
// To another computer (somebody got a new one) needs a second right, and an
// administrator approves the pair of computers for some days: the console does
// not know which computers belong together.

const (
	minNewFolderAgent = "0.84.0"
	maxFilePaths      = 50
	maxFilesPerHour   = 10
	maxFileBytes      = 5 << 30
	maxFileHits       = 100
	fileFindTime      = 20 * time.Second
	fileSumTime       = 60 * time.Second
	restorePairDays   = 7
	maxRestoreReason  = 300
)

var (
	errNoFileRight  = apiErr(http.StatusForbidden, "this connection may not look into backups or restore files: an administrator allows it when connecting FullZit")
	errNoPlainFiles = apiErr(http.StatusConflict, "only backups of files and folders (and copies of them) can be used here; restore others in the console")
	errSecretPath   = apiErr(http.StatusForbidden, "this folder holds secrets of BackupZit; an administrator restores it in the console")
)

// fileRun is the backup a call is about, after the checks of all three calls.
func (s *Server) fileRun(r *http.Request) (Run, apiCaller, error) {
	c, _ := r.Context().Value(apiCallerKey).(apiCaller)
	if !c.RestoreFiles || c.ConnectionID == nil {
		return Run{}, c, errNoFileRight
	}
	id, err := pathInt(r, "id")
	if err != nil {
		return Run{}, c, err
	}
	run, err := s.store.GetRun(r.Context(), id)
	if err != nil {
		return run, c, err
	}
	return run, c, s.plainFiles(r.Context(), run)
}

// plainFiles refuses every backup that is not one of files and folders of a
// computer.
func (s *Server) plainFiles(ctx context.Context, run Run) error {
	if run.Expired {
		return apiErr(http.StatusConflict, "backup run %d %s", run.ID, expiredBackupReason)
	}
	if run.SnapshotID == "" || run.Kind != api.KindBackup && run.Kind != api.KindCopy || s.store.sourceKind(ctx, run) != JobFiles {
		return errNoPlainFiles
	}
	return nil
}

// secretComps tells whether a path belongs to what BackupZit keeps secret.
func secretComps(comps []string) bool {
	return isConsoleConfigPath(comps) || fsutil.IsAgentConfigPath(comps) || consoleAnySecrets.isPath(comps)
}

type apiFile struct {
	Name     string     `json:"name"`
	Path     string     `json:"path"` // as the restore takes it
	Type     string     `json:"type"` // folder, file or other
	Size     uint64     `json:"size"`
	Modified *time.Time `json:"modified,omitempty"`
}

func fileOf(n *repo.Node, comps []string, windows bool) apiFile {
	f := apiFile{Name: n.Name, Path: agentSyntaxPath(comps, windows), Type: "other"}
	switch n.Type {
	case repo.NodeDir:
		f.Type = "folder"
	case repo.NodeFile:
		f.Type, f.Size = "file", n.Size
	}
	if !n.ModTime.IsZero() {
		t := n.ModTime.UTC()
		f.Modified = &t
	}
	return f
}

// fileOwner is the computer the files of a backup are from, 0 when nobody
// knows: a copy whose jobs are gone names only the computer that copied it.
func (s *Store) fileOwner(ctx context.Context, run Run) int64 {
	if run.Kind == api.KindCopy {
		src, ok := s.copySourceJob(ctx, run)
		if !ok {
			return 0
		}
		return src.AgentID
	}
	return run.AgentID
}

// fromWindows: the backup is of a Windows computer, also of a removed one.
func (s *Server) fromWindows(ctx context.Context, run Run) bool {
	a, err := s.store.agentAny(ctx, s.store.fileOwner(ctx, run))
	return err == nil && windowsOS(a.OS)
}

// apiPath splits a path the way the backup holds it. windows is the system of
// the computer it is from, not of the console: "C:\Users" is C/Users there and
// "\\nas\data" UNC/nas/data.
func apiPath(p string, windows bool) ([]string, error) {
	bad := apiErr(http.StatusBadRequest, "not a path: %.200q", p)
	if len(p) > 4096 || strings.ContainsRune(p, 0) {
		return nil, bad
	}
	var c []string
	unc := false
	if !windows && strings.Contains(p, `\`) {
		// The agent would take it for a folder separator.
		return nil, apiErr(http.StatusBadRequest, "a name with a backslash can only be restored in the console: %.200q", p)
	}
	if windows {
		p = strings.ReplaceAll(p, `\`, "/")
		unc = strings.HasPrefix(p, "//")
	}
	for _, x := range strings.Split(p, "/") {
		switch x {
		case "", ".":
		case "..":
			return nil, bad
		default:
			c = append(c, x)
		}
	}
	switch {
	case unc:
		c = append([]string{"UNC"}, c...)
	case windows && len(c) > 0 && len(c[0]) == 2 && c[0][1] == ':':
		c[0] = strings.ToUpper(c[0][:1])
	}
	return c, nil
}

func (s *Server) openFileRun(ctx context.Context, run Run) (*repo.Repository, *repo.Snapshot, error) {
	r, sn, err := s.fileSnapshot(context.WithoutCancel(ctx), run)
	if errors.Is(err, ErrBrowseLocal) {
		return nil, nil, apiErr(http.StatusConflict, "the backup is on a disk of a computer the console cannot read")
	}
	if err != nil {
		return nil, nil, apiErr(http.StatusConflict, "the backup cannot be read: %v", err)
	}
	return r, sn, nil
}

// handleAPIFiles serves GET /api/v1/runs/{id}/files: one folder.
func (s *Server) handleAPIFiles(_ http.ResponseWriter, r *http.Request) (any, error) {
	run, _, err := s.fileRun(r)
	if err != nil {
		return nil, err
	}
	win := s.fromWindows(r.Context(), run)
	comps, err := apiPath(r.URL.Query().Get("path"), win)
	if err != nil {
		return nil, err
	}
	if secretComps(comps) {
		return nil, errSecretPath
	}
	limit, offset := 500, 0
	for name, v := range map[string]*int{"limit": &limit, "offset": &offset} {
		if q := r.URL.Query().Get(name); q != "" {
			if *v, err = strconv.Atoi(q); err != nil || *v < 0 || name == "limit" && (*v < 1 || *v > 1000) {
				return nil, apiErr(http.StatusBadRequest, "limit is 1 to 1000, offset 0 or more")
			}
		}
	}
	repoR, sn, err := s.openFileRun(r.Context(), run)
	if err != nil {
		return nil, err
	}
	t, n, err := lookupNode(r.Context(), repoR, sn.Tree, comps)
	if err == nil && n != nil {
		if n.Type != repo.NodeDir || n.Subtree == nil {
			return nil, apiErr(http.StatusNotFound, "no such folder in the backup")
		}
		t, err = repoR.LoadTree(r.Context(), *n.Subtree)
	}
	if err != nil {
		return nil, apiErr(http.StatusNotFound, "no such folder in the backup")
	}
	files := []apiFile{}
	for i := min(offset, len(t.Nodes)); i < len(t.Nodes) && len(files) < limit; i++ {
		c := append(slices.Clone(comps), t.Nodes[i].Name)
		if !secretComps(c) {
			files = append(files, fileOf(&t.Nodes[i], c, win))
		}
	}
	return map[string]any{"run_id": run.ID, "path": agentSyntaxPath(comps, win), "total": len(t.Nodes), "offset": offset, "files": files}, nil
}

// handleAPIFilesFind serves GET /api/v1/runs/{id}/files/find.
func (s *Server) handleAPIFilesFind(_ http.ResponseWriter, r *http.Request) (any, error) {
	run, _, err := s.fileRun(r)
	if err != nil {
		return nil, err
	}
	name := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("name")))
	if len([]rune(name)) < 2 || len(name) > 255 {
		return nil, apiErr(http.StatusBadRequest, "name is a part of the name, 2 to 255 characters")
	}
	win := s.fromWindows(r.Context(), run)
	under, err := apiPath(r.URL.Query().Get("under"), win)
	if err != nil {
		return nil, err
	}
	if secretComps(under) {
		return nil, errSecretPath
	}
	repoR, sn, err := s.openFileRun(r.Context(), run)
	if err != nil {
		return nil, err
	}
	t, n, err := lookupNode(r.Context(), repoR, sn.Tree, under)
	if err == nil && n != nil {
		if n.Type != repo.NodeDir || n.Subtree == nil {
			return nil, apiErr(http.StatusNotFound, "no such folder in the backup")
		}
		t, err = repoR.LoadTree(r.Context(), *n.Subtree)
	}
	if err != nil {
		return nil, apiErr(http.StatusNotFound, "no such folder in the backup")
	}
	ctx, cancel := context.WithTimeout(r.Context(), fileFindTime)
	defer cancel()
	hits, complete := []apiFile{}, true
	var walk func(t *repo.Tree, at []string) bool
	walk = func(t *repo.Tree, at []string) bool {
		for i := range t.Nodes {
			x := &t.Nodes[i]
			c := append(slices.Clone(at), x.Name)
			if secretComps(c) {
				continue
			}
			if strings.Contains(strings.ToLower(x.Name), name) {
				if len(hits) == maxFileHits {
					complete = false
					return false
				}
				hits = append(hits, fileOf(x, c, win))
			}
			if x.Type != repo.NodeDir || x.Subtree == nil {
				continue
			}
			sub, err := repoR.LoadTree(ctx, *x.Subtree)
			if err != nil {
				complete = false // a folder that cannot be read, or the time is over
				if ctx.Err() != nil {
					return false
				}
				continue
			}
			if !walk(sub, c) {
				return false
			}
		}
		return true
	}
	walk(t, under)
	return map[string]any{"run_id": run.ID, "files": hits, "complete": complete}, nil
}

type apiFileRestore struct {
	Paths   []string `json:"paths"`
	AgentID int64    `json:"agent_id"`
	Reason  string   `json:"reason"`
}

// fileRestorePayload is what waits for an administrator.
type fileRestorePayload struct {
	TokenID int64    `json:"token_id"`
	RunID   int64    `json:"run_id"`
	AgentID int64    `json:"agent_id"`
	From    int64    `json:"from_agent"`
	Paths   []string `json:"paths"`
	Reason  string   `json:"reason"`
	// Pair: approving it also allows further restores from the one computer
	// to the other for some days.
	Pair bool `json:"pair,omitempty"`
	// OwnerMay: the administrator who connected FullZit may approve it: the
	// request comes from FullZit, not from them (not with four-eyes approval).
	OwnerMay bool `json:"owner_may,omitempty"`
}

// handleAPIFileRestore serves POST /api/v1/runs/{id}/files/restore.
func (s *Server) handleAPIFileRestore(w http.ResponseWriter, r *http.Request) (any, error) {
	var in apiFileRestore
	out, mail, err := s.apiFileRestore(r, &in)
	result := ""
	switch {
	case err != nil:
		result = "refused: " + err.Error()
	case out["run_id"] != nil:
		result = fmt.Sprintf("run %v", out["run_id"])
	default:
		result = fmt.Sprintf("waits for approval %v", out["approval_id"])
	}
	list := clip(strings.Join(in.Paths, "; "), 1500)
	s.audit(r, "api.files_restore", "backup %s to agent %d, reason %q: %s: %s", r.PathValue("id"), in.AgentID, clip(in.Reason, maxRestoreReason), list, result)
	if mail != nil {
		s.audit(r, "approval.request", "%s: %s", mail.Title(), mail.ObjectName)
		s.mailApproval(r.Context(), *mail)
	}
	if err != nil {
		return nil, err
	}
	if out["run_id"] == nil {
		writeJSON(w, http.StatusAccepted, out)
		return answered{}, nil
	}
	return out, nil
}

// answered is the result of a handler that wrote its answer itself.
type answered struct{}

func (s *Server) apiFileRestore(r *http.Request, in *apiFileRestore) (map[string]any, *Approval, error) {
	ctx := r.Context()
	dec := json.NewDecoder(io.LimitReader(r.Body, 512<<10))
	dec.DisallowUnknownFields() // no target, no "all": what is not known is not ignored
	decodeErr := dec.Decode(in)
	run, c, err := s.fileRun(r)
	if err != nil {
		return nil, nil, err
	}
	if decodeErr != nil {
		return nil, nil, apiErr(http.StatusBadRequest, "send {\"paths\": [\"...\"], \"agent_id\": N, \"reason\": \"...\"} and nothing else")
	}
	in.Reason = strings.Join(strings.Fields(in.Reason), " ")
	if in.Reason == "" || len(in.Reason) > maxRestoreReason || !noControlChars(in.Reason) {
		return nil, nil, apiErr(http.StatusBadRequest, "reason is required, at most %d characters", maxRestoreReason)
	}
	if len(in.Paths) == 0 || len(in.Paths) > maxFilePaths {
		return nil, nil, apiErr(http.StatusBadRequest, "name 1 to %d paths", maxFilePaths)
	}
	from := s.store.fileOwner(ctx, run)
	if from == 0 {
		return nil, nil, apiErr(http.StatusConflict, "nobody knows any more which computer this backup is from")
	}
	if in.AgentID == 0 {
		in.AgentID = from
	}
	other := in.AgentID != from
	if other && !c.RestoreOther {
		return nil, nil, apiErr(http.StatusForbidden, "this connection may restore files on the computer they are from only")
	}
	key := r.Header.Get("Idempotency-Key")
	if len(key) > 200 || strings.ContainsFunc(key, func(r rune) bool { return r < 0x21 || r > 0x7e }) {
		return nil, nil, apiErr(http.StatusBadRequest, "the Idempotency-Key has at most 200 visible ASCII characters")
	}
	win := s.fromWindows(ctx, run)
	for i, p := range in.Paths { // as the agent and the approver should read them
		c, err := apiPath(p, win)
		if err != nil {
			return nil, nil, err
		}
		in.Paths[i] = agentSyntaxPath(c, win)
	}
	b, _ := json.Marshal([]any{run.ID, in})
	sum := sha256.Sum256(b)
	request := hex.EncodeToString(sum[:])

	// One at a time: the limit, the key and the request belong together.
	s.fileRestoreMu.Lock()
	defer s.fileRestoreMu.Unlock()
	if key != "" {
		var old string
		var runID, approvalID *int64
		err := s.store.db.QueryRow(ctx, `SELECT request, run_id, approval_id FROM file_restores WHERE connection_id=$1 AND idem_key=$2 AND created_at > now() - interval '24 hours' ORDER BY id DESC LIMIT 1`,
			*c.ConnectionID, key).Scan(&old, &runID, &approvalID)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
		case err != nil:
			return nil, nil, err
		case old != request:
			return nil, nil, apiErr(http.StatusConflict, "this Idempotency-Key was used for a different request in the last 24 hours")
		case runID != nil:
			return map[string]any{"run_id": *runID}, nil, nil
		case approvalID != nil:
			return map[string]any{"approval_id": *approvalID}, nil, nil
		}
	}
	var n int
	if err := s.store.db.QueryRow(ctx, `SELECT count(*) FROM file_restores WHERE connection_id=$1 AND created_at > now() - interval '1 hour'`, *c.ConnectionID).Scan(&n); err != nil {
		return nil, nil, err
	}
	if n >= maxFilesPerHour {
		return nil, nil, apiErr(http.StatusTooManyRequests, "this connection restored %d times in the last hour, the most it may", maxFilesPerHour)
	}
	if err := s.checkFileRestore(r, run, in.Paths, in.AgentID, other); err != nil {
		return nil, nil, err
	}
	var waits bool
	if err := s.store.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM file_restores f JOIN approvals a ON a.id=f.approval_id WHERE f.connection_id=$1 AND f.request=$2 AND a.status='pending')`,
		*c.ConnectionID, request).Scan(&waits); err != nil {
		return nil, nil, err
	}
	if waits {
		return nil, nil, apiErr(http.StatusConflict, "the same restore already waits for approval")
	}
	p := fileRestorePayload{TokenID: c.TokenID, RunID: run.ID, AgentID: in.AgentID, From: from, Paths: in.Paths, Reason: in.Reason}
	if other {
		ok, err := s.store.restorePairAllowed(ctx, *c.ConnectionID, from, in.AgentID)
		if err != nil {
			return nil, nil, err
		}
		p.Pair = !ok
	}
	// The record comes first: its number is what an approval is about, so
	// that restores of several folders of one backup can wait together.
	var rec int64
	if err := s.store.db.QueryRow(ctx, `INSERT INTO file_restores(connection_id, idem_key, request) VALUES($1,$2,$3) RETURNING id`, *c.ConnectionID, key, request).Scan(&rec); err != nil {
		return nil, nil, err
	}
	undo := func() {
		if _, err := s.store.db.Exec(context.WithoutCancel(ctx), `DELETE FROM file_restores WHERE id=$1`, rec); err != nil {
			s.log.Error("api: record of a file restore", "err", err)
		}
	}
	if p.Pair || c.RestoreAsk && !other || s.store.fourEyes(ctx) {
		p.OwnerMay = !s.store.fourEyes(ctx)
		payload, _ := json.Marshal(p)
		a := Approval{Action: "files.restore", ObjectID: rec, RequestedBy: c.Owner, Payload: payload, ObjectName: s.fileRestoreName(ctx, p)}
		id, err := s.store.requestApproval(ctx, a)
		if err != nil {
			undo()
			return nil, nil, err
		}
		if _, err := s.store.db.Exec(ctx, `UPDATE file_restores SET approval_id=$2 WHERE id=$1`, rec, id); err != nil {
			return nil, nil, err
		}
		return map[string]any{"approval_id": id}, &a, nil
	}
	id, err := s.store.queueNewFolderRestore(ctx, run, in.AgentID, in.Paths, other)
	if err != nil {
		undo()
		return nil, nil, err
	}
	if _, err := s.store.db.Exec(ctx, `UPDATE file_restores SET run_id=$2 WHERE id=$1`, rec, id); err != nil {
		s.log.Error("api: record of a file restore", "run", id, "err", err)
	}
	return map[string]any{"run_id": id}, nil, nil
}

// fileRestoreName is the line an administrator decides on.
func (s *Server) fileRestoreName(ctx context.Context, p fileRestorePayload) string {
	name := func(id int64) string { return s.store.agentLabel(ctx, id) }
	list := clip(strings.Join(p.Paths[:min(3, len(p.Paths))], "; "), 400)
	if n := len(p.Paths) - 3; n > 0 {
		list += fmt.Sprintf(" and %d more", n)
	}
	where := name(p.From)
	if p.AgentID != p.From {
		where = fmt.Sprintf("%s → %s", name(p.From), name(p.AgentID))
		if p.Pair {
			where += fmt.Sprintf(" (approving allows further restores between these two for %d days)", restorePairDays)
		}
	}
	return fmt.Sprintf("%s: %s — FullZit: %s", where, list, p.Reason)
}

// checkFileRestore checks a request before anything waits or runs, and again
// when it is approved.
func (s *Server) checkFileRestore(r *http.Request, run Run, paths []string, agentID int64, other bool) error {
	ctx := r.Context()
	a, err := s.store.GetAgent(ctx, agentID)
	if errors.Is(err, ErrNotFound) {
		return apiErr(http.StatusNotFound, "agent %d not found", agentID)
	} else if err != nil {
		return err
	}
	if a.Recovery || a.UserMode {
		return apiErr(http.StatusConflict, "%s cannot restore files this way", a.Name())
	}
	if agentOlder(a, minNewFolderAgent) {
		return apiErr(http.StatusConflict, "the agent on %s (%s) cannot restore into a new folder yet; update it to %s or newer", a.Name(), a.Version, minNewFolderAgent)
	}
	if from, err := s.store.agentAny(ctx, s.store.fileOwner(ctx, run)); err != nil || other && osFamily(from.OS) != osFamily(a.OS) {
		return apiErr(http.StatusConflict, "both computers need the same kind of operating system")
	}
	win := s.fromWindows(ctx, run)
	var all [][]string
	var plain []string // the same for a console of any system
	for _, p := range paths {
		c, err := apiPath(p, win)
		if err != nil {
			return err
		}
		all, plain = append(all, c), append(plain, strings.Join(c, "/"))
	}
	if err := s.checkConsoleConfigRestore(r, run, plain); err != nil {
		return apiErr(http.StatusForbidden, "%s", err.Error())
	}
	if err := s.checkRestoreDestination(r, run.ID, agentID); err != nil {
		return apiErr(http.StatusForbidden, "%s", err.Error())
	}
	repoR, sn, err := s.openFileRun(ctx, run)
	if err != nil {
		return err
	}
	sctx, cancel := context.WithTimeout(ctx, fileSumTime)
	defer cancel()
	var folder []string
	var sum uint64
	for i, p := range paths {
		comps := all[i]
		if len(comps) < 2 {
			return apiErr(http.StatusBadRequest, "%.200q is not a file or folder below another one", p)
		}
		if secretComps(comps) {
			return errSecretPath
		}
		if up := comps[:len(comps)-1]; i == 0 {
			folder = up
		} else if !other && !slices.Equal(up, folder) {
			return apiErr(http.StatusBadRequest, "the paths of one call are in one folder; make a call for each folder")
		}
		_, n, err := lookupNode(sctx, repoR, sn.Tree, comps)
		if err != nil || n == nil {
			return apiErr(http.StatusNotFound, "%.200q is not in the backup (upper and lower case count)", p)
		}
		if err := sumNode(sctx, repoR, n, &sum); err != nil {
			return err
		}
	}
	return nil
}

// sumNode adds the size of a file or folder; more than maxFileBytes is refused.
func sumNode(ctx context.Context, r *repo.Repository, n *repo.Node, sum *uint64) error {
	if n.Type == repo.NodeFile {
		*sum += n.Size
	}
	if *sum > maxFileBytes {
		return apiErr(http.StatusRequestEntityTooLarge, "more than %d GB: restore it in the console", maxFileBytes>>30)
	}
	if n.Type != repo.NodeDir || n.Subtree == nil {
		return nil
	}
	t, err := r.LoadTree(ctx, *n.Subtree)
	if err != nil {
		if ctx.Err() != nil {
			return apiErr(http.StatusRequestEntityTooLarge, "too many files to look through: restore it in the console")
		}
		return apiErr(http.StatusConflict, "the backup cannot be read: %v", err)
	}
	for i := range t.Nodes {
		if err := sumNode(ctx, r, &t.Nodes[i], sum); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) restorePairAllowed(ctx context.Context, conn, from, to int64) (ok bool, err error) {
	err = s.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM restore_pairs WHERE connection_id=$1 AND from_agent=$2 AND to_agent=$3 AND expires_at > now())`, conn, from, to).Scan(&ok)
	return ok, err
}

// RestorePair is a pair of computers files may go between, for Settings.
type RestorePair struct {
	Conn, From, To   int64
	FromName, ToName string
	By               string
	Until            time.Time
}

// listRestorePairs returns the pairs that are allowed now.
func (s *Store) listRestorePairs(ctx context.Context) ([]RestorePair, error) {
	rows, err := s.db.Query(ctx, `SELECT p.connection_id, p.from_agent, p.to_agent, p.approved_by, p.expires_at FROM restore_pairs p WHERE p.expires_at > now() ORDER BY p.expires_at`)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (RestorePair, error) {
		var p RestorePair
		err := r.Scan(&p.Conn, &p.From, &p.To, &p.By, &p.Until)
		return p, err
	})
	for i := range out {
		out[i].FromName, out[i].ToName = s.agentLabel(ctx, out[i].From), s.agentLabel(ctx, out[i].To)
	}
	return out, err
}

// agentLabel is the name of an agent, also of a removed one.
func (s *Store) agentLabel(ctx context.Context, id int64) string {
	if a, err := s.agentAny(ctx, id); err == nil {
		return a.Name()
	}
	return fmt.Sprintf("agent %d", id)
}

// handleRestorePairEnd serves POST /settings/fullzit/{id}/pair-end.
func (s *Server) handleRestorePairEnd(w http.ResponseWriter, r *http.Request, _ string) {
	const back = "/settings/fullzit"
	ctx := r.Context()
	conn, _ := pathID(r)
	from, _ := strconv.ParseInt(r.PostFormValue("from"), 10, 64)
	to, _ := strconv.ParseInt(r.PostFormValue("to"), 10, 64)
	tag, err := s.store.db.Exec(ctx, `DELETE FROM restore_pairs WHERE connection_id=$1 AND from_agent=$2 AND to_agent=$3`, conn, from, to)
	if err != nil {
		s.serverError(w, err)
		return
	}
	if tag.RowsAffected() > 0 {
		s.audit(r, "connect.pair_end", "%s → %s", s.store.agentLabel(ctx, from), s.store.agentLabel(ctx, to))
	}
	redirectMsg(w, r, back, "FullZit must ask again before it restores between these computers.")
}

// queueNewFolderRestore queues the restore of files into a new folder.
func (s *Store) queueNewFolderRestore(ctx context.Context, b Run, agentID int64, paths []string, other bool) (int64, error) {
	where := api.RestoreBeside
	if other {
		where = api.RestoreElsewhere
	}
	var id int64
	err := s.db.QueryRow(ctx, `INSERT INTO runs(agent_id, job_id, kind, trigger, repo_url, target_id, paths, snapshot_id, restore_new, source_kind, source_ref)
		VALUES($1,$2,'restore','api',$3,$4,$5,$6,$7,$8,$9) RETURNING id`,
		agentID, b.JobID, b.RepoURL, b.TargetID, paths, b.SnapshotID, where, s.sourceKind(ctx, b), b.SourceRef).Scan(&id)
	return id, err
}

// addRestoreNew tells the agent to make a folder for the restore.
func (s *Server) addRestoreNew(ctx context.Context, run *Run, ar *api.Run) error {
	where := run.RestoreNew
	if where == "" {
		return nil
	}
	// An older agent would restore over the originals.
	a, err := s.store.GetAgent(ctx, run.AgentID)
	if err != nil {
		return err
	}
	if agentOlder(a, minNewFolderAgent) {
		return fmt.Errorf("the agent on %s (%s) cannot restore into a new folder; update it to %s or newer", a.Hostname, a.Version, minNewFolderAgent)
	}
	name := "Restored"
	if where == api.RestoreElsewhere {
		if from, err := s.store.agentAny(ctx, s.store.restoredFrom(ctx, run)); err == nil {
			name = safeFolderName(from.Name())
		}
	}
	ar.RestoreNew = &api.RestoreNew{Where: where, Name: fmt.Sprintf("%s %s (run %d)", name, s.clock().Format("2006-01-02 1504"), run.ID), MaxBytes: maxFileBytes}
	return nil
}

// restoredFrom is the agent whose backup a restore run reads.
func (s *Store) restoredFrom(ctx context.Context, run *Run) int64 {
	var id int64
	if err := s.db.QueryRow(ctx, `SELECT id FROM runs WHERE snapshot_id=$1 AND target_id IS NOT DISTINCT FROM $2 AND repo_url=$3 AND kind IN ('backup','copy') ORDER BY id LIMIT 1`,
		run.SnapshotID, run.TargetID, run.RepoURL).Scan(&id); err != nil {
		return 0
	}
	b, err := s.GetRun(ctx, id)
	if err != nil {
		return 0
	}
	return s.fileOwner(ctx, b)
}

func safeFolderName(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || strings.ContainsRune(`/\:*?"<>|`, r) {
			return '_'
		}
		return r
	}, clip(s, 60))
	if s = strings.Trim(s, " ."); s == "" {
		return "Restored"
	}
	return s
}

// executeFileRestore carries out an approved request, after the same checks:
// the connection may have been ended and the backup removed meanwhile.
func (s *Server) executeFileRestore(ctx context.Context, a Approval) error {
	r := new(http.Request).WithContext(ctx)
	approver := ""
	if u := currentUser(r); u != nil {
		approver = u.Username
	}
	var p fileRestorePayload
	if err := json.Unmarshal(a.Payload, &p); err != nil {
		return err
	}
	other := p.AgentID != p.From
	var conn *int64
	var files, elsewhere bool
	owner, err := scanUserWith(s.store.db.QueryRow(ctx, `SELECT `+prefixed("u.", userCols)+`, t.connection_id, t.restore_files, t.restore_other FROM api_tokens t JOIN users u ON u.id=t.user_id
		WHERE t.id=$1 AND NOT u.disabled AND (t.expires_at IS NULL OR t.expires_at > now())`, p.TokenID), &conn, &files, &elsewhere)
	if err != nil || conn == nil || !files || other && !elsewhere || !roleCan(owner.Role, PermUsers) {
		return errors.New("the FullZit connection was ended or may no longer restore files")
	}
	if err := s.tokenOwnerFit(ctx, owner); err != nil {
		return err
	}
	run, err := s.store.GetRun(ctx, p.RunID)
	if err != nil {
		return errors.New("the backup is gone")
	}
	if err := s.plainFiles(ctx, run); err != nil {
		return err
	}
	if s.store.fileOwner(ctx, run) != p.From {
		return errors.New("the backup belongs to another computer now")
	}
	if err := s.checkFileRestore(asOperator(r), run, p.Paths, p.AgentID, other); err != nil {
		return err
	}
	if other && p.Pair {
		if _, err := s.store.db.Exec(ctx, `INSERT INTO restore_pairs(connection_id, from_agent, to_agent, approved_by, expires_at) VALUES($1,$2,$3,$4, now()+make_interval(days => $5))
			ON CONFLICT (connection_id, from_agent, to_agent) DO UPDATE SET approved_by=EXCLUDED.approved_by, expires_at=EXCLUDED.expires_at`, *conn, p.From, p.AgentID, approver, restorePairDays); err != nil {
			return err
		}
	}
	id, err := s.store.queueNewFolderRestore(ctx, run, p.AgentID, p.Paths, other)
	if err != nil {
		return err
	}
	_, err = s.store.db.Exec(ctx, `UPDATE file_restores SET run_id=$2 WHERE approval_id=$1`, a.ID, id)
	return err
}

// asOperator is r with the rights of the connection: approving does not turn
// its request into one of an administrator, who may restore more.
func asOperator(r *http.Request) *http.Request {
	u := User{Username: "FullZit", Role: "operator"}
	return r.WithContext(context.WithValue(r.Context(), userCtxKey, &u))
}

// RestorePaths are all files of a request to restore them, for the approver.
func (a Approval) RestorePaths() []string {
	var p fileRestorePayload
	if a.Action != "files.restore" || json.Unmarshal(a.Payload, &p) != nil {
		return nil
	}
	return p.Paths
}

// handleAPIApproval serves GET /api/v1/approvals/{id}: the state of a request
// this connection made, and the run it started.
func (s *Server) handleAPIApproval(_ http.ResponseWriter, r *http.Request) (any, error) {
	c, _ := r.Context().Value(apiCallerKey).(apiCaller)
	id, err := pathInt(r, "id")
	if err != nil {
		return nil, err
	}
	if c.ConnectionID == nil {
		return nil, ErrNotFound
	}
	var status, note string
	var requested time.Time
	var decided *time.Time
	var runID *int64
	s.store.expireApprovals(r.Context())
	err = s.store.db.QueryRow(r.Context(), `SELECT a.status, a.note, a.requested_at, a.decided_at, f.run_id FROM file_restores f JOIN approvals a ON a.id=f.approval_id
		WHERE f.approval_id=$1 AND f.connection_id=$2`, id, *c.ConnectionID).Scan(&status, &note, &requested, &decided, &runID)
	if err != nil {
		return nil, notFound(err)
	}
	out := map[string]any{"id": id, "status": status, "requested_at": requested.UTC(), "expires_at": requested.Add(approvalTTL).UTC()}
	if decided != nil {
		out["decided_at"] = decided.UTC()
	}
	if note != "" {
		out["note"] = note
	}
	if runID != nil {
		out["run_id"] = *runID
	}
	return out, nil
}

func (s *Server) registerAPIFiles(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/runs/{id}/files", s.api(PermView, s.handleAPIFiles))
	mux.HandleFunc("GET /api/v1/runs/{id}/files/find", s.api(PermView, s.handleAPIFilesFind))
	mux.HandleFunc("POST /api/v1/runs/{id}/files/restore", s.api(PermRestore, s.handleAPIFileRestore))
	mux.HandleFunc("GET /api/v1/approvals/{id}", s.api(PermView, s.handleAPIApproval))
}
