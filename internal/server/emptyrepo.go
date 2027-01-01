package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
)

// Deleting a repository without restore points (#130 V4): the Storage
// page lists repositories whose backups were all deleted or expired
// (#126); what is left of them is their index and keys, and on a
// versioned bucket the old versions of everything deleted before. An
// administrator deletes it on the storage after confirming with password or
// two-factor code. The console checks again right before, under an
// exclusive repository lock, that no restore point is left in it (also
// none the console does not know), that no run uses it and that no agent
// using it has a clock the lock cannot be judged by (S29).

// errEmptyRepoGone: the repository is no longer listed without restore
// points (English catalog key).
var errEmptyRepoGone = errors.New("the repository is no longer listed without restore points; reload the page")

// errEmptyRepoInUse: a backup kept in the repository or a run using it
// (English catalog key).
var errEmptyRepoInUse = errors.New("the repository holds restore points again or a backup, copy or restore uses it right now")

// errEmptyRepoRecover: an interrupted files backup in the repository can
// still be recovered (#151; 0.75 review S3; English catalog key).
var errEmptyRepoRecover = errors.New("an interrupted backup in the repository can still be recovered; delete the repository after the recovery is done or dismissed, or 7 days after that backup")

// emptyRepoOf is the listed repository without restore points at url.
func (s *Store) emptyRepoOf(ctx context.Context, targetID int64, url string) (emptyRepo, error) {
	list, err := s.emptyRepos(ctx, targetID)
	if err != nil {
		return emptyRepo{}, err
	}
	for _, e := range list {
		if e.RepoURL == url {
			return e, nil
		}
	}
	return emptyRepo{}, errEmptyRepoGone
}

