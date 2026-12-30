package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
)

// A backup that fails or is cut off (cancelled, the agent stopped, the
// storage full) leaves packs that no snapshot uses, and on disks, shares
// and SFTP temporary files of the save it was in. Retention frees the packs
// only when it removes a backup, which may be weeks away, and nothing
// removed the temporary files. So the agent remembers per repository that
// a backup to it did not finish, and after the next successful backup
// there it frees what no backup uses, under its own exclusive lock (0.72,
// idea from gtawelt, #143). It never touches data a backup uses (the same
// prune as retention, but it only deletes packs no backup uses and
// rewrites none), skips immutable storage (deleting there only hides the
// data until its locks end), and runs only when the console allows it
// (api.Run.AutoPrune: no agent of the repository with a clock its locks
// cannot be judged by, S29; retention not paused). Temporary files older
// than a day are swept at most once a day per repository, under the same
// lock.

const (
	// autoPruneRetry: a failed automatic prune is tried again after this.
	autoPruneRetry = 24 * time.Hour
	// sweepEvery and sweepAge: temporary files are swept at most this
	// often per repository, and only those older than sweepAge.
	sweepEvery = 24 * time.Hour
	sweepAge   = 24 * time.Hour
)

// repoMark is what the agent remembers about one repository.
type repoMark struct {
	// Running are backups to it this process started and did not finish:
	// left in the file by a process that stopped, they count as cut off.
	Running []int64 `json:"running,omitempty"`
	// FailedAt is when a backup to it last failed or was cut off; zero
	// once what it left was freed.
	FailedAt time.Time `json:"failed_at,omitzero"`
	// TriedAt is when an automatic prune last failed.
	TriedAt time.Time `json:"tried_at,omitzero"`
	// SweptAt is when its temporary files were last swept.
	SweptAt time.Time `json:"swept_at,omitzero"`
	// HeldUntil: the last automatic prune kept the data of an interrupted
	// backup that can still be recovered (#151) until then; the next one
	// waits for it, so that the space is freed once the hold ends.
	HeldUntil time.Time `json:"held_until,omitzero"`
	// Removed are the backups removed there that the console was not told
	// about yet: freeing their space can take hours, and an agent that
	// stops meanwhile would leave them listed as restore points.
	Removed []string `json:"removed,omitempty"`
}

// repoMarks holds the marks by repoKey, kept in RepoStatePath (in memory
// only when that is empty: tests, recovery mode).
type repoMarks struct {
	loaded bool
	m      map[string]*repoMark
}

// RepoStatePath is the service's file of repository marks, in its own
// folder.
func RepoStatePath() string {
	return filepath.Join(stateDir(), "repo-state.json")
}

// repoKey names a repository in the file without its location (which may
// hold a user name or host).
func repoKey(url string) string {
	h := sha256.Sum256([]byte(url))
	return hex.EncodeToString(h[:12])
}

// writesRepo tells whether a run of kind writes backups into its
// repository (a copy into the destination).
func writesRepo(kind string) bool {
	return backupKind(kind) || kind == api.KindCopy || kind == api.KindSQLLog
}

// markLocked (a.repoMu held) returns the mark of url, loading the file on
// first use: backups the file lists as running belong to a process that
// stopped, so they were cut off.
func (a *Agent) markLocked(url string) *repoMark {
	if !a.marks.loaded {
		a.marks.loaded = true
		a.marks.m = map[string]*repoMark{}
		if a.RepoStatePath != "" {
			if b, err := os.ReadFile(a.RepoStatePath); err == nil {
				_ = json.Unmarshal(b, &a.marks.m)
			}
			for _, m := range a.marks.m {
				if m == nil {
					continue
				}
				if len(m.Running) > 0 && m.FailedAt.IsZero() {
					m.FailedAt = time.Now()
				}
				m.Running = nil
			}
		}
	}
	k := repoKey(url)
	m := a.marks.m[k]
	if m == nil {
		m = &repoMark{}
		a.marks.m[k] = m
	}
	return m
}

