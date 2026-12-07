package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/max-zit/backupzit/internal/imaging"
	"github.com/max-zit/backupzit/internal/repo"
)

// Four-eyes approval of job edits that weaken protection (B1, 0.62). Besides
// a shorter retention, an edit that makes a job run less (an automatic
// schedule to a chain or by hand), back up less (a source, VM, database or
// user removed; "all" replaced by a selection) or exclude more (also disks
// left out of All disks, #83, and disk files of VM jobs) waits for a second user. Only the weakened
// settings wait; the rest of the edit is saved at once. The request names
// what changes, holds no secrets (of the job options only the disks left
// out), and is refused when the job was changed again meanwhile, so an
// approval never overwrites a newer edit.

// protectSet are the settings of a job whose weakening needs approval.
type protectSet struct {
	Schedule  string               `json:"schedule"`
	Paths     []string             `json:"paths"`
	Excludes  []string             `json:"excludes"`
	Retention repo.RetentionPolicy `json:"retention"`
	// ImageExclude: the disks an All disks job leaves out (#83).
	ImageExclude []imaging.DiskKey `json:"image_exclude,omitempty"`
	// ExcludeDisks: the disk files a Hyper-V VM job leaves out (F6, 0.65).
	ExcludeDisks []string `json:"exclude_disks,omitempty"`
	// ImageDisk: the disk of an image job for one disk (#113).
	ImageDisk *jobDiskChoice `json:"image_disk,omitempty"`
	// MaxHours and Limit: a run stopped sooner, or uploading slower, backs
	// up less (S23).
	MaxHours int         `json:"max_hours,omitempty"`
	Limit    *speedLimit `json:"limit,omitempty"`
}

// speedLimit is the upload speed limit of a job: MB/s, only between the
// hours From and To (To 0: midnight) unless they are the same.
type speedLimit struct {
	MBps int `json:"mbps"`
	From int `json:"from,omitempty"`
	To   int `json:"to,omitempty"`
}

func speedLimitOf(o JobOptions) *speedLimit {
	if o.LimitMBps <= 0 {
		return nil
	}
	return &speedLimit{MBps: o.LimitMBps, From: o.LimitFrom, To: o.LimitTo}
}

// hours is how many hours of the day the limit applies.
func (l speedLimit) hours() int {
	if l.From == l.To {
		return 24
	}
	return (l.To - l.From + 24) % 24
}

// slows tells whether l limits uploads more than old: a limit where there
// was none, a lower one, or one over more hours of the day.
func (l *speedLimit) slows(old *speedLimit) bool {
	switch {
	case l == nil:
		return false
	case old == nil:
		return true
	}
	return l.MBps < old.MBps || l.hours() > old.hours()
}

// shortensRuns tells whether a time limit of a run (hours, 0 none) of cur
// stops runs sooner than old.
func shortensRuns(old, cur int) bool { return cur > 0 && (old <= 0 || cur < old) }

// jobDiskChoice is the disk of an image job for one disk: its key and the
// numbers of the disk and partitions when it was chosen.
type jobDiskChoice struct {
	Key    imaging.JobDisk `json:"key"`
	Number int             `json:"number"`
	Parts  []int           `json:"parts,omitempty"`
}

func diskChoiceOf(j Job) *jobDiskChoice {
	if j.Options.ImageDiskKey == nil || j.ImageDisk == nil {
		return nil
	}
	return &jobDiskChoice{Key: *j.Options.ImageDiskKey, Number: *j.ImageDisk, Parts: j.ImagePartitions}
}

// sameDiskChoice tells whether a and b name the same disk and partitions
// (numbers aside, they change).
func sameDiskChoice(a, b *jobDiskChoice) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Key.SameDisk(b.Key) && slices.Equal(a.Key.Partitions, b.Key.Partitions)
}

func protectOf(j Job) protectSet {
	return protectSet{Schedule: j.Schedule, Paths: nonNilStrings(j.Paths), Excludes: nonNilStrings(j.Excludes), Retention: j.Retention,
		ImageExclude: j.Options.ImageExclude, ExcludeDisks: j.Options.ExcludeDisks, ImageDisk: diskChoiceOf(j),
		MaxHours: j.Options.MaxHours, Limit: speedLimitOf(j.Options)}
}