// emptyRepoInUse reports whether a run anywhere keeps a restore point in
// the repository or uses it right now (a shared repository is listed
// under each computer; a failed check counts as yes).
func (s *Store) emptyRepoInUse(ctx context.Context, url string) bool {
	var used bool
	if err := s.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM runs WHERE
			((repo_url=$1 OR source_repo_url=$1) AND status IN ('queued','running'))
			OR (repo_url=$1 AND status IN ('success','warning') AND snapshot_id<>'' AND NOT expired
				AND (kind IN `+backupRunKinds+` OR kind='vm-backup')))`, url).Scan(&used); err != nil {
		return true
	}
	return used
}

// emptyRepoRefusal says why the repository must not be deleted now.
func (s *Server) emptyRepoRefusal(ctx context.Context, t Target, url string) error {
	if why := vmDeleteRefusal(t); why != "" {
		return errors.New(why)
	}
	e, err := s.store.emptyRepoOf(ctx, t.ID, url)
	if err != nil {
		return err
	}
	if !e.RecoverUntil.IsZero() {
		return errEmptyRepoRecover
	}
	if s.store.emptyRepoInUse(ctx, url) {
		return errEmptyRepoInUse
	}
	if err := s.store.deleteBlocked(ctx, t.ID, url); err != nil {
		return err
	}
	return s.writerClockOff(ctx, url)
}

// consoleBackendOptions are the options the console opens t's storage
// with (targets with SSH key sign-in are not opened this way).
func consoleBackendOptions(t Target) backend.Options {
	return backend.Options{
		SFTPPassword: t.SFTPPassword, SFTPHostKey: t.SFTPHostKey,
		S3AccessKey: t.S3AccessKey, S3SecretKey: t.S3SecretKey, S3Region: t.S3Region, S3LockDays: t.S3LockDays,
		SMBPassword: t.SMBPassword, SMBDomain: t.SMBDomain,
		HardenedKey: t.HardenedKey, HardenedFingerprint: t.HardenedFingerprint,
		AzureKey: t.AzureKey, AzureSAS: t.AzureSAS, Uploads: t.Uploads,
	}
}

// handleEmptyRepoDelete serves POST /targets/{id}/repos/delete.
func (s *Server) handleEmptyRepoDelete(w http.ResponseWriter, r *http.Request, user string) {
	ctx := r.Context()
	id, _ := pathID(r)
	back := fmt.Sprintf("/targets/%d/backups", id)
	l := requestLanguage(r)
	t, err := s.store.GetTarget(ctx, id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if why := vmDeleteRefusal(t); why != "" {
		redirectErr(w, r, back, errors.New(l.T("The console cannot delete backups here: %s.", l.T(why))))
		return
	}
	url := r.FormValue("repo")
	if err := s.emptyRepoRefusal(ctx, t, url); err != nil {
		redirectErr(w, r, back, errors.New(errorIn(l, err)))
		return
	}
	if err := s.confirmAdmin(r); err != nil {
		redirectErr(w, r, back, errors.New(l.T(err.Error())))
		return
	}
	// Like deleting restore points: with four-eyes approval on, a second
	// user approves first.
	if s.needsApproval(w, r, back, "storage.repo_delete", t.ID, t.Name+": "+url, emptyRepoDelete{Repo: url}) {
		return
	}
	s.startEmptyRepoDelete(t, url, user, s.guard.ClientIP(r))
	redirectMsg(w, r, back, l.T("The repository is being deleted on the storage; the audit log shows the result."))
}

// emptyRepoDelete is the request of an approval to delete a repository
// without restore points.
type emptyRepoDelete struct {
	Repo string `json:"repo"`
}

// startEmptyRepoDelete deletes the repository at url on t in the
// background (deleteEmptyRepo checks it once more), for the user by (from
// the address remote).
func (s *Server) startEmptyRepoDelete(t Target, url, by, remote string) {
	_, _ = s.store.AppendAudit(context.Background(), by, "storage.repo_delete", fmt.Sprintf("%s on %s: deleting the repository without restore points", url, t.Name), remote)
	s.cleanups.Add(1)
	s.background.Add(1)
	go func() { // #nosec G118 -- background work that outlives the request on purpose
		defer s.cleanups.Done()
		defer s.background.Add(-1)
		cctx, cancel := context.WithTimeout(context.Background(), 12*time.Hour)
		defer cancel()
		detail, gone := s.deleteEmptyRepo(cctx, t, url)
		if gone {
			if _, err := s.store.db.Exec(cctx, `INSERT INTO repo_deletions(target_id, repo_url, deleted_by) VALUES($1,$2,$3)
				ON CONFLICT (target_id, repo_url) DO UPDATE SET deleted_at=now(), deleted_by=EXCLUDED.deleted_by`, t.ID, url, by); err != nil {
				s.log.Error("record the deleted repository", "repo", url, "err", err)
			}
		}
		_, _ = s.store.AppendAudit(cctx, by, "storage.repo_delete", fmt.Sprintf("%s on %s: %s", url, t.Name, detail), remote)
		s.log.Info("repository without restore points deleted", "repo", url, "target", t.Name, "result", detail)
	}()
}

// executeEmptyRepoDelete carries out an approved deletion of a repository
// without restore points.
func (s *Server) executeEmptyRepoDelete(ctx context.Context, a Approval) error {
	t, err := s.store.GetTarget(ctx, a.ObjectID)
	if err != nil {
		return err
	}
	var d emptyRepoDelete
	if err := json.Unmarshal(a.Payload, &d); err != nil {
		return err
	}
	if err := s.emptyRepoRefusal(ctx, t, d.Repo); err != nil {
		return err
	}
	s.startEmptyRepoDelete(t, d.Repo, a.RequestedBy, "")
	return nil
}

// deleteEmptyRepo deletes everything of the repository at url on t under
// an exclusive lock; gone reports that nothing is left.
func (s *Server) deleteEmptyRepo(ctx context.Context, t Target, url string) (detail string, gone bool) {
	// Once more right before: a backup may have started since.
	if err := s.emptyRepoRefusal(ctx, t, url); err != nil {
		return "not deleted: " + err.Error(), false
	}
	s.cache.drop(url)
	be, err := backend.Open(ctx, url, consoleBackendOptions(t))
	if err != nil {
		return "not deleted: " + err.Error(), false
	}
	r, err := repo.Open(ctx, be, repo.Password(t.RecoveryKey))
	var lock *repo.Lock
	switch {
	case errors.Is(err, repo.ErrNotInitialized):
		// Only leftovers without a config: nobody backs up into them.
		defer be.Close()
	case err != nil:
		_ = be.Close()
		return "not deleted: " + err.Error(), false
	default:
		defer r.Close() // closes the backend too
		lock, err = r.Lock(ctx, true, 2*time.Minute)
		if err != nil {
			return "not deleted: " + err.Error(), false
		}
	}
	unlock := func() {
		if lock != nil {
			_ = lock.Unlock()
			lock = nil
		}
	}
	defer unlock()
	// Restore points the console does not know (written by a backup it
	// has no run of): Find existing backups adds them; nothing is deleted.
	if sns, err := be.List(ctx, "snapshots"); err != nil {
		return "not deleted: " + err.Error(), false
	} else if len(sns) > 0 {
		return fmt.Sprintf("not deleted: the repository holds %d restore points the console does not know about; Find existing backups adds them", len(sns)), false
	}
	// Notes of an interrupted backup whose data prune still keeps (#151):
	// also those of a run the console does not know as recoverable.
	if r != nil {
		notes, _, err := r.RecoverNotes(ctx)
		if err != nil {
			return "not deleted: " + err.Error(), false
		}
		now := time.Now()
		for _, n := range notes {
			if !n.Expired(now) {
				return fmt.Sprintf("not deleted: an interrupted backup in the repository can still be recovered until %s", n.Written.Add(repo.RecoverGrace).Local().Format("2006-01-02 15:04")), false
			}
		}
	}
	names, err := be.List(ctx, "")
	if err != nil {
		return "not deleted: " + err.Error(), false
	}
	var failed, removed int
	var first error
	remove := func(n string) {
		if err := be.Remove(ctx, n); err != nil && !errors.Is(err, backend.ErrNotFound) {
			failed++
			if first == nil {
				first = err
			}
			return
		}
		removed++
	}
	for _, n := range names {
		if !strings.HasPrefix(n, "locks/") { // the own lock goes last
			remove(n)
		}
	}
	unlock()
	if locks, err := be.List(ctx, "locks"); err == nil {
		for _, n := range locks {
			remove(n) // locks left behind by crashed runs
		}
	}
	if failed > 0 {
		return fmt.Sprintf("deleted %d files; %d could not be deleted: %v", removed, failed, first), false
	}
	if dr, ok := be.(backend.DirRemover); ok {
		_ = dr.RemoveDirs(ctx)
	}
	detail = fmt.Sprintf("repository deleted (%d files)", removed)
	if backend.ImmutableLocation(url, t.S3LockDays) {
		return detail + "; the storage frees the space when the locks end", true
	}
	// Old versions of what was deleted before (#130): freed with it.
	if st, err := backend.FreeHiddenOf(ctx, be, true); err == nil && st.Removed > 0 {
		detail += fmt.Sprintf("; %d hidden old versions freed (%s)", st.Removed, humanBytes(uint64(max(st.Freed, 0))))
	}
	return detail, true
}

// repoHasBackups tells whether the console still keeps backups in the
// repository a run writes to (api.Run.RepoHasBackups). Rotating USB disks
// are left out: a new disk is empty on purpose.
func (s *Store) repoHasBackups(ctx context.Context, run *Run) (bool, error) {
	if run.TargetID == nil || run.RepoURL == "" || strings.HasPrefix(run.RepoURL, "usb://") {
		return false, nil
	}
	var has bool
	err := s.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM runs WHERE target_id=$1 AND repo_url=$2 AND id<>$3
		AND kind IN ('backup','image-backup','vm-backup','system-backup','copy','sql-backup','sql-log')
		AND status IN ('success','warning') AND snapshot_id<>'' AND NOT expired)`, *run.TargetID, run.RepoURL, run.ID).Scan(&has)
	return has, err
}
