package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
)

// Removing snapshots and pruning a repository from the command line (#98),
// for repositories no console manages: a snapshot that needs lost data
// after a repair, or packs no backup uses after a backup failed on a full
// storage, stayed for good there. The console does both for the
// repositories it manages, and its restore points would point at
// snapshots removed here.

// consoleNote is said by both commands: the console's records must not
// point at snapshots that are gone.
const consoleNote = "For a repository the BackupZit console manages, remove backups in the console: its restore points would otherwise point at removed snapshots. The console's retention also prunes its repositories after each backup."

// cliLockWait is how long the commands wait for a lock held by another
// backup, prune or check before they refuse (repair waits as long).
var cliLockWait = time.Minute

// openForRemoval opens the repository of rf for snapshot remove and prune:
// refused on immutable storage and on a read-only view, locked (exclusive
// unless dry) and without damaged index files.
func openForRemoval(ctx context.Context, rf *repoFlags, dry bool) (*repo.Repository, *repo.Lock, error) {
	if backend.ImmutableLocation(rf.location, rf.opts.S3LockDays) {
		return nil, nil, errors.New("the repository is on immutable storage (S3 Object Lock or a hardened repository): deleting there only hides the data until its locks end; nothing was changed")
	}
	if rf.asOf != "" {
		return nil, nil, errors.New("--as-of opens the repository read-only: nothing can be removed from it")
	}
	r, err := rf.open(ctx)
	if err != nil {
		return nil, nil, err
	}
	// A bucket that locks every object itself (default retention) is
	// immutable even without --s3-lock-days.
	if _, days, ok, err := backend.DefaultRetentionOf(ctx, r.Backend()); ok && err == nil && days > 0 {
		_ = r.Close()
		return nil, nil, fmt.Errorf("the bucket locks every object for %d days (S3 Object Lock default retention): deleting there only hides the data until its locks end; nothing was changed", days)
	}
	lock, err := r.Lock(ctx, !dry, cliLockWait)
	if errors.Is(err, repo.ErrLocked) {
		_ = r.Close()
		return nil, nil, fmt.Errorf("the repository is in use by a backup, prune or check (%v); nothing was changed, try again when it has finished", err)
	}
	if err != nil {
		_ = r.Close()
		return nil, nil, err
	}
	if bad := r.DamagedIndexFiles(); len(bad) > 0 {
		_ = lock.Unlock()
		_ = r.Close()
		return nil, nil, fmt.Errorf("the index has %d damaged files (%s): run repair first; nothing was changed", len(bad), strings.Join(bad, ", "))
	}
	return r, lock, nil
}

// pruneSummary describes what a prune did or, in a dry run, would do.
func pruneSummary(st *repo.PruneStats, dry bool) string {
	if dry {
		if st.PacksDeleted == 0 && st.PacksRepacked == 0 {
			return "would free nothing: every pack holds data the backups use"
		}
		return fmt.Sprintf("would free about %s (%d packs to delete, %d to repack)", humanBytes(st.BytesFreed), st.PacksDeleted, st.PacksRepacked)
	}
	s := fmt.Sprintf("freed %s (%d packs deleted, %d repacked)", humanBytes(st.BytesFreed), st.PacksDeleted, st.PacksRepacked)
	if st.PacksSkipped > 0 {
		s += fmt.Sprintf("; %d packs could not be read and stay as they are, run prune again later (%s)", st.PacksSkipped, st.SkipReason)
	}
	return s
}

// printPruneNotes says what else a prune found.
func printPruneNotes(st *repo.PruneStats, dry bool) {
	verb := "are"
	if dry {
		verb = "would be"
	}
	if st.PacksRestored > 0 {
		fmt.Printf("%d packs were not in the index but hold data the backups use: they %s indexed again\n", st.PacksRestored, verb)
	}
	if st.PacksUnchecked > 0 {
		fmt.Printf("%d packs are not in the index, may hold data the backups use and could not be verified now: they stay\n", st.PacksUnchecked)
	}
	if st.PacksGone > 0 {
		fmt.Printf("%d packs in the index are no longer on the storage and hold no data the backups use: they %s taken out of the index\n", st.PacksGone, verb)
	}
}

func cmdSnapshot(ctx context.Context, args []string) error {
	if len(args) == 0 || args[0] != "remove" {
		return errors.New("usage: backupzit-agent snapshot remove --repo <repo> [--yes] <snapshot-id>...")
	}
	return cmdSnapshotRemove(ctx, args[1:])
}