func nonNilStrings(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// weakenReason is one way an edit weakens a job, for the approvals page:
// Format is English and translated there, Value is shown as it is.
type weakenReason struct {
	Format string `json:"format"`
	Value  string `json:"value,omitempty"`
}

// jobChange is the payload of a job.update request. Held names the
// settings that wait ("schedule", "paths", "excludes", "retention",
// "image_exclude", "exclude_disks", "image_disk");
// Before has their values when it was requested, After the requested ones.
type jobChange struct {
	Held    []string       `json:"held"`
	Before  protectSet     `json:"before"`
	After   protectSet     `json:"after"`
	Reasons []weakenReason `json:"reasons"`
}

// JobChange is the change of a job.update request (approvals page).
func (a Approval) JobChange() jobChange {
	var c jobChange
	_ = json.Unmarshal(a.Payload, &c)
	return c
}

// ShorterRetention tells whether the change shortens the retention.
func (c jobChange) ShorterRetention() bool { return slices.Contains(c.Held, "retention") }

// scheduleRank: 2 runs by itself, 1 only after another job, 0 by hand.
func scheduleRank(s string) int {
	sc, err := ParseSchedule(s)
	if err != nil {
		return 2 // unknown (an old cron line): runs by itself
	}
	switch sc.Kind {
	case SchedManual:
		return 0
	case SchedChain:
		return 1
	}
	return 2
}

// allSources tells whether paths mean "everything" for a job of kind: all
// VMs, databases, Microsoft 365 users, or the whole share.
func allSources(kind string, paths []string) bool {
	switch kind {
	case JobVM:
		return slices.Contains(paths, "*")
	case JobSQL, JobM365, JobNAS:
		return len(paths) == 0
	}
	return false
}

// missing returns the items of a that are not in b.
func missing(a, b []string) []string {
	var out []string
	for _, x := range a {
		if !slices.Contains(b, x) {
			out = append(out, x)
		}
	}
	return out
}

func listValue(items []string) string {
	v := strings.Join(items, ", ")
	if r := []rune(v); len(r) > 300 {
		v = string(r[:300]) + "…"
	}
	return v
}

// weakens compares the protection settings of a job (or a job for several
// agents) of kind before and after an edit. It returns the settings that
// weaken and why.
func weakens(kind string, old, cur protectSet) (held []string, reasons []weakenReason) {
	if scheduleRank(cur.Schedule) < scheduleRank(old.Schedule) {
		held = append(held, "schedule")
		if scheduleRank(cur.Schedule) == 0 {
			reasons = append(reasons, weakenReason{Format: "Runs only when started by hand from now on"})
		} else {
			reasons = append(reasons, weakenReason{Format: "Runs only after another job from now on"})
		}
	}
	switch {
	case allSources(kind, cur.Paths):
	case allSources(kind, old.Paths):
		held = append(held, "paths")
		reasons = append(reasons, weakenReason{Format: "Instead of everything, only: %s", Value: listValue(cur.Paths)})
	default:
		if gone := missing(old.Paths, cur.Paths); len(gone) > 0 {
			held = append(held, "paths")
			reasons = append(reasons, weakenReason{Format: "No longer backed up: %s", Value: listValue(gone)})
		}
	}
	if added := missing(cur.Excludes, old.Excludes); len(added) > 0 {
		held = append(held, "excludes")
		reasons = append(reasons, weakenReason{Format: "Excluded from now on: %s", Value: listValue(added)})
	}
	var disks []string // newly left out of All disks
	for _, k := range cur.ImageExclude {
		if !slices.Contains(old.ImageExclude, k) {
			disks = append(disks, k.String())
		}
	}
	if len(disks) > 0 {
		held = append(held, "image_exclude")
		reasons = append(reasons, weakenReason{Format: "Left out of All disks from now on: %s", Value: listValue(disks)})
	}
	if added := missing(cur.ExcludeDisks, old.ExcludeDisks); len(added) > 0 {
		held = append(held, "exclude_disks")
		reasons = append(reasons, weakenReason{Format: "VM disks left out from now on: %s", Value: listValue(added)})
	}
	if shorterRetention(old.Retention, cur.Retention) {
		held = append(held, "retention")
	}
	// Another disk or other partitions of an image job (#113): the old
	// disk is no longer backed up.
	if cur.ImageDisk != nil && !sameDiskChoice(old.ImageDisk, cur.ImageDisk) {
		held = append(held, "image_disk")
		v := cur.ImageDisk.Key.String()
		if len(cur.ImageDisk.Parts) > 0 {
			v += fmt.Sprintf(", partitions %v", cur.ImageDisk.Parts)
		}
		reasons = append(reasons, weakenReason{Format: "Backs up another disk or other partitions from now on: %s", Value: v})
	}
	if shortensRuns(old.MaxHours, cur.MaxHours) {
		held = append(held, "max_hours")
		reasons = append(reasons, weakenReason{Format: "Time limit of a run from now on: %s h", Value: strconv.Itoa(cur.MaxHours)})
	}
	if cur.Limit.slows(old.Limit) {
		held = append(held, "limit")
		v := strconv.Itoa(cur.Limit.MBps)
		if cur.Limit.From != cur.Limit.To {
			v += fmt.Sprintf(" (%02d:00–%02d:00)", cur.Limit.From, cur.Limit.To)
		}
		reasons = append(reasons, weakenReason{Format: "Uploads limited to %s MB/s from now on", Value: v})
	}
	return held, reasons
}

// holdWeakened splits an edit of a job: cur keeps the old values of the
// weakened settings (and is saved now); the returned change sets them
// once approved. ok is false when nothing weakens.
func holdWeakened(old Job, cur *Job) (jobChange, bool) {
	before, after := protectOf(old), protectOf(*cur)
	held, reasons := weakens(old.Kind, before, after)
	if len(held) == 0 {
		return jobChange{}, false
	}
	for _, f := range held {
		switch f {
		case "schedule":
			cur.Schedule = old.Schedule
		case "paths":
			cur.Paths = old.Paths
		case "excludes":
			cur.Excludes = old.Excludes
		case "retention":
			cur.Retention = old.Retention
		case "image_exclude":
			cur.Options.ImageExclude = old.Options.ImageExclude
		case "exclude_disks":
			cur.Options.ExcludeDisks = old.Options.ExcludeDisks
		case "image_disk":
			cur.Options.ImageDiskKey, cur.ImageDisk, cur.ImagePartitions = old.Options.ImageDiskKey, old.ImageDisk, old.ImagePartitions
		case "max_hours":
			cur.Options.MaxHours = old.Options.MaxHours
		case "limit":
			cur.Options.LimitMBps, cur.Options.LimitFrom, cur.Options.LimitTo = old.Options.LimitMBps, old.Options.LimitFrom, old.Options.LimitTo
		}
	}
	return jobChange{Held: held, Before: before, After: after, Reasons: reasons}, true
}

// errJobChangedMeanwhile: an approved change would overwrite a newer edit.
var errJobChangedMeanwhile = errors.New("the job was changed after the request; request the change again")

// applyJobChange carries out an approved job.update.
func (s *Store) applyJobChange(ctx context.Context, id int64, c jobChange) error {
	j, err := s.GetJob(ctx, id)
	if err != nil {
		return err
	}
	cur := protectOf(j)
	for _, f := range c.Held {
		var same bool
		switch f {
		case "schedule":
			same = cur.Schedule == c.Before.Schedule
			j.Schedule = c.After.Schedule
		case "paths":
			same = slices.Equal(cur.Paths, c.Before.Paths)
			j.Paths = c.After.Paths
		case "excludes":
			same = slices.Equal(cur.Excludes, c.Before.Excludes)
			j.Excludes = c.After.Excludes
		case "retention":
			same = cur.Retention == c.Before.Retention
			j.Retention = c.After.Retention
		case "image_exclude":
			same = slices.Equal(cur.ImageExclude, c.Before.ImageExclude)
			j.Options.ImageExclude = c.After.ImageExclude
		case "exclude_disks":
			same = slices.Equal(nonNilStrings(cur.ExcludeDisks), nonNilStrings(c.Before.ExcludeDisks))
			j.Options.ExcludeDisks = c.After.ExcludeDisks
		case "image_disk":
			same = sameDiskChoice(cur.ImageDisk, c.Before.ImageDisk)
			if a := c.After.ImageDisk; a != nil {
				k, n := a.Key, a.Number
				j.Options.ImageDiskKey, j.ImageDisk, j.ImagePartitions = &k, &n, a.Parts
			}
		case "max_hours":
			same = cur.MaxHours == c.Before.MaxHours
			j.Options.MaxHours = c.After.MaxHours
		case "limit":
			same = sameLimit(cur.Limit, c.Before.Limit)
			j.Options.LimitMBps, j.Options.LimitFrom, j.Options.LimitTo = 0, 0, 0
			if a := c.After.Limit; a != nil {
				j.Options.LimitMBps, j.Options.LimitFrom, j.Options.LimitTo = a.MBps, a.From, a.To
			}
		default:
			return errors.New("unknown setting " + f)
		}
		if !same {
			return errJobChangedMeanwhile
		}
	}
	return s.UpdateJob(ctx, j)
}

func sameLimit(a, b *speedLimit) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// groupProtect are the protection settings of a job for several agents.
func groupProtect(g JobGroup) protectSet {
	return protectSet{Schedule: g.Schedule, Paths: nonNilStrings(g.Paths), Excludes: nonNilStrings(g.Excludes), Retention: g.Retention,
		MaxHours: g.Options.MaxHours, Limit: speedLimitOf(g.Options)}
}

// groupUpdate is the payload of a group.update request (0.62; before, the
// payload was the JobGroup itself). Before is the fingerprint of the job
// when it was requested.
type groupUpdate struct {
	Group   JobGroup       `json:"group"`
	Before  string         `json:"before"`
	Reasons []weakenReason `json:"reasons,omitempty"`
}

// GroupUpdate is the change of a group.update request (approvals page).
func (a Approval) GroupUpdate() groupUpdate {
	var c groupUpdate
	_ = json.Unmarshal(a.Payload, &c)
	return c
}

// groupFingerprint identifies the settings of a job for several agents.
func groupFingerprint(g JobGroup) string {
	g.TargetName, g.CreatedAt = "", g.CreatedAt.UTC()
	b, _ := json.Marshal(g)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}
