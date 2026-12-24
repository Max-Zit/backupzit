package mssql

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Backups and restores put their files into a folder of their own in SQL
// Server's backup folder. An agent that was killed (power loss) leaves it
// there, with whole databases in it that are not encrypted: a later run
// removes it.

// stageRe matches the folders of this package: the time they were made in
// nanoseconds, and removedSuffix once a clean-up has started on one.
var stageRe = regexp.MustCompile(`^backupzit-(?:restore-)?([0-9]{19})(?:\.removed)?$`)

const removedSuffix = ".removed"

// stageAge is how long nothing in a folder must have changed before it
// counts as left behind: a run of another BackupZit process (the command
// line) may read a large backup from it for a day or more.
const stageAge = 48 * time.Hour

var (
	stagesMu sync.Mutex
	stages   = map[string]bool{} // in use by a run of this process
)

// newStage creates the folder for a run ("backupzit-" or
// "backupzit-restore-") in dir, after removing old ones; done removes it.
func newStage(dir, prefix string, log func(string, ...any)) (stage string, done func(), err error) {
	for _, p := range removeOldStages(dir, time.Now()) {
		log("removed the folder an interrupted run left", "folder", p)
	}
	stage = filepath.Join(dir, fmt.Sprintf("%s%d", prefix, time.Now().UnixNano()))
	stagesMu.Lock()
	stages[stage] = true
	stagesMu.Unlock()
	done = func() {
		_ = os.RemoveAll(stage)
		stagesMu.Lock()
		delete(stages, stage)
		stagesMu.Unlock()
	}
	if err := os.MkdirAll(stage, 0o755); err != nil { // #nosec G301 -- SQL Server's service account writes the backup into it
		done()
		return "", nil, err
	}
	return stage, done, nil
}

// removeOldStages removes the folders interrupted runs left in dir and
// returns them. Not on a share: agents of other computers may use it too.
func removeOldStages(dir string, now time.Time) []string {
	if strings.HasPrefix(dir, `\\`) || strings.HasPrefix(dir, "//") {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var removed []string
	for _, e := range entries {
		m := stageRe.FindStringSubmatch(e.Name())
		if m == nil || e.Type() != fs.ModeDir { // a link is neither followed nor removed
			continue
		}
		p := filepath.Join(dir, e.Name())
		stagesMu.Lock()
		used := stages[p]
		stagesMu.Unlock()
		ns, err := strconv.ParseInt(m[1], 10, 64)
		if used || err != nil || now.Sub(time.Unix(0, ns)) < stageAge || !unchangedSince(p, now.Add(-stageAge)) {
			continue
		}
		// Windows does not rename a folder with an open file in it: one
		// that a run or SQL Server still reads stays.
		if !strings.HasSuffix(p, removedSuffix) {
			if err := os.Rename(p, p+removedSuffix); err != nil {
				continue
			}
			p += removedSuffix
		}
		if os.RemoveAll(p) == nil { // removes links, not what they point to
			removed = append(removed, strings.TrimSuffix(p, removedSuffix))
		}
	}
	return removed
}

// unchangedSince tells whether nothing in the folder p changed after t.
func unchangedSince(p string, t time.Time) bool {
	old := true
	err := filepath.WalkDir(p, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		if fi.ModTime().After(t) {
			old = false
			return filepath.SkipAll
		}
		return nil
	})
	return err == nil && old
}
