package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
)

// Delete hidden old versions (#130 V3): on an S3 bucket that keeps versions,
// deletes before 0.71 (or while the key could not read the bucket's
// versioning setting) only added delete markers, so the data of deleted
// backups still takes space as old versions nobody sees. Per S3 target an
// administrator counts them (preview) and deletes them after confirming
// with password or two-factor code. Only objects below the repositories of
// the target that have no current version are touched, never a version an
// Object Lock retention or legal hold protects (backend.FreeHidden), never
// on a target written with immutability (there they are the point-in-time
// view), and each repository is held with an exclusive lock meanwhile.

// freeingTargets are the targets whose hidden versions are being freed.
var freeingTargets sync.Map

// hiddenRefusal says why hidden versions cannot be freed on t ("" when
// they can). The texts are English catalog keys.
func hiddenRefusal(t Target) string {
	switch {
	case t.Kind != "s3":
		return "only S3 storage keeps hidden versions"
	case t.S3LockDays > 0:
		return "the storage keeps backups immutable (Object Lock): there the old versions recover deleted backups, and the bucket's lifecycle rules free them when the locks end"
	case t.AgentsOnly:
		return "the storage is reachable by agents only"
	}
	return ""
}

// belowTarget reports whether the repository location u lies in a folder
// below the location of t (same endpoint and bucket).
func belowTarget(t Target, u string) bool {
	tu, err := url.Parse(t.URL)
	if err != nil {
		return false
	}
	ru, err := url.Parse(u)
	if err != nil || ru.Scheme != tu.Scheme || ru.Host != tu.Host {
		return false
	}
	base := strings.Trim(tu.Path, "/") + "/"
	p := strings.Trim(ru.Path, "/")
	return strings.HasPrefix(p, base) && len(p) > len(base)
}

