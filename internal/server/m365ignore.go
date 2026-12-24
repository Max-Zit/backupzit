package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/m365"
)

// Single Microsoft 365 items that fail on every run — a damaged message, a
// file Microsoft does not hand out (#182). The agent reports the paths of
// such items with the run; on the run page the admin ignores them on later
// runs of the job. The agent then skips them (no download, no warning) and
// the run's message says once how many items were skipped as ignored, so
// nothing is left out silently. Only items a run of the job reported can be
// ignored, at most maxM365Ignored per job; with four-eyes approval on, a
// second user approves it like any other change that makes a job back up
// less. Entries stay when the item is gone from the tenant (harmless) until
// someone removes them on the job's edit page.

const (
	maxM365Ignored    = 1000
	m365IgnoreLabelMx = 300 // characters of the label kept
)

// Google Workspace jobs do the same with the same table and pages.

// itemIgnoreKind tells whether jobs of kind back up single items of a cloud
// service, which can be ignored when they fail on every run.
func itemIgnoreKind(kind string) bool { return kind == JobM365 || kind == JobGWS }

// M365Ignored is an item a Microsoft 365 job skips.
type M365Ignored struct {
	Key     string // the item's path in lower case
	Label   string // the path as reported, clipped
	AddedBy string
	AddedAt time.Time
}

// errM365NotIgnorable: not an item a run of the job reported.
var errM365NotIgnorable = errors.New("This item cannot be ignored: only single items a backup of the job could not read.")

// errM365IgnoreFull: the job ignores as many items as allowed.
var errM365IgnoreFull = errors.New("This job already ignores the maximum number of items (1000); remove some on the job's edit page first.")

// m365IgnoreKey validates an item path reported by an agent and returns
// its key, or "" when the path cannot be ignored.
func m365IgnoreKey(path string) string {
	if path == "" || len(path) > m365.MaxItemPath || !utf8.ValidString(path) || !strings.Contains(path, "/") {
		return ""
	}
	for _, r := range path {
		if unicode.IsControl(r) {
			return ""
		}
	}
	return strings.ToLower(path)
}

// m365IgnoreLabel is the readable label of an item path.
func m365IgnoreLabel(path string) string {
	if utf8.RuneCountInString(path) <= m365IgnoreLabelMx {
		return path
	}
	return string([]rune(path)[:m365IgnoreLabelMx-1]) + "…"
}

