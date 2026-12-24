package agent

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path"
	"strings"
	"syscall"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/fsutil"
	"github.com/max-zit/backupzit/internal/repo"
)

// cleanSources drops the invisible characters of copied paths (a BOM, a
// no-break space: #188) from the sources of a job saved before the console
// cleaned them. A path that exists as written is kept as it is (a folder
// whose name really holds a no-break space).
func cleanSources(sources []string) []string {
	out := make([]string, 0, len(sources))
	for _, s := range sources {
		c := fsutil.CleanSource(s)
		if c != s {
			if _, err := os.Lstat(s); err == nil {
				c = s
			}
		}
		if c != "" {
			out = append(out, c)
		}
	}
	return out
}

// cleanExcludes is cleanSources for exclusions, which are patterns.
func cleanExcludes(excludes []string) []string {
	out := make([]string, 0, len(excludes))
	for _, e := range excludes {
		if c := fsutil.CleanSource(e); c != "" {
			out = append(out, c)
		}
	}
	return out
}

// existingSources splits the sources of a files backup into those that
// exist and those that do not: a folder deleted or renamed, a drive or
// disk that is not connected (#188). The missing ones are left out of the
// backup like a pattern that matched nothing; other errors (no permission
// to look) stay for the archiver to report.
func existingSources(paths []string) (exist, missing []string) {
	for _, p := range paths {
		if _, err := os.Lstat(p); err != nil && sourceMissing(err) {
			missing = append(missing, p)
			continue
		}
		exist = append(exist, p)
	}
	return exist, missing
}

// kernelSources takes the sources below /proc and /sys out on Linux: there
// is nothing of the machine's own to back up, and /proc/<n>/root is every
// file of the system once more, past the exclusions by path (0.80 S7).
// /proc and /sys themselves are stored as empty folders by the archiver.
func kernelSources(paths []string, goos string) (keep, kernel []string) {
	if goos != "linux" {
		return paths, nil
	}
	for _, p := range paths {
		c := path.Clean(p)
		if strings.HasPrefix(c, "/proc/") || strings.HasPrefix(c, "/sys/") {
			kernel = append(kernel, p)
			continue
		}
		keep = append(keep, p)
	}
	return keep, kernel
}

// sourceMissing tells whether an error of Lstat means the path is not there.
func sourceMissing(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) || driveMissing(err)
}

// retentionDropsSources tells whether the job's retention would remove an
// older backup that holds a source this backup left out (skipped: not
// found, or a pattern that matched nothing) or could not read (X1). Only
// then is retention skipped (G1): a source that no backup of the job holds
// (a folder only some agents of a job have, a file never readable) has
// nothing to keep, and retention runs as before 0.78. If the backups cannot
// be listed, they are kept.
func (a *Agent) retentionDropsSources(ctx context.Context, r *repo.Repository, run api.Run, skipped, unreadable []string) bool {
	sns, err := r.ListSnapshots(ctx)
	if err != nil {
		return true
	}
	var mine []*repo.Snapshot
	own := ownFilter(run)
	for _, sn := range sns {
		if own(sn) {
			mine = append(mine, sn)
		}
	}
	remove, _, _ := retentionPlan(mine, run)
	for _, sn := range remove {
		for _, p := range sn.Paths {
			for _, s := range skipped {
				if fsutil.Covers(s, p) {
					return true
				}
			}
		}
		for _, s := range unreadable {
			if holdsSource(ctx, r, sn, s) {
				return true
			}
		}
	}
	return false
}

// holdsSource tells whether sn holds data of the source path p: the file,
// or the folder with something in it. A source that could not be read is
// still among the snapshot's paths, so its tree tells (a folder that could
// not be listed is kept empty).
func holdsSource(ctx context.Context, r *repo.Repository, sn *repo.Snapshot, p string) bool {
	comps, err := fsutil.SnapshotComponents(p)
	if err != nil || len(comps) == 0 {
		return false
	}
	n, err := r.FindNode(ctx, sn.Tree, strings.Join(comps, "/"))
	if err != nil {
		return ctx.Err() != nil // cancelled: keep
	}
	if n.Type != repo.NodeDir {
		return true
	}
	if n.Subtree == nil {
		return false
	}
	t, err := r.LoadTree(ctx, *n.Subtree)
	return err != nil || len(t.Nodes) > 0
}