// saveMarksLocked writes the marks (a.repoMu held); a failure is logged
// only: the marks save work, they protect nothing.
func (a *Agent) saveMarksLocked() {
	if a.RepoStatePath == "" {
		return
	}
	for k, m := range a.marks.m {
		if m == nil || (len(m.Running) == 0 && m.FailedAt.IsZero() && m.TriedAt.IsZero() && m.SweptAt.IsZero() && m.HeldUntil.IsZero() && len(m.Removed) == 0) {
			delete(a.marks.m, k)
		}
	}
	b, err := json.Marshal(a.marks.m)
	if err == nil {
		err = os.MkdirAll(filepath.Dir(a.RepoStatePath), 0o700)
	}
	if err == nil {
		tmp := a.RepoStatePath + ".tmp"
		if err = os.WriteFile(tmp, b, 0o600); err == nil {
			err = os.Rename(tmp, a.RepoStatePath)
		}
	}
	if err != nil {
		a.log.Warn("save repository state", "err", err)
	}
}

// repoStarted records that run started writing into its repository.
func (a *Agent) repoStarted(run api.Run) {
	a.repoMu.Lock()
	defer a.repoMu.Unlock()
	m := a.markLocked(run.Repository.URL)
	m.Running = append(m.Running, run.ID)
	a.saveMarksLocked()
}

// repoFinished records the end of run; a failed one (also cancelled or
// cut off by a stop) marks its repository.
func (a *Agent) repoFinished(run api.Run, status string) {
	a.repoMu.Lock()
	defer a.repoMu.Unlock()
	m := a.markLocked(run.Repository.URL)
	m.Running = slices.DeleteFunc(m.Running, func(id int64) bool { return id == run.ID })
	if status == api.StatusFailed {
		m.FailedAt = time.Now()
	}
	a.saveMarksLocked()
}

// removedURL is the repository whose removed backups are noted: of rotating
// USB disks the one that is connected.
func removedURL(url string) string {
	if strings.HasPrefix(url, "usb://") {
		if _, loc, err := backend.ResolveUSB(url); err == nil {
			return loc
		}
	}
	return url
}

// noteRemoved records a backup this agent removed, until the console knows.
func (a *Agent) noteRemoved(url, id string) {
	a.repoMu.Lock()
	defer a.repoMu.Unlock()
	m := a.markLocked(url)
	if !slices.Contains(m.Removed, id) {
		m.Removed = append(m.Removed, id)
		a.saveMarksLocked()
	}
}

// addRemoved adds to the result of run the backups removed earlier in its
// repository whose removal never reached the console.
func (a *Agent) addRemoved(run api.Run, res *api.RunResult) {
	url := run.Repository.URL
	if !writesRepo(run.Kind) && run.Kind != api.KindRepoRepair || url == "" {
		return // the console believes no other run
	}
	if strings.HasPrefix(url, "usb://") {
		if url = res.RepoURL; url == "" {
			return // the console does not learn which disk it was
		}
	}
	a.repoMu.Lock()
	defer a.repoMu.Unlock()
	for _, id := range a.markLocked(url).Removed {
		if !slices.Contains(res.Forgotten, id) {
			res.Forgotten = append(res.Forgotten, id)
		}
	}
}

// removedReported forgets the backups the console was told about.
func (a *Agent) removedReported(run api.Run, res api.RunResult) {
	if len(res.Forgotten) == 0 {
		return
	}
	url := removedURL(run.Repository.URL)
	if res.RepoURL != "" {
		url = res.RepoURL
	}
	a.repoMu.Lock()
	defer a.repoMu.Unlock()
	m := a.markLocked(url)
	m.Removed = slices.DeleteFunc(m.Removed, func(id string) bool { return slices.Contains(res.Forgotten, id) })
	a.saveMarksLocked()
}