// targetRepoURLs lists the repositories below t that backups, copies or
// the console backup wrote.
func (s *Store) targetRepoURLs(ctx context.Context, t Target) ([]string, error) {
	rows, err := s.db.Query(ctx, `SELECT DISTINCT repo_url FROM runs WHERE target_id=$1 AND repo_url<>''`, t.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	seen := map[string]bool{consoleRepoURL(t): true}
	for rows.Next() {
		var u string
		if err := rows.Scan(&u); err != nil {
			return nil, err
		}
		seen[u] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var out []string
	for u := range seen {
		if belowTarget(t, u) {
			out = append(out, u)
		}
	}
	sort.Strings(out)
	return out, nil
}

// hiddenSummary adds up what FreeHidden found or did in the repositories.
type hiddenSummary struct {
	Repos    int
	Objects  int
	Versions int
	Bytes    int64
	LockOn   bool
	Removed  int
	Freed    int64
	Locked   int
	Skipped  int
	Failed   int
	Errors   []string // per repository: location: error
	// LockReason is the storage's answer for the first version it
	// refused to delete because of a lock (in Locked).
	LockReason string
	Notes      []string // per repository skipped on purpose: location: why
}

// Size and FreedSize are the sizes for people.
func (h hiddenSummary) Size() string      { return humanBytes(uint64(max(h.Bytes, 0))) }
func (h hiddenSummary) FreedSize() string { return humanBytes(uint64(max(h.Freed, 0))) }

func (h *hiddenSummary) add(st backend.HiddenStats) {
	h.Objects += st.Objects
	h.Versions += st.Versions
	h.Bytes += st.Bytes
	h.LockOn = h.LockOn || st.LockOn
	h.Removed += st.Removed
	h.Freed += st.Freed
	h.Locked += st.Locked
	h.Skipped += st.Skipped
	h.Failed += st.Failed
	if h.LockReason == "" && st.LockErr != nil {
		h.LockReason = st.LockErr.Error()
	}
}

// hiddenPreviewTimeout bounds counting on the page.
const hiddenPreviewTimeout = 5 * time.Minute

// previewHidden counts the hidden versions below the repositories of t.
func (s *Server) previewHidden(ctx context.Context, t Target) (hiddenSummary, error) {
	urls, err := s.store.targetRepoURLs(ctx, t)
	if err != nil {
		return hiddenSummary{}, err
	}
	var sum hiddenSummary
	for _, u := range urls {
		st, err := s.hiddenIn(ctx, t, u, false)
		if err != nil {
			sum.Errors = append(sum.Errors, u+": "+err.Error())
			continue
		}
		sum.add(st)
		if st.Objects > 0 {
			sum.Repos++
		}
	}
	return sum, nil
}

// errNoConsoleKey: the console backup repository opens with the console
// backup key only, and this console has none (it never made a console
// backup with 0.70 or newer): that repository is skipped.
var errNoConsoleKey = errors.New("skipped: the console backup key is not set on this console (it is made with the first console backup)")

// openHiddenRepo opens the repository at u below t for its exclusive lock:
// with the storage's recovery key, the console backup repository with the
// console backup key (0.70 and newer). One made before, which a console
// backup has not replaced yet, still opens with the recovery key. Without
// a console backup key a console backup repository that does not open
// with the recovery key is skipped (errNoConsoleKey).
func (s *Server) openHiddenRepo(ctx context.Context, t Target, u string, be backend.Backend) (*repo.Repository, error) {
	if u != consoleRepoURL(t) {
		return repo.Open(ctx, be, repo.Password(t.RecoveryKey))
	}
	var key string
	haveKey := s.store.GetSetting(ctx, settingConsoleKey, &key) == nil && len(key) >= 32
	if haveKey {
		r, err := repo.Open(ctx, be, repo.Password(key))
		if !errors.Is(err, repo.ErrWrongPassword) && !errors.Is(err, repo.ErrNotEncrypted) {
			return r, err
		}
	}
	r, err := repo.Open(ctx, be, repo.Password(t.RecoveryKey))
	if !haveKey && (errors.Is(err, repo.ErrWrongPassword) || errors.Is(err, repo.ErrPasswordRequired)) {
		return nil, errNoConsoleKey
	}
	return r, err
}

// hiddenIn counts (or with remove frees) the hidden versions of one
// repository; freeing holds the repository's exclusive lock.
func (s *Server) hiddenIn(ctx context.Context, t Target, u string, remove bool) (backend.HiddenStats, error) {
	be, err := backend.Open(ctx, u, consoleBackendOptions(t))
	if err != nil {
		return backend.HiddenStats{}, err
	}
	if !remove {
		defer be.Close()
		return backend.FreeHiddenOf(ctx, be, false)
	}
	r, err := s.openHiddenRepo(ctx, t, u, be)
	switch {
	case errors.Is(err, repo.ErrNotInitialized):
		// The repository itself was deleted: only its old versions are
		// left, and nobody backs up into it.
		defer be.Close()
	case err != nil:
		_ = be.Close()
		return backend.HiddenStats{}, err
	default:
		defer r.Close() // closes the backend too
		lock, err := r.Lock(ctx, true, 2*time.Minute)
		if err != nil {
			return backend.HiddenStats{}, err
		}
		defer func() { _ = lock.Unlock() }()
	}
	return backend.FreeHiddenOf(ctx, be, true)
}

// handleHiddenVersionsPage serves GET /targets/{id}/versions.
func (s *Server) handleHiddenVersionsPage(w http.ResponseWriter, r *http.Request, user string) {
	id, _ := pathID(r)
	t, err := s.store.GetTarget(r.Context(), id)
	if err != nil || t.Kind != "s3" {
		http.NotFound(w, r)
		return
	}
	s.render(w, r, "target_versions", pageData{Title: "Delete hidden old versions", Nav: "targets", User: user, Data: map[string]any{
		"Target": t, "Refusal": hiddenRefusal(t)}})
}

// handleHiddenVersions serves POST /targets/{id}/versions: without a
// confirmation it counts the hidden versions and shows them with the
// confirmation form; with it, it frees them in the background.
func (s *Server) handleHiddenVersions(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	id, _ := pathID(r)
	back := fmt.Sprintf("/targets/%d/versions", id)
	l := requestLanguage(r)
	t, err := s.store.GetTarget(ctx, id)
	if err != nil || t.Kind != "s3" {
		http.NotFound(w, r)
		return
	}
	if why := hiddenRefusal(t); why != "" {
		redirectErr(w, r, back, errors.New(l.T(why)))
		return
	}
	if r.FormValue("confirm") != "1" {
		pctx, cancel := context.WithTimeout(ctx, hiddenPreviewTimeout)
		defer cancel()
		sum, err := s.previewHidden(pctx, t)
		if err != nil {
			redirectErr(w, r, back, err)
			return
		}
		s.render(w, r, "target_versions", pageData{Title: "Delete hidden old versions", Nav: "targets", User: user, Data: map[string]any{
			"Target": t, "Preview": sum}})
		return
	}
	if err := s.confirmAdmin(r); err != nil {
		redirectErr(w, r, back, errors.New(l.T(err.Error())))
		return
	}
	// Like deleting restore points: with four-eyes approval on, a second
	// user approves first.
	if s.needsApproval(w, r, back, "storage.free_versions", t.ID, t.Name, nil) {
		return
	}
	if err := s.startFreeHidden(ctx, t, user, s.guard.ClientIP(r)); err != nil {
		redirectErr(w, r, back, errors.New(l.T(err.Error())))
		return
	}
	redirectMsg(w, r, "/targets", l.T("Hidden versions are being freed on the storage; the audit log shows the result."))
}

// errHiddenBusy: freeing already runs on the target. English catalog key.
var errHiddenBusy = errors.New("Hidden versions are already being freed on this storage; the audit log shows the result.")

// startFreeHidden frees the hidden versions of t in the background, for
// the user by (from the address remote).
func (s *Server) startFreeHidden(ctx context.Context, t Target, by, remote string) error {
	if _, busy := freeingTargets.LoadOrStore(t.ID, true); busy {
		return errHiddenBusy
	}
	_, _ = s.store.AppendAudit(ctx, by, "storage.free_versions", t.Name+": freeing hidden versions", remote)
	s.cleanups.Add(1)
	s.background.Add(1)
	go func() { // #nosec G118 -- background work that outlives the request on purpose
		defer s.cleanups.Done()
		defer s.background.Add(-1)
		defer freeingTargets.Delete(t.ID)
		cctx, cancel := context.WithTimeout(context.Background(), 12*time.Hour)
		defer cancel()
		detail := s.freeHidden(cctx, t)
		_, _ = s.store.AppendAudit(cctx, by, "storage.free_versions", t.Name+": "+detail, remote)
		s.log.Info("hidden versions freed", "target", t.Name, "result", detail)
	}()
	return nil
}

// executeFreeHidden carries out an approved "Delete hidden old versions".
func (s *Server) executeFreeHidden(ctx context.Context, a Approval) error {
	t, err := s.store.GetTarget(ctx, a.ObjectID)
	if err != nil {
		return err
	}
	if why := hiddenRefusal(t); why != "" {
		return errors.New(why)
	}
	return s.startFreeHidden(ctx, t, a.RequestedBy, "")
}

// freeHidden frees the hidden versions of every repository of t and
// describes the result for the audit log.
func (s *Server) freeHidden(ctx context.Context, t Target) string {
	urls, err := s.store.targetRepoURLs(ctx, t)
	if err != nil {
		return "not freed: " + err.Error()
	}
	var sum hiddenSummary
	for _, u := range urls {
		// Like deleting backups: not while retention is paused after a
		// suspicious backup, a VM runs from the repository or an agent's
		// clock makes its locks unreliable (S29).
		if err := s.store.deleteBlocked(ctx, t.ID, u); err != nil {
			sum.Errors = append(sum.Errors, u+": "+err.Error())
			continue
		}
		if err := s.writerClockOff(ctx, u); err != nil {
			sum.Errors = append(sum.Errors, u+": "+err.Error())
			continue
		}
		s.cache.drop(u)
		st, err := s.hiddenIn(ctx, t, u, true)
		if errors.Is(err, errNoConsoleKey) {
			sum.Notes = append(sum.Notes, u+": "+err.Error())
			continue
		}
		sum.add(st)
		if st.Removed > 0 {
			sum.Repos++
		}
		if err == nil && st.Err != st.LockErr {
			err = st.Err // a lock refusal is named with the kept versions
		}
		if err != nil {
			sum.Errors = append(sum.Errors, u+": "+err.Error())
		}
	}
	detail := fmt.Sprintf("freed %d old versions and delete markers (%s) in %d repositories", sum.Removed, sum.FreedSize(), sum.Repos)
	if sum.Locked > 0 {
		detail += fmt.Sprintf("; %d versions kept: an Object Lock retention or legal hold protects them", sum.Locked)
		if sum.LockReason != "" {
			detail += " (the storage answered: " + sum.LockReason + ")"
		}
	}
	if sum.Skipped > 0 {
		detail += fmt.Sprintf("; %d files left alone (in use again, or the storage did not answer)", sum.Skipped)
	}
	if sum.Failed > 0 {
		detail += fmt.Sprintf("; %d deletes refused by the storage", sum.Failed)
	}
	if len(sum.Notes) > 0 {
		detail += "; " + strings.Join(sum.Notes, "; ")
	}
	if len(sum.Errors) > 0 {
		detail += "; problems: " + strings.Join(sum.Errors, "; ")
	}
	return detail
}
