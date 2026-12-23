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
	"time"

	"github.com/max-zit/backupzit/internal/imaging"
	"github.com/max-zit/backupzit/internal/repo"
)

// Four-eyes approval of job edits that weaken protection (B1, 0.62). Besides
// a shorter retention, an edit that makes a job run less (an automatic
// schedule to a chain or by hand), back up less (a source, VM, database or
// user removed; "all" replaced by a selection) or exclude more (also disks
// left out of All disks, #83, and disk files of VM jobs) waits for a second user.
// Since 0.72 (review R2-1, R2-2) also: a schedule with fewer runs, a start
// window added or narrowed, a chain moved behind a job that does not start
// by itself, Microsoft 365 data kinds, sites or accounts left out, another
// NAS share, and SQL Server system databases left out. Since 0.73 also a
// Proxmox replica switched off, since 0.74 also moved to another node or
// storage. Only the weakened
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
	// ExcludeDisks: the disk files a Hyper-V (F6, 0.65) or VMware (#152,
	// 0.73) VM job leaves out.
	ExcludeDisks []string `json:"exclude_disks,omitempty"`
	// ImageDisk: the disk of an image job for one disk (#113).
	ImageDisk *jobDiskChoice `json:"image_disk,omitempty"`
	// MaxHours and Limit: a run stopped sooner, or uploading slower, backs
	// up less (S23).
	MaxHours int         `json:"max_hours,omitempty"`
	Limit    *speedLimit `json:"limit,omitempty"`
	// Window: the hours scheduled and chained runs may start in (nil: any
	// time). Added or narrowed, runs outside it are cancelled (0.72 R2-2).
	Window *startWindow `json:"window,omitempty"`
	// What Microsoft 365, NAS and SQL Server jobs back up besides their
	// Paths (0.72 R2-1): the M365 data kinds, sites and excluded accounts
	// and sites, the share, the system databases.
	M365      *m365Scope `json:"m365,omitempty"`
	NASURL    string     `json:"nas_url,omitempty"`
	SQLSystem bool       `json:"sql_system,omitempty"`
	// Replica: the node and storage a Proxmox VM job keeps replicas on (nil:
	// none). Switched off, no replica is kept any more (0.73).
	Replica *replicaTarget `json:"replica,omitempty"`
}

// replicaTarget is where a Proxmox VM job keeps its replicas.
type replicaTarget struct {
	Agent   int64  `json:"agent"`
	Storage string `json:"storage,omitempty"`
}

func replicaOf(o JobOptions) *replicaTarget {
	if o.ReplicaAgentID == 0 {
		return nil
	}
	return &replicaTarget{Agent: o.ReplicaAgentID, Storage: o.ReplicaStorage}
}

func sameReplica(a, b *replicaTarget) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// startWindow is the start window of a job, whole hours From to To.
type startWindow struct {
	From int `json:"from"`
	To   int `json:"to"`
}

func windowOf(o JobOptions) *startWindow {
	if !o.Window || o.WindowFrom == o.WindowTo {
		return nil
	}
	return &startWindow{From: o.WindowFrom, To: o.WindowTo}
}

// hours is how many hours of the day runs may start (nil: 24).
func (w *startWindow) hours() int {
	if w == nil {
		return 24
	}
	return (w.To - w.From + 24) % 24
}

func sameWindow(a, b *startWindow) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// m365Scope is what a Microsoft 365 job backs up besides its accounts.
type m365Scope struct {
	NoMail       bool     `json:"no_mail,omitempty"`
	NoOneDrive   bool     `json:"no_onedrive,omitempty"`
	Calendar     bool     `json:"calendar,omitempty"`
	SharePoint   bool     `json:"sharepoint,omitempty"`
	Sites        []string `json:"sites,omitempty"`
	ExcludeUsers []string `json:"exclude_users,omitempty"`
	ExcludeSites []string `json:"exclude_sites,omitempty"`
	// ExcludeOneDrive: accounts whose OneDrive is left out (0.80).
	ExcludeOneDrive []string `json:"exclude_onedrive,omitempty"`
}

