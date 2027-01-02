// Package anomaly finds backups that look like ransomware or mass deletion
// by comparing them with the job's recent history. The console flags them
// (and pauses the job's retention); since 0.62 the agent runs the same
// check before it applies retention inside the run, so a suspicious backup
// cannot remove the oldest clean point first (B5).
package anomaly

import (
	"fmt"
	"slices"
	"sort"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/repo"
)

// MinHistory is how many earlier backups a comparison needs.
const MinHistory = 3

// Checked tells whether backups of kind are compared at all.
func Checked(kind string) bool {
	return kind == api.KindBackup || kind == api.KindImageBackup || kind == api.KindSystemBackup || kind == api.KindVMBackup
}

func median(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	s := append([]float64{}, v...)
	sort.Float64s(s)
	return s[len(s)/2]
}

func humanBytes(b uint64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := uint64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(b)/float64(div), "KMGTPE"[exp])
}

// Options change what Detect looks at.
type Options struct {
	// ScopeGrew: the job backs up more than in its history (folders, VMs,
	// disks added, an exclusion removed) and this is its first backup since
	// (#111). The volume of new data and new files are expected then and
	// are not counted; changed files, data that no longer compresses and a
	// drop of the file count still are.
	ScopeGrew bool
	// UsualBytes: an administrator accepted this much new data as usual (#204):
	// up to twice of it is not suspicious. The other checks stay.
	UsualBytes uint64
	// UsualFiles: an administrator accepted these numbers of new and changed
	// files as usual (#231). A backup one of them covers is not suspicious for
	// its number; the other checks stay.
	UsualFiles []repo.FileCounts
}

// CountsOf are the counts of a backup, compared with one of prev files.
func CountsOf(cur repo.SnapshotStats, prev uint64) repo.FileCounts {
	c := repo.FileCounts{New: cur.FilesNew - min(cur.FilesMoved, cur.FilesNew), Changed: cur.FilesChanged}
	if before := prev + cur.FilesNew; before > cur.Files {
		c.Gone = before - cur.Files
	}
	return c
}

// minFiles is how many new and changed files are looked at at all.
const minFiles = 100

// ManyFiles tells whether so many files of a backup are new or changed that
// DetectWith looks at them; otherwise moved files need not be counted.
func ManyFiles(s repo.SnapshotStats) bool {
	n := s.FilesNew + s.FilesChanged
	return n >= minFiles && float64(n)/float64(max(s.Files, 1)) >= minShare
}

// minShare is the share of new and changed files that is looked at at all.
const minShare = 0.3

// covers tells whether c, accepted as usual, allows d: each count up to twice,
// or so few that they are never looked at. New files accepted as usual do not
// allow changed ones, nor new ones in the place of others: that is what
// encryption looks like.
// Whatever was accepted, it never allows d, of files in all, when Encrypting
// says so.
func covers(c, d repo.FileCounts, files uint64) bool {
	ok := func(usual, n uint64) bool { return n <= max(2*usual, minFiles-1) }
	return ok(c.New, d.New) && ok(c.Changed, d.Changed) && ok(c.Gone, d.Gone) && !Encrypting(d, files)
}

// Encrypting tells whether the counts of a backup with files in all are what
// encryption looks like: many new files in the place of others (new names), or
// more than half of the files changed. They cannot be accepted as usual, or the
// check would be of no use for the job from then on.
func Encrypting(c repo.FileCounts, files uint64) bool {
	return c.New >= minFiles && c.Gone >= minFiles || c.Changed >= minFiles && 2*c.Changed > files
}

// filesBut are the files of s without the copies among its moved files, of gone
// missing ones: copies of files that were there must not hide how many of the
// others changed.
func filesBut(s repo.SnapshotStats, gone uint64) uint64 {
	moved := min(s.FilesMoved, s.FilesNew)
	return max(s.Files-min(moved-min(moved, gone), s.Files), 1)
}

// touched are the new and changed files that count: a moved or renamed file has
// the content an earlier backup holds, so nothing was lost or encrypted (#231).
func touched(s repo.SnapshotStats) uint64 {
	c := CountsOf(s, 0)
	return c.New + c.Changed
}

// Detect returns human-readable reasons why cur looks suspicious
// compared with hist (older backups of the same job, newest first).
func Detect(kind string, cur repo.SnapshotStats, hist []repo.SnapshotStats) []string {
	return DetectWith(kind, cur, hist, Options{})
}

// NewGuests tells whether cur names a guest (VM or container) that known,
// the guests of the job's previous clean backup, does not.
func NewGuests(known, cur []string) bool {
	if len(known) == 0 {
		return false
	}
	seen := map[string]bool{}
	for _, k := range known {
		seen[k] = true
	}
	for _, c := range cur {
		if !seen[c] {
			return true
		}
	}
	return false
}

// DetectWith is Detect with options.
func DetectWith(kind string, cur repo.SnapshotStats, hist []repo.SnapshotStats, o Options) []string {
	if len(hist) < MinHistory {
		return nil
	}
	var reasons []string
	const mb = 1 << 20
	if kind == api.KindBackup || kind == api.KindSystemBackup {
		changed := touched(cur)
		if o.ScopeGrew {
			changed = cur.FilesChanged // the files of added folders are new
		}
		counts := CountsOf(cur, hist[0].Files)
		ratio := float64(changed) / float64(filesBut(cur, counts.Gone))
		var base []float64
		for _, h := range hist {
			base = append(base, float64(touched(h))/float64(max(h.Files, 1)))
		}
		usual := slices.ContainsFunc(o.UsualFiles, func(c repo.FileCounts) bool { return covers(c, counts, cur.Files) })
		if b := median(base); changed >= minFiles && ratio >= minShare && ratio >= 5*b && !usual {
			reasons = append(reasons, fmt.Sprintf("%d files (%.0f %%) changed or new — usually %.1f %%", changed, 100*ratio, 100*b))
		}
		if prev := hist[0].Files; prev >= 100 && cur.Files < prev && float64(prev-cur.Files)/float64(prev) >= 0.3 {
			reasons = append(reasons, fmt.Sprintf("the number of files dropped from %d to %d", prev, cur.Files))
		}
	}
	if cur.BytesAdded >= 50*mb {
		var comp []float64
		for _, h := range hist {
			if h.BytesAdded >= 10*mb {
				comp = append(comp, float64(h.BytesStored)/float64(h.BytesAdded))
			}
		}
		c := float64(cur.BytesStored) / float64(cur.BytesAdded)
		if b := median(comp); len(comp) >= 2 && b <= 0.85 && c >= 0.97 {
			reasons = append(reasons, fmt.Sprintf("new data does not compress (%.0f %% vs. usually %.0f %%) — typical for encrypted files", 100*c, 100*b))
		}
	}
	var added []float64
	for _, h := range hist {
		added = append(added, float64(h.BytesAdded))
	}
	if b := median(added); !o.ScopeGrew && cur.BytesAdded >= 1<<30 && float64(cur.BytesAdded) >= 10*b && cur.BytesAdded > 2*o.UsualBytes {
		reasons = append(reasons, fmt.Sprintf("%s of new data — usually %s", humanBytes(cur.BytesAdded), humanBytes(uint64(b))))
	}
	return reasons
}