// M365Ignored lists the items a job skips, newest first.
func (s *Store) M365Ignored(ctx context.Context, jobID int64) ([]M365Ignored, error) {
	rows, err := s.db.Query(ctx, `SELECT item_key, label, added_by, added_at FROM m365_ignored WHERE job_id=$1 ORDER BY added_at DESC, item_key`, jobID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []M365Ignored
	for rows.Next() {
		var x M365Ignored
		if err := rows.Scan(&x.Key, &x.Label, &x.AddedBy, &x.AddedAt); err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

// m365IgnoreKeys are the keys the agent gets with a run.
func (s *Store) m365IgnoreKeys(ctx context.Context, jobID int64) ([]string, error) {
	rows, err := s.db.Query(ctx, `SELECT item_key FROM m365_ignored WHERE job_id=$1 ORDER BY item_key`, jobID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// addM365Ignored adds an item to a job's list; added is false when it is
// listed already.
func (s *Store) addM365Ignored(ctx context.Context, jobID int64, path, by string) (added bool, err error) {
	key := m365IgnoreKey(path)
	if key == "" {
		return false, errM365NotIgnorable
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// The job's row is locked so that two requests cannot both take the
	// last free place.
	var kind string
	if err := tx.QueryRow(ctx, `SELECT kind FROM jobs WHERE id=$1 FOR UPDATE`, jobID).Scan(&kind); err != nil {
		return false, err
	}
	if !itemIgnoreKind(kind) {
		return false, errM365NotIgnorable
	}
	var n int
	var listed bool
	if err := tx.QueryRow(ctx, `SELECT count(*), COALESCE(bool_or(item_key=$2), false) FROM m365_ignored WHERE job_id=$1`, jobID, key).Scan(&n, &listed); err != nil {
		return false, err
	}
	if listed {
		return false, nil
	}
	if n >= maxM365Ignored {
		return false, errM365IgnoreFull
	}
	if _, err := tx.Exec(ctx, `INSERT INTO m365_ignored(job_id, item_key, label, added_by) VALUES($1,$2,$3,$4)`, jobID, key, m365IgnoreLabel(path), by); err != nil {
		return false, err
	}
	return true, tx.Commit(ctx)
}

// removeM365Ignored takes an item off a job's list.
func (s *Store) removeM365Ignored(ctx context.Context, jobID int64, key string) (bool, error) {
	tag, err := s.db.Exec(ctx, `DELETE FROM m365_ignored WHERE job_id=$1 AND item_key=$2`, jobID, key)
	return tag.RowsAffected() > 0, err
}

// m365RunItems are the item paths a Microsoft 365 or Google Workspace
// backup run reported.
func m365RunItems(run Run) []string {
	if run.Kind != api.KindBackup || len(run.Details) == 0 {
		return nil
	}
	var d struct {
		api.M365Details
		GWS []string `json:"gws_item_errors"`
	}
	if json.Unmarshal(run.Details, &d) != nil {
		return nil
	}
	return append(d.ItemErrors, d.GWS...)
}

// m365ErrorLine is an error line of a run; Item is set for a single item
// the job may ignore on later runs.
type m365ErrorLine struct {
	Text    string
	Item    string
	Ignored bool
}

// m365ErrorLines splits the errors of a Microsoft 365 backup run into lines
// with the item each names (nil for other runs), also of a Google Workspace
// one. The run must be one of the job itself, not a copy.
func (s *Server) m365ErrorLines(ctx context.Context, run Run) []m365ErrorLine {
	items := m365RunItems(run)
	if len(items) == 0 || run.JobID == nil || len(run.Errors) == 0 {
		return nil
	}
	j, err := s.store.GetJob(ctx, *run.JobID)
	if err != nil || !itemIgnoreKind(j.Kind) {
		return nil
	}
	ignored := map[string]bool{}
	if keys, err := s.store.m365IgnoreKeys(ctx, j.ID); err == nil {
		for _, k := range keys {
			ignored[k] = true
		}
	}
	known := make(map[string]bool, len(items))
	for _, p := range items {
		if m365IgnoreKey(p) != "" {
			known[p] = true
		}
	}
	out := make([]m365ErrorLine, 0, len(run.Errors))
	for _, e := range run.Errors {
		l := m365ErrorLine{Text: e}
		// Item paths hold no ": " (names are cleaned of colons), the
		// error text after it may.
		if p, _, ok := strings.Cut(e, ": "); ok && known[p] {
			l.Item, l.Ignored = p, ignored[strings.ToLower(p)]
		}
		out = append(out, l)
	}
	return out
}

// m365IgnoreRequest is the payload of a four-eyes request to ignore an item.
type m365IgnoreRequest struct {
	Item string `json:"item"`
	By   string `json:"by"`
}

// handleM365Ignore serves POST /runs/{id}/m365-ignore: the item a run
// reported is skipped on later runs of its job.
func (s *Server) handleM365Ignore(w http.ResponseWriter, r *http.Request, user string) {
	id, err := pathID(r)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	run, err := s.store.GetRun(r.Context(), id)
	if errors.Is(err, ErrNotFound) {
		http.NotFound(w, r)
		return
	} else if err != nil {
		s.serverError(w, err)
		return
	}
	back := fmt.Sprintf("/runs/%d", id)
	item := r.FormValue("item")
	reported := false
	for _, p := range m365RunItems(run) {
		if p == item {
			reported = true
			break
		}
	}
	if !reported || run.JobID == nil || m365IgnoreKey(item) == "" {
		redirectErr(w, r, back, errM365NotIgnorable)
		return
	}
	j, err := s.store.GetJob(r.Context(), *run.JobID)
	if err != nil || !itemIgnoreKind(j.Kind) {
		redirectErr(w, r, back, errM365NotIgnorable)
		return
	}
	// Skipping an item backs up less: with four-eyes approval on, a second
	// user approves it.
	if s.needsApproval(w, r, back, "job."+j.Kind+"_ignore", j.ID, j.Name+": "+m365IgnoreLabel(item), m365IgnoreRequest{Item: item, By: user}) {
		return
	}
	added, err := s.store.addM365Ignored(r.Context(), j.ID, item, user)
	if err != nil {
		redirectErr(w, r, back, err)
		return
	}
	if added {
		s.audit(r, "job."+j.Kind+"_ignore", "job %d %s: %s ignored on later runs (from run %d)", j.ID, j.Name, m365IgnoreLabel(item), id)
	}
	redirectMsg(w, r, back, "Ignored: later runs of the job skip this item.")
}

// executeM365Ignore carries out an approved request to ignore an item.
func (s *Server) executeM365Ignore(ctx context.Context, a Approval) error {
	var p m365IgnoreRequest
	if err := json.Unmarshal(a.Payload, &p); err != nil {
		return err
	}
	_, err := s.store.addM365Ignored(ctx, a.ObjectID, p.Item, p.By)
	return err
}

// handleM365IgnoreRemove serves POST /jobs/{id}/m365-ignore-remove: later
// runs back up the item again.
func (s *Server) handleM365IgnoreRemove(w http.ResponseWriter, r *http.Request, _ string) {
	id, err := pathID(r)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	j, err := s.store.GetJob(r.Context(), id)
	if errors.Is(err, ErrNotFound) {
		http.NotFound(w, r)
		return
	} else if err != nil {
		s.serverError(w, err)
		return
	}
	back := fmt.Sprintf("/jobs/%d/edit#m365-ignored", id)
	key := r.FormValue("item")
	removed, err := s.store.removeM365Ignored(r.Context(), id, key)
	if err != nil {
		redirectErr(w, r, back, err)
		return
	}
	if removed {
		action := "job.m365_unignore"
		if j.Kind == JobGWS {
			action = "job.gws_unignore"
		}
		s.audit(r, action, "job %d %s: %s backed up again", id, j.Name, m365IgnoreLabel(key))
	}
	redirectMsg(w, r, back, "Removed: later runs back up this item again.")
}