// autoPrune runs after a successful backup of run into r (no lock held):
// it frees what an earlier failed backup left and sweeps old temporary
// files when they are due, and returns a sentence for the run message ("":
// nothing done) and whether it failed. retentionPruned: retention of this
// run pruned already, which freed the same.
func (a *Agent) autoPrune(ctx context.Context, r *repo.Repository, run api.Run, retentionPruned bool) (note string, failed bool) {
	now := time.Now()
	a.repoMu.Lock()
	m := a.markLocked(run.Repository.URL)
	failedAt := m.FailedAt
	if retentionPruned && !failedAt.IsZero() {
		m.FailedAt, m.TriedAt, m.HeldUntil = time.Time{}, time.Time{}, time.Time{}
		failedAt = time.Time{}
		a.saveMarksLocked()
	}
	prune := !failedAt.IsZero() && now.Sub(m.TriedAt) >= autoPruneRetry && !now.Before(m.HeldUntil)
	sweep := now.Sub(m.SweptAt) >= sweepEvery && backend.HasTempFiles(r.Backend())
	a.repoMu.Unlock()
	if (!prune && !sweep) || !run.AutoPrune {
		return "", false
	}
	if backend.ImmutableLocation(run.Repository.URL, run.Repository.S3LockDays) {
		return "", false
	}
	if prune {
		if _, days, ok, err := backend.DefaultRetentionOf(ctx, r.Backend()); ok && err == nil && days > 0 {
			prune = false // the bucket locks every object: deleting only hides it
		}
	}
	if len(r.DamagedIndexFiles()) > 0 {
		prune = false // prune refuses until repair has run
	}
	if !prune && !sweep {
		return "", false
	}
	// No waiting: another backup, prune or check holds the repository, and
	// the next successful backup tries again.
	lock, err := r.Lock(ctx, true, 0)
	if err != nil {
		a.log.Info("automatic clean-up of the repository left for later", "run", run.ID, "err", err)
		return "", false
	}
	defer lock.Unlock()

	var notes []string
	if prune {
		hiddenBefore := backend.HiddenKept(r.Backend())
		st, err := r.Prune(ctx, repo.PruneOptions{
			// Only packs no backup uses go; none is rewritten.
			RepackUnusedRatio: 2,
			Progress:          func(msg string) { a.log.Info("automatic prune", "run", run.ID, "msg", msg) },
		})
		a.repoMu.Lock()
		m := a.markLocked(run.Repository.URL)
		if err != nil {
			m.TriedAt = time.Now()
			notes = append(notes, fmt.Sprintf("freeing what an earlier failed backup left failed (tried again in a day): %v", err))
			failed = true
		} else {
			if !m.FailedAt.After(failedAt) && st.RecoverHeld == 0 { // no backup failed meanwhile, nothing held
				m.FailedAt = time.Time{}
			}
			m.TriedAt, m.HeldUntil = time.Time{}, time.Time{}
			if st.RecoverHeld > 0 {
				// Tried again once the hold ends (repo.RecoverGrace).
				m.HeldUntil = st.HeldUntil
			}
			if hidden := backend.HiddenKept(r.Backend()) - hiddenBefore; hidden > 0 && st.PacksDeleted > 0 {
				// S3 with Object Lock (no default retention) kept versions:
				// only delete markers were added, the space stays (X2, 0.72).
				// Packs only: hidden index files and notes are not counted,
				// and not every pack need be hidden (0.73 review L4).
				notes = append(notes, fmt.Sprintf("removed the data no backup uses after an earlier failed backup: %s, %s; "+
					"%d of them only hidden behind a delete marker: the storage keeps their old versions (Object Lock), so their space stays in use until the storage's retention or lifecycle lets them go, then Free hidden versions on the storage page deletes them",
					count(st.PacksDeleted, "unused pack", "unused packs"), humanSize(st.BytesFreed), min(hidden, st.PacksDeleted)))
			} else if st.PacksDeleted > 0 {
				notes = append(notes, fmt.Sprintf("freed the space no backup uses after an earlier failed backup: %s, %s",
					count(st.PacksDeleted, "unused pack", "unused packs"), humanSize(st.BytesFreed)))
			}
		}
		a.saveMarksLocked()
		a.repoMu.Unlock()
		a.log.Info("automatic prune", "run", run.ID, "err", err)
	}
	if sweep {
		n, _, err := backend.SweepTemp(ctx, r.Backend(), time.Now().Add(-sweepAge))
		a.repoMu.Lock()
		a.markLocked(run.Repository.URL).SweptAt = time.Now()
		a.saveMarksLocked()
		a.repoMu.Unlock()
		switch {
		case err != nil && !errors.Is(err, context.Canceled):
			// Logged only: the leftovers do no harm, and the next day's
			// sweep tries again.
			a.log.Warn("sweep temporary files", "run", run.ID, "removed", n, "err", err)
		case n > 0:
			notes = append(notes, "removed "+count(n, "temporary file", "temporary files")+" of interrupted uploads")
		}
		a.log.Info("swept temporary files", "run", run.ID, "removed", n)
	}
	if len(notes) == 0 {
		return "", failed
	}
	s := notes[0]
	for _, n := range notes[1:] {
		s += "; " + n
	}
	return s, failed
}
