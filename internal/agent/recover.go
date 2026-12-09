package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/fsutil"
	"github.com/max-zit/backupzit/internal/repo"
)

// Recovering what an interrupted files backup uploaded (#151). While a
// files backup runs, it notes on the storage which folders it has finished
// (repo.RecoverNoter, every recoverNoteEvery); a backup that saves its
// snapshot removes the note again. From the run page of a failed or
// cancelled backup the console queues a recover run (api.KindRecover): it
// adds the finished folders of that run as one restore point, under their
// real paths, or removes the note when the offer is dismissed. Prune keeps
// what a note names for repo.RecoverGrace.

// recoverNoteEvery is how often a running backup writes its recover note
// (when it finished folders since); what finished after the last note is
// still found, under recovered-<id> names (a variable for tests).
var recoverNoteEvery = 3 * time.Minute

// recoverNoteEveryImmutable is recoverNoteEvery on immutable storage
// (Object Lock days, hardened repository): every note written there is
// locked for the lock period, and its removal only adds a delete marker,
// so a long backup would leave hundreds of them (0.73 review L5). A failed
// or cancelled backup still writes its newest note at the end.
const recoverNoteEveryImmutable = 30 * time.Minute

// recoverNoteInterval is how often run writes its recover note.
func recoverNoteInterval(run api.Run) time.Duration {
	if backend.ImmutableLocation(run.Repository.URL, run.Repository.S3LockDays) {
		return max(recoverNoteEvery, recoverNoteEveryImmutable)
	}
	return recoverNoteEvery
}

// runNotes writes the recover notes of one files backup.
type runNotes struct{ n *repo.RecoverNoter }

func (a *Agent) startRecoverNotes(r *repo.Repository, run api.Run, paths []string) *runNotes {
	host, _ := os.Hostname()
	abs := make([]string, 0, len(paths))
	for _, p := range paths {
		if x, err := filepath.Abs(p); err == nil {
			abs = append(abs, x)
		}
	}
	sort.Strings(abs)
	n := repo.NewRecoverNoter(r, repo.RecoverNote{Run: run.ID, Job: run.JobID, Hostname: host, Paths: abs}, recoverNoteInterval(run),
		func(err error) { a.log.Warn("recover note", "run", run.ID, "err", err) })
	return &runNotes{n}
}

// folderDone is archiver.Options.FolderDone.
func (rn *runNotes) folderDone(p string, tree repo.ID) {
	if comps, err := fsutil.SnapshotComponents(p); err == nil {
		rn.n.FolderDone(comps, tree)
	}
}

// finish ends the notes: removed after a saved snapshot, else written once
// more, and the result of the failed backup says how many folders the note
// names (the console offers the recovery only then).
func (rn *runNotes) finish(ctx context.Context, res *api.RunResult, saved bool) {
	fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	noted := rn.n.Finish(fctx, saved)
	if !saved && len(res.Details) == 0 {
		res.Details, _ = json.Marshal(api.RecoverableDetails{NotedFolders: noted})
	}
}