func m365ScopeOf(o JobOptions) *m365Scope {
	return &m365Scope{NoMail: o.M365NoMail, NoOneDrive: o.M365NoOneDrive, Calendar: o.M365Calendar, SharePoint: o.M365SharePoint,
		Sites: o.M365Sites, ExcludeUsers: o.M365ExcludeUsers, ExcludeSites: o.M365ExcludeSites, ExcludeOneDrive: o.M365ExcludeOneDrive}
}

func sameM365Scope(a, b *m365Scope) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.NoMail == b.NoMail && a.NoOneDrive == b.NoOneDrive && a.Calendar == b.Calendar && a.SharePoint == b.SharePoint &&
		slices.Equal(a.Sites, b.Sites) && slices.Equal(a.ExcludeUsers, b.ExcludeUsers) && slices.Equal(a.ExcludeSites, b.ExcludeSites) &&
		slices.Equal(a.ExcludeOneDrive, b.ExcludeOneDrive)
}

// weakens lists how cur backs up less Microsoft 365 data than old.
func (cur *m365Scope) weakens(old *m365Scope) []weakenReason {
	if cur == nil || old == nil {
		return nil
	}
	var out []weakenReason
	if cur.NoMail && !old.NoMail {
		out = append(out, weakenReason{Format: "Mail is no longer backed up"})
	}
	if cur.NoOneDrive && !old.NoOneDrive {
		out = append(out, weakenReason{Format: "OneDrive is no longer backed up"})
	}
	if !cur.Calendar && old.Calendar {
		out = append(out, weakenReason{Format: "Calendars and contacts are no longer backed up"})
	}
	switch {
	case !cur.SharePoint && old.SharePoint:
		out = append(out, weakenReason{Format: "SharePoint is no longer backed up"})
	case cur.SharePoint && old.SharePoint:
		// No sites listed: every site, except the excluded ones.
		switch {
		case len(cur.Sites) == 0:
		case len(old.Sites) == 0:
			out = append(out, weakenReason{Format: "Instead of everything, only: %s", Value: listValue(cur.Sites)})
		default:
			if gone := missing(old.Sites, cur.Sites); len(gone) > 0 {
				out = append(out, weakenReason{Format: "No longer backed up: %s", Value: listValue(gone)})
			}
		}
		if added := missing(cur.ExcludeSites, old.ExcludeSites); len(cur.Sites) == 0 && len(added) > 0 {
			out = append(out, weakenReason{Format: "Excluded from now on: %s", Value: listValue(added)})
		}
	}
	if added := missing(cur.ExcludeOneDrive, old.ExcludeOneDrive); len(added) > 0 && !cur.NoOneDrive && !old.NoOneDrive {
		out = append(out, weakenReason{Format: "OneDrive no longer backed up for: %s", Value: listValue(added)})
	}
	if added := missing(cur.ExcludeUsers, old.ExcludeUsers); len(added) > 0 {
		out = append(out, weakenReason{Format: "Excluded from now on: %s", Value: listValue(added)})
	}
	return out
}