// cmdSnapshotRemove removes snapshots and frees the space only they used.
// Without --yes it only tells what would go.
func cmdSnapshotRemove(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("snapshot remove", flag.ExitOnError)
	rf := addRepoFlags(fs)
	yes := fs.Bool("yes", false, "remove the snapshots and free the space only they used (without it, only shows what would go)")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: backupzit-agent snapshot remove [options] [--yes] <snapshot-id>...")
		fmt.Fprintln(os.Stderr, "Removes snapshots of a repository no console manages and frees the space only they used.")
		fmt.Fprintln(os.Stderr, "Without --yes it only shows what would be removed and how much space it would free.")
		fmt.Fprintln(os.Stderr, consoleNote)
		fs.PrintDefaults()
	}
	_ = fs.Parse(args)
	if fs.NArg() == 0 {
		fs.Usage()
		return errors.New("no snapshot given")
	}
	for _, ref := range fs.Args() {
		if strings.HasPrefix(ref, "-") {
			return fmt.Errorf("%s: give the options before the snapshot IDs; nothing was removed", ref)
		}
		if ref == "latest" || len(ref) < 8 {
			return fmt.Errorf("snapshot %q: give the snapshot's ID (at least its first 8 characters, as in the snapshots list)", ref)
		}
	}
	dry := !*yes
	r, lock, err := openForRemoval(ctx, rf, dry)
	if err != nil {
		return err
	}
	defer r.Close()
	defer lock.Unlock()
	// Every snapshot is found before anything is removed.
	var sns []*repo.Snapshot
	seen := map[repo.ID]bool{}
	for _, ref := range fs.Args() {
		sn, err := r.LoadSnapshot(ctx, ref)
		if err != nil {
			return fmt.Errorf("%w; nothing was removed", err)
		}
		if !seen[sn.ID] {
			seen[sn.ID] = true
			sns = append(sns, sn)
		}
	}
	verb := "removing"
	if dry {
		verb = "would remove"
	}
	console := false
	for _, sn := range sns {
		job := ""
		for _, t := range sn.Tags {
			if strings.HasPrefix(t, "job:") {
				job = " (made by console job " + strings.TrimPrefix(t, "job:") + ")"
				console = true
			}
		}
		fmt.Printf("%s snapshot %s of %s from %s%s\n", verb, sn.ID.Short(), sn.Hostname, sn.Time.Local().Format("2006-01-02 15:04"), job)
	}
	if console {
		fmt.Println("warning:", consoleNote)
	}
	if dry {
		ids := make([]repo.ID, 0, len(sns))
		for _, sn := range sns {
			ids = append(ids, sn.ID)
		}
		st, err := r.Prune(ctx, repo.PruneOptions{DryRun: true, Without: ids})
		if err != nil {
			return fmt.Errorf("work out the space: %w", err)
		}
		fmt.Printf("removing %d snapshots %s\n", len(sns), pruneSummary(st, true))
		printPruneNotes(st, true)
		fmt.Println("run again with --yes to remove them and free the space")
		return nil
	}
	for i, sn := range sns {
		if err := r.RemoveSnapshot(ctx, sn.ID); err != nil {
			return fmt.Errorf("removed %d of %d snapshots, then: %w", i, len(sns), err)
		}
	}
	st, err := r.Prune(ctx, repo.PruneOptions{Progress: func(m string) { fmt.Println("  " + m) }})
	if err != nil {
		return fmt.Errorf("removed %d snapshots; freeing the space failed (run prune again): %w", len(sns), err)
	}
	fmt.Printf("removed %d snapshots, %s\n", len(sns), pruneSummary(st, false))
	printPruneNotes(st, false)
	return nil
}

// cmdPrune deletes the data no snapshot uses. Without --yes (or with
// --dry-run) it only tells how much it would free.
func cmdPrune(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("prune", flag.ExitOnError)
	rf := addRepoFlags(fs)
	yes := fs.Bool("yes", false, "delete the data no snapshot uses")
	dryRun := fs.Bool("dry-run", false, "only show what would be deleted and how much space it would free (the default without --yes)")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: backupzit-agent prune [options] [--dry-run | --yes]")
		fmt.Fprintln(os.Stderr, "Deletes the data no snapshot uses (packs left by a failed backup, data of removed snapshots).")
		fmt.Fprintln(os.Stderr, "Without --yes it only shows what would be deleted and how much space it would free.")
		fmt.Fprintln(os.Stderr, consoleNote)
		fs.PrintDefaults()
	}
	_ = fs.Parse(args)
	if fs.NArg() > 0 {
		fs.Usage()
		return fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}
	if *yes && *dryRun {
		return errors.New("give either --dry-run or --yes")
	}
	dry := !*yes
	r, lock, err := openForRemoval(ctx, rf, dry)
	if err != nil {
		return err
	}
	defer r.Close()
	defer lock.Unlock()
	opts := repo.PruneOptions{DryRun: dry}
	if !dry {
		opts.Progress = func(m string) { fmt.Println("  " + m) }
	}
	st, err := r.Prune(ctx, opts)
	if err != nil {
		return err
	}
	fmt.Printf("%d snapshots, %d packs: %s\n", st.Snapshots, st.PacksTotal, pruneSummary(st, dry))
	printPruneNotes(st, dry)
	if dry && (st.PacksDeleted > 0 || st.PacksRepacked > 0 || st.PacksGone > 0 || st.PacksRestored > 0) {
		// The index changes too when packs come back or leave it.
		fmt.Println("run again with --yes to free it")
	}
	return nil
}