// recoverRun adds the finished folders of the interrupted backup
// run.RecoverRun as one restore point (tagged recovered, incomplete, and
// with the job's tag, so that the job's retention handles it like its other
// backups), or removes its recover notes (run.RecoverDismiss). It holds a
// shared lock: no prune runs meanwhile; the save is refused while another
// client uses the repository (a running backup's data looks interrupted).
func (a *Agent) recoverRun(ctx context.Context, run api.Run) api.RunResult {
	if run.RecoverRun == 0 {
		return failed(errors.New("no interrupted backup named"))
	}
	r, closeRepo, err := a.openRepo(ctx, run.Repository, false)
	if err != nil {
		return failed(fmt.Errorf("open repository: %w", err))
	}
	defer closeRepo()
	lock, err := r.Lock(ctx, false, lockWait)
	if err != nil {
		return failed(err)
	}
	defer lock.Unlock()

	if run.RecoverDismiss {
		n, err := r.RemoveRecoverNotes(ctx, run.RecoverRun)
		if err != nil {
			return failed(fmt.Errorf("remove the recover notes: %w", err))
		}
		details, _ := json.Marshal(api.RecoverDetails{Dismissed: true, NotesRemoved: n})
		return api.RunResult{Status: api.StatusSuccess, Details: details,
			Message: fmt.Sprintf("Recovery of run #%d dismissed: %s removed; the next prune of the repository frees what the run left.", run.RecoverRun, count(n, "recover note", "recover notes"))}
	}

	res, err := r.RecoverPartial(ctx, repo.RecoverOptions{Verify: true, Run: run.RecoverRun, Incomplete: 50})
	if err != nil {
		return failed(err)
	}
	var problems []string
	if res.NoteProblem != "" {
		problems = append(problems, "the recover notes could not be read, folders keep their recovered-<id> names: "+res.NoteProblem)
	}
	for _, d := range res.DamagedPacks {
		problems = append(problems, "damaged, left out: "+d)
	}
	if len(res.Roots) == 0 {
		out := failed(fmt.Errorf("no finished folders of run #%d were found on the storage: it uploaded no complete folder, or a prune removed its data, or it was recovered already", run.RecoverRun))
		out.Errors = problems
		return out
	}
	host, _ := os.Hostname()
	o := repo.SaveRecoveredOptions{Hostname: host, Version: a.version, Run: run.RecoverRun,
		Tags: []string{fmt.Sprintf("run:%d", run.ID), jobTag(run.JobID)}}
	if note := res.RunNote(run.RecoverRun); note != nil {
		o.Paths, o.Time = note.Paths, note.Started
		if note.Hostname != "" {
			o.Hostname = note.Hostname
		}
	}
	sn, err := r.SaveRecovered(ctx, res, o)
	if err != nil {
		return failed(err)
	}

	var details api.RecoverDetails
	var incomplete uint64
	for _, root := range res.Roots {
		details.Folders = append(details.Folders, api.RecoveredFolder{Path: root.Path, Name: root.Name, Files: root.Files, Bytes: root.Bytes, Incomplete: root.IncompleteFiles})
		incomplete += root.IncompleteFiles
		where := root.Path
		if where == "" {
			where = root.Name
		}
		for _, p := range root.Incomplete {
			problems = append(problems, "incomplete, left out: "+joinUnder(where, p))
		}
		if root.UnreadableFolders > 0 {
			problems = append(problems, fmt.Sprintf("%s: %s whose listing cannot be read left out", where, count(int(root.UnreadableFolders), "folder", "folders"))) // #nosec G115 -- a count of folders
		}
	}
	stats, _ := json.Marshal(sn.Stats)
	dj, _ := json.Marshal(details)
	out := api.RunResult{Status: api.StatusSuccess, SnapshotID: sn.ID.String(), Stats: stats, Details: dj, Errors: problems,
		Message: fmt.Sprintf("Recovered %s of run #%d as a new restore point: %s, %s. It holds only the folders the run had finished.",
			count(len(res.Roots), "folder", "folders"), run.RecoverRun, count(int(sn.Stats.Files), "file", "files"), humanSize(sn.Stats.Bytes))} // #nosec G115 -- a count of files
	if s := res.IncompleteSummary(); s != "" {
		out.Message += " " + strings.ToUpper(s[:1]) + s[1:] + "."
	}
	if incomplete > 0 || len(res.DamagedPacks) > 0 || res.UnreadableTrees > 0 {
		out.Status = api.StatusWarning
	}
	return out
}

// joinUnder writes a file of a recovered folder as one path.
func joinUnder(dir, rel string) string {
	if strings.Contains(dir, `\`) {
		return dir + `\` + strings.ReplaceAll(rel, "/", `\`)
	}
	return path.Join(dir, rel)
}