// runsPerMonth counts the starts of an automatic schedule in the 28 days
// from now (-1 when it does not run by itself or cannot be read).
func runsPerMonth(s string) int {
	sc, err := ParseSchedule(s)
	if err != nil || scheduleRank(s) != 2 {
		return -1
	}
	t := time.Now()
	end := t.Add(28 * 24 * time.Hour)
	n := 0
	for n < 10000 {
		if t = sc.Next(t); t.IsZero() || t.After(end) {
			break
		}
		n++
	}
	return n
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
	p := protectSet{Schedule: j.Schedule, Paths: nonNilStrings(j.Paths), Excludes: nonNilStrings(j.Excludes), Retention: j.Retention,
		ImageExclude: j.Options.ImageExclude, ExcludeDisks: j.Options.ExcludeDisks, ImageDisk: diskChoiceOf(j),
		MaxHours: j.Options.MaxHours, Limit: speedLimitOf(j.Options), Window: windowOf(j.Options), Replica: replicaOf(j.Options)}
	switch j.Kind {
	case JobM365:
		p.M365 = m365ScopeOf(j.Options)
	case JobNAS:
		p.NASURL = j.Options.NASURL
	case JobSQL:
		p.SQLSystem = j.Options.SQLSystem
	}
	return p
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
// "image_exclude", "exclude_disks", "image_disk", "max_hours", "limit",
// "window", "m365", "nas_url", "sql_system", "replica");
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
	} else if cur.Schedule != old.Schedule {
		o, oerr := ParseSchedule(old.Schedule)
		n, nerr := ParseSchedule(cur.Schedule)
		switch {
		case oerr == nil && nerr == nil && o.Kind == SchedChain && n.Kind == SchedChain:
			// Another job to follow, or no longer after its failed runs
			// (0.78 F1).
			if n.AfterJob != o.AfterJob {
				held = append(held, "schedule")
				reasons = append(reasons, weakenReason{Format: "Runs only after another job from now on"})
			} else if o.AfterAny && !n.AfterAny {
				held = append(held, "schedule")
				reasons = append(reasons, weakenReason{Format: "Runs less often from now on"})
			}
		case oerr == nil && o.Kind == SchedAfter && (nerr != nil || n.Kind != SchedAfter):
			// After each backup is the most frequent automatic schedule
			// (0.78 F1): any other one runs less often.
			held = append(held, "schedule")
			reasons = append(reasons, weakenReason{Format: "Runs less often from now on"})
		case nerr == nil && n.Kind == SchedAfter:
		default:
			// Daily to monthly, every 15 minutes to every 12 hours (R2-2).
			if nr, or := runsPerMonth(cur.Schedule), runsPerMonth(old.Schedule); nr >= 0 && nr < or {
				held = append(held, "schedule")
				reasons = append(reasons, weakenReason{Format: "Runs less often from now on"})
			}
		}
	}
	if cur.Window.hours() < old.Window.hours() {
		held = append(held, "window")
		reasons = append(reasons, weakenReason{Format: "Starts only between %s from now on", Value: fmt.Sprintf("%02d:00–%02d:00", cur.Window.From, cur.Window.To)})
	}
	if r := cur.M365.weakens(old.M365); len(r) > 0 {
		held = append(held, "m365")
		reasons = append(reasons, r...)
	}
	if old.NASURL != "" && cur.NASURL != old.NASURL {
		held = append(held, "nas_url")
		reasons = append(reasons, weakenReason{Format: "Backs up another share from now on: %s", Value: cur.NASURL})
	}
	if old.SQLSystem && !cur.SQLSystem {
		held = append(held, "sql_system")
		reasons = append(reasons, weakenReason{Format: "System databases are no longer backed up"})
	}
	switch {
	case old.Replica != nil && cur.Replica == nil:
		held = append(held, "replica")
		reasons = append(reasons, weakenReason{Format: "No replicas are kept from now on"})
	case old.Replica != nil && !sameReplica(old.Replica, cur.Replica):
		// Another node or storage: the replica that was kept is no longer
		// updated (0.73 second review R73-5).
		held = append(held, "replica")
		reasons = append(reasons, weakenReason{Format: "Replicas are kept on another node or storage from now on"})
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
func holdWeakened(old Job, cur *Job) (jobChange, bool) { return holdWeakenedIdle(old, cur, nil) }

// holdWeakenedIdle is holdWeakened that also holds a chained job moved to
// follow a job that never starts by itself (idle: by hand only, disabled
// or gone), so it would never run either (0.72 review R2-2).
func holdWeakenedIdle(old Job, cur *Job, idle func(jobID int64) bool) (jobChange, bool) {
	before, after := protectOf(old), protectOf(*cur)
	held, reasons := weakens(old.Kind, before, after)
	if idle != nil && cur.Schedule != old.Schedule {
		// Any other job to follow is held (0.78 F1); say so when that job
		// does not start by itself.
		o, oerr := ParseSchedule(old.Schedule)
		n, nerr := ParseSchedule(cur.Schedule)
		if oerr == nil && nerr == nil && o.Kind == SchedChain && n.Kind == SchedChain && n.AfterJob != o.AfterJob && idle(n.AfterJob) && !idle(o.AfterJob) {
			for i := range reasons {
				if reasons[i].Format == "Runs only after another job from now on" {
					reasons[i].Format = "Runs only after a job that does not start by itself from now on"
				}
			}
		}
	}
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
		case "window":
			cur.Options.Window, cur.Options.WindowFrom, cur.Options.WindowTo = old.Options.Window, old.Options.WindowFrom, old.Options.WindowTo
		case "m365":
			setM365Scope(&cur.Options, m365ScopeOf(old.Options))
		case "nas_url":
			// The share's account stays with the share until the approval
			// (no secret goes into the request).
			cur.Options.NASURL, cur.Options.NASUser, cur.Options.NASDomain, cur.Options.NASPassword = old.Options.NASURL, old.Options.NASUser, old.Options.NASDomain, old.Options.NASPassword
		case "sql_system":
			cur.Options.SQLSystem = old.Options.SQLSystem
		case "replica":
			cur.Options.ReplicaAgentID, cur.Options.ReplicaStorage = old.Options.ReplicaAgentID, old.Options.ReplicaStorage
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
	if err := applyHeld(&j, c); err != nil {
		return err
	}
	return s.UpdateJob(ctx, j)
}

// applyHeld sets the held settings of c on j, unless j was changed
// meanwhile (errJobChangedMeanwhile).
func applyHeld(j *Job, c jobChange) error {
	cur := protectOf(*j)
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
		case "window":
			same = sameWindow(cur.Window, c.Before.Window)
			j.Options.Window, j.Options.WindowFrom, j.Options.WindowTo = false, 0, 0
			if a := c.After.Window; a != nil {
				j.Options.Window, j.Options.WindowFrom, j.Options.WindowTo = true, a.From, a.To
			}
		case "m365":
			same = sameM365Scope(cur.M365, c.Before.M365)
			if c.After.M365 != nil {
				setM365Scope(&j.Options, c.After.M365)
			}
		case "nas_url":
			same = cur.NASURL == c.Before.NASURL
			j.Options.NASURL = c.After.NASURL
		case "sql_system":
			same = cur.SQLSystem == c.Before.SQLSystem
			j.Options.SQLSystem = c.After.SQLSystem
		case "replica":
			same = sameReplica(cur.Replica, c.Before.Replica)
			j.Options.ReplicaAgentID, j.Options.ReplicaStorage = 0, ""
			if a := c.After.Replica; a != nil {
				j.Options.ReplicaAgentID, j.Options.ReplicaStorage = a.Agent, a.Storage
			}
		default:
			return errors.New("unknown setting " + f)
		}
		if !same {
			return errJobChangedMeanwhile
		}
	}
	return nil
}

func setM365Scope(o *JobOptions, m *m365Scope) {
	o.M365NoMail, o.M365NoOneDrive, o.M365Calendar, o.M365SharePoint = m.NoMail, m.NoOneDrive, m.Calendar, m.SharePoint
	o.M365Sites, o.M365ExcludeUsers, o.M365ExcludeSites, o.M365ExcludeOneDrive = m.Sites, m.ExcludeUsers, m.ExcludeSites, m.ExcludeOneDrive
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
		MaxHours: g.Options.MaxHours, Limit: speedLimitOf(g.Options), Window: windowOf(g.Options)}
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
