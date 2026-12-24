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

	"github.com/max-zit/backupzit/internal/api"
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
// storage. Since 0.80 (S9) also another database server or tenant, log
// backups off or less often, an interval schedule whose starts fall outside
// the backup window, and backups that read open files less reliably; jobs
// for several agents compare the same settings. Only the weakened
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
	// SQL: the database server of a database job and how often its logs are
	// backed up (0.80 S9). M365App: the tenant of a Microsoft 365 job.
	SQL     *sqlSource `json:"sql,omitempty"`
	M365App *m365App   `json:"m365_app,omitempty"`
	// GWS and GWSApp: the same for a Google Workspace job.
	GWS    *gwsScope `json:"gws,omitempty"`
	GWSApp *gwsApp   `json:"gws_app,omitempty"`
	// Consistency: how open files and running guests are read (0.80 S9).
	Consistency consistency `json:"consistency,omitzero"`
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

// sqlSource is the database server of a database job.
type sqlSource struct {
	Engine     string `json:"engine,omitempty"`
	Instance   string `json:"instance,omitempty"`
	LogMinutes int    `json:"log_minutes,omitempty"`
}

// sameServer tells whether a and b are the same database server.
func (a *sqlSource) sameServer(b *sqlSource) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	norm := func(s *sqlSource) string {
		switch {
		case s.Engine == "mysql":
			return "" // always the local socket
		case s.Engine == "postgres" && s.Instance == "":
			return "5432"
		}
		return s.Instance
	}
	return a.Engine == b.Engine && strings.EqualFold(norm(a), norm(b))
}

func (a *sqlSource) String() string {
	name := map[string]string{"": "SQL Server", "postgres": "PostgreSQL", "mysql": "MySQL/MariaDB"}[a.Engine]
	if a.Instance != "" && a.Engine != "mysql" {
		name += " " + a.Instance
	}
	return name
}

// m365App is the tenant a Microsoft 365 job backs up and the app it signs
// in with (its secret stays out of the request).
type m365App struct {
	Tenant string `json:"tenant"`
	Client string `json:"client"`
}

// consistency are the choices that let a backup read open files, or the
// data of running programs in a VM, less reliably.
type consistency struct {
	VSS           string `json:"vss,omitempty"`
	AppConsistent bool   `json:"app_consistent,omitempty"`
	NoQuiesce     bool   `json:"no_quiesce,omitempty"`
}

func consistencyOf(o JobOptions) consistency {
	return consistency{VSS: o.VSSMode, AppConsistent: o.AppConsistent, NoQuiesce: o.VMwareNoQuiesce}
}

// weaker tells whether c is less reliable than old in any of its choices.
func (c consistency) weaker(old consistency) bool {
	rank := map[string]int{api.VSSRequired: 2, "": 1, api.VSSDisabled: 0}
	return rank[c.VSS] < rank[old.VSS] || old.AppConsistent && !c.AppConsistent || c.NoQuiesce && !old.NoQuiesce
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

// has reports whether runs may start in hour h.
func (w *startWindow) has(h int) bool {
	return w == nil || (JobOptions{Window: true, WindowFrom: w.From, WindowTo: w.To}).inWindow(h)
}

// covers reports whether runs may start in every hour old lets them.
func (w *startWindow) covers(old *startWindow) bool {
	for h := range 24 {
		if old.has(h) && !w.has(h) {
			return false
		}
	}
	return true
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

// runsPerMonth counts the starts of an automatic schedule in 28 days (-1
// when it does not run by itself or cannot be read), only those the start
// window w lets through (nil: all). The days are always the same ones, from
// the first of a month and without a clock change, so that two schedules
// are compared alike.
func runsPerMonth(s string, w *startWindow) int {
	sc, err := ParseSchedule(s)
	if err != nil || scheduleRank(s) != 2 {
		return -1
	}
	end := time.Date(2026, 1, 29, 0, 0, 0, 0, time.UTC)
	t := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Add(-time.Second)
	n := 0
	for range 50000 { // every minute of 28 days (an old cron line)
		if t = sc.Next(t); t.IsZero() || !t.Before(end) {
			break
		}
		if w.has(t.Hour()) {
			n++
		}
	}
	return n
}

// startsLess tells whether schedule cur within window cw starts fewer runs
// than old within ow: an interval schedule may have all its starts outside
// the window, and the starts of a chained job are not known, so its window
// has to stay open whenever it was (0.80 S9).
func startsLess(old string, ow *startWindow, cur string, cw *startWindow) bool {
	or, cr := runsPerMonth(old, ow), runsPerMonth(cur, cw)
	if sc, err := ParseSchedule(cur); err == nil && (sc.Kind == SchedChain || sc.Kind == SchedAfter) {
		return !cw.covers(ow)
	}
	return cr >= 0 && cr < or
}

// startsOutside tells whether a start time of schedule s is outside window w:
// such a job is refused (checkJob).
func startsOutside(s string, w *startWindow) bool {
	sc, err := ParseSchedule(s)
	return err == nil && (sc.Kind == SchedDaily || sc.Kind == SchedMonthly) && runsPerMonth(s, w) < runsPerMonth(s, nil)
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
		MaxHours: j.Options.MaxHours, Limit: speedLimitOf(j.Options), Window: windowOf(j.Options), Replica: replicaOf(j.Options),
		Consistency: consistencyOf(j.Options)}
	switch j.Kind {
	case JobM365:
		p.M365 = m365ScopeOf(j.Options)
		p.M365App = &m365App{Tenant: j.Options.M365Tenant, Client: j.Options.M365Client}
	case JobGWS:
		p.GWS = gwsScopeOf(j.Options)
		p.GWSApp = &gwsApp{Admin: j.Options.GWSAdmin, Client: j.Options.GWSClient}
	case JobNAS:
		p.NASURL = j.Options.NASURL
	case JobSQL:
		p.SQLSystem = j.Options.SQLSystem
		p.SQL = &sqlSource{Engine: j.Options.SQLEngine, Instance: j.Options.SQLInstance, LogMinutes: j.Options.SQLLogMinutes}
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
// "window", "m365", "m365_app", "gws", "gws_app", "nas_url", "sql_server", "sql_logs",
// "sql_system", "consistency", "replica");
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
// VMs, databases, Microsoft 365 or Google Workspace accounts, or the whole
// share.
func allSources(kind string, paths []string) bool {
	switch kind {
	case JobVM:
		return slices.Contains(paths, "*")
	case JobSQL, JobM365, JobGWS, JobNAS:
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
			if nr, or := runsPerMonth(cur.Schedule, nil), runsPerMonth(old.Schedule, nil); nr >= 0 && nr < or {
				held = append(held, "schedule")
				reasons = append(reasons, weakenReason{Format: "Runs less often from now on"})
			}
		}
	}
	if cur.Window.hours() < old.Window.hours() {
		held = append(held, "window")
		reasons = append(reasons, weakenReason{Format: "Starts only between %s from now on", Value: fmt.Sprintf("%02d:00–%02d:00", cur.Window.From, cur.Window.To)})
	}
	// The schedule and the window together (S9): also when each looks
	// harmless, and also the mix that would be saved now, when only one of
	// them waits (a start time outside the window that is kept).
	saved := cur
	if slices.Contains(held, "schedule") {
		saved.Schedule = old.Schedule
	}
	if slices.Contains(held, "window") {
		saved.Window = old.Window
	}
	less := len(held) == 0 && startsLess(old.Schedule, old.Window, cur.Schedule, cur.Window)
	if less || len(held) > 0 && (startsLess(old.Schedule, old.Window, saved.Schedule, saved.Window) || startsOutside(saved.Schedule, saved.Window)) {
		if cur.Window != nil && !sameWindow(old.Window, cur.Window) && !slices.Contains(held, "window") {
			held = append(held, "window")
			reasons = append(reasons, weakenReason{Format: "Starts only between %s from now on", Value: fmt.Sprintf("%02d:00–%02d:00", cur.Window.From, cur.Window.To)})
		}
		if cur.Schedule != old.Schedule && !slices.Contains(held, "schedule") {
			held = append(held, "schedule")
			f := "The schedule changes together with the backup window"
			if less {
				f = "Runs less often from now on"
			}
			reasons = append(reasons, weakenReason{Format: f})
		}
	}
	a, b := old.M365App, cur.M365App
	otherTenant := a != nil && b != nil && a.Tenant != "" && !strings.EqualFold(a.Tenant, b.Tenant)
	if r := cur.M365.weakens(old.M365); len(r) > 0 || otherTenant && !sameM365Scope(old.M365, cur.M365) {
		held = append(held, "m365")
		reasons = append(reasons, r...)
	}
	if otherTenant {
		held = append(held, "m365_app")
		reasons = append(reasons, weakenReason{Format: "Backs up another Microsoft 365 tenant from now on: %s", Value: b.Tenant})
		if !strings.EqualFold(a.Client, b.Client) {
			reasons = append(reasons, weakenReason{Format: "After the approval the client secret of that app has to be entered in the job"})
		}
	}
	c, d := old.GWSApp, cur.GWSApp
	otherDomain := c != nil && d != nil && c.Admin != "" && gwsDomain(c.Admin) != gwsDomain(d.Admin)
	if r := cur.GWS.weakens(old.GWS); len(r) > 0 || otherDomain && !sameGWSScope(old.GWS, cur.GWS) {
		held = append(held, "gws")
		reasons = append(reasons, r...)
	}
	if otherDomain {
		held = append(held, "gws_app")
		reasons = append(reasons, weakenReason{Format: "Backs up another Google Workspace domain from now on: %s", Value: gwsDomain(d.Admin)})
		if c.Client != d.Client {
			reasons = append(reasons, weakenReason{Format: "After the approval the key of that service account has to be entered in the job"})
		}
	}
	otherShare := old.NASURL != "" && cur.NASURL != old.NASURL
	if otherShare {
		held = append(held, "nas_url")
		reasons = append(reasons, weakenReason{Format: "Backs up another share from now on: %s", Value: cur.NASURL})
		if !sameNASServer(old.NASURL, cur.NASURL) {
			reasons = append(reasons, weakenReason{Format: "After the approval the sign-in of that server has to be entered in the job"})
		}
	}
	if old.SQLSystem && !cur.SQLSystem {
		held = append(held, "sql_system")
		reasons = append(reasons, weakenReason{Format: "System databases are no longer backed up"})
	}
	otherServer := old.SQL != nil && cur.SQL != nil && !old.SQL.sameServer(cur.SQL)
	if otherServer {
		held = append(held, "sql_server")
		reasons = append(reasons, weakenReason{Format: "Backs up another database server or instance from now on: %s", Value: cur.SQL.String()})
	}
	if old.SQL != nil && cur.SQL != nil {
		switch o, n := old.SQL.LogMinutes, cur.SQL.LogMinutes; {
		case o > 0 && n <= 0:
			held = append(held, "sql_logs")
			reasons = append(reasons, weakenReason{Format: "The database logs are no longer backed up"})
		case o > 0 && n > o:
			held = append(held, "sql_logs")
			reasons = append(reasons, weakenReason{Format: "The database logs are backed up only every %s minutes from now on", Value: strconv.Itoa(n)})
		case otherServer && n != o:
			held = append(held, "sql_logs") // goes with the server
		}
	}
	if cur.Consistency.weaker(old.Consistency) {
		held = append(held, "consistency")
		reasons = append(reasons, weakenReason{Format: "Open files and running programs are backed up less reliably from now on"})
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
	if otherServer || otherTenant || otherDomain || otherShare {
		// The databases, accounts or folders chosen there wait with it: the
		// job would look for them in the place it keeps until then.
		if !slices.Contains(held, "paths") && !slices.Equal(old.Paths, cur.Paths) {
			held = append(held, "paths")
		}
		if !slices.Contains(held, "excludes") && !slices.Equal(old.Excludes, cur.Excludes) {
			held = append(held, "excludes")
		}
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
		case "gws":
			setGWSScope(&cur.Options, gwsScopeOf(old.Options))
		case "gws_app":
			// The key stays with the domain until the approval.
			cur.Options.GWSAdmin, cur.Options.GWSClient, cur.Options.GWSKey = old.Options.GWSAdmin, old.Options.GWSClient, old.Options.GWSKey
		case "nas_url":
			// The share's account stays with the share until the approval
			// (no secret goes into the request).
			cur.Options.NASURL, cur.Options.NASUser, cur.Options.NASDomain, cur.Options.NASPassword = old.Options.NASURL, old.Options.NASUser, old.Options.NASDomain, old.Options.NASPassword
		case "sql_system":
			cur.Options.SQLSystem = old.Options.SQLSystem
		case "m365_app":
			// The app and its secret stay with the tenant until the approval.
			cur.Options.M365Tenant, cur.Options.M365Client, cur.Options.M365Secret = old.Options.M365Tenant, old.Options.M365Client, old.Options.M365Secret
		case "sql_server":
			cur.Options.SQLEngine, cur.Options.SQLInstance = old.Options.SQLEngine, old.Options.SQLInstance
		case "sql_logs":
			cur.Options.SQLLogMinutes = old.Options.SQLLogMinutes
		case "consistency":
			cur.Options.VSSMode, cur.Options.AppConsistent, cur.Options.VMwareNoQuiesce = old.Options.VSSMode, old.Options.AppConsistent, old.Options.VMwareNoQuiesce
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
		case "gws":
			same = sameGWSScope(cur.GWS, c.Before.GWS)
			if c.After.GWS != nil {
				setGWSScope(&j.Options, c.After.GWS)
			}
		case "gws_app":
			a, b := cur.GWSApp, c.Before.GWSApp
			same = a != nil && b != nil && *a == *b
			if n := c.After.GWSApp; n != nil {
				if n.Client != j.Options.GWSClient {
					// The key of another service account; the request holds
					// none. The job is saved without one and its runs fail
					// until it is entered.
					j.Options.GWSKey, j.Options.gwsKeyLater = "", true
				}
				j.Options.GWSAdmin, j.Options.GWSClient = n.Admin, n.Client
			}
		case "nas_url":
			same = cur.NASURL == c.Before.NASURL
			if !sameNASServer(j.Options.NASURL, c.After.NASURL) {
				// The request holds no secrets, and the account of the old
				// server must not be sent to another one: it has to be entered
				// again.
				j.Options.NASUser, j.Options.NASDomain, j.Options.NASPassword = "", "", ""
			}
			j.Options.NASURL = c.After.NASURL
		case "sql_system":
			same = cur.SQLSystem == c.Before.SQLSystem
			j.Options.SQLSystem = c.After.SQLSystem
		case "m365_app":
			a, b := cur.M365App, c.Before.M365App
			same = a != nil && b != nil && *a == *b
			if n := c.After.M365App; n != nil {
				if !strings.EqualFold(n.Client, j.Options.M365Client) {
					// The secret of another app; the request holds none.
					j.Options.M365Secret = ""
				}
				j.Options.M365Tenant, j.Options.M365Client = n.Tenant, n.Client
			}
		case "sql_server":
			same = cur.SQL.sameServer(c.Before.SQL)
			if n := c.After.SQL; n != nil {
				j.Options.SQLEngine, j.Options.SQLInstance = n.Engine, n.Instance
			}
		case "sql_logs":
			a, b := cur.SQL, c.Before.SQL
			same = a != nil && b != nil && a.LogMinutes == b.LogMinutes
			if n := c.After.SQL; n != nil {
				j.Options.SQLLogMinutes = n.LogMinutes
			}
		case "consistency":
			same = cur.Consistency == c.Before.Consistency
			n := c.After.Consistency
			j.Options.VSSMode, j.Options.AppConsistent, j.Options.VMwareNoQuiesce = n.VSS, n.AppConsistent, n.NoQuiesce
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

// gwsApp is the domain a Google Workspace job backs up (that of Admin) and
// the client ID of its service account (its key stays out of the request).
type gwsApp struct {
	Admin  string `json:"admin"`
	Client string `json:"client"`
}

// gwsScope is what a Google Workspace job backs up besides its accounts.
type gwsScope struct {
	NoGmail         bool     `json:"no_gmail,omitempty"`
	NoDrive         bool     `json:"no_drive,omitempty"`
	Calendar        bool     `json:"calendar,omitempty"`
	SharedDrives    bool     `json:"shared_drives,omitempty"`
	SpamTrash       bool     `json:"spam_trash,omitempty"`
	DriveIDs        []string `json:"drive_ids,omitempty"`
	ExcludeUsers    []string `json:"exclude_users,omitempty"`
	ExcludeDrive    []string `json:"exclude_drive,omitempty"` // accounts whose Drive is left out
	ExcludeDriveIDs []string `json:"exclude_drive_ids,omitempty"`
}

func gwsScopeOf(o JobOptions) *gwsScope {
	return &gwsScope{NoGmail: o.GWSNoGmail, NoDrive: o.GWSNoDrive, Calendar: o.GWSCalendar, SharedDrives: o.GWSSharedDrives, SpamTrash: o.GWSSpamTrash,
		DriveIDs: o.GWSDriveIDs, ExcludeUsers: o.GWSExcludeUsers, ExcludeDrive: o.GWSExcludeDrive, ExcludeDriveIDs: o.GWSExcludeDriveIDs}
}

func setGWSScope(o *JobOptions, g *gwsScope) {
	o.GWSNoGmail, o.GWSNoDrive, o.GWSCalendar, o.GWSSharedDrives, o.GWSSpamTrash = g.NoGmail, g.NoDrive, g.Calendar, g.SharedDrives, g.SpamTrash
	o.GWSDriveIDs, o.GWSExcludeUsers, o.GWSExcludeDrive, o.GWSExcludeDriveIDs = g.DriveIDs, g.ExcludeUsers, g.ExcludeDrive, g.ExcludeDriveIDs
}

func sameGWSScope(a, b *gwsScope) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.NoGmail == b.NoGmail && a.NoDrive == b.NoDrive && a.Calendar == b.Calendar && a.SharedDrives == b.SharedDrives && a.SpamTrash == b.SpamTrash &&
		slices.Equal(a.DriveIDs, b.DriveIDs) && slices.Equal(a.ExcludeUsers, b.ExcludeUsers) && slices.Equal(a.ExcludeDrive, b.ExcludeDrive) &&
		slices.Equal(a.ExcludeDriveIDs, b.ExcludeDriveIDs)
}

// weakens lists how cur backs up less Google Workspace data than old.
func (cur *gwsScope) weakens(old *gwsScope) []weakenReason {
	if cur == nil || old == nil {
		return nil
	}
	var out []weakenReason
	add := func(when bool, format string) {
		if when {
			out = append(out, weakenReason{Format: format})
		}
	}
	list := func(format string, items []string) {
		if len(items) > 0 {
			out = append(out, weakenReason{Format: format, Value: listValue(items)})
		}
	}
	add(cur.NoGmail && !old.NoGmail, "Gmail is no longer backed up")
	add(old.SpamTrash && !cur.SpamTrash && !cur.NoGmail, "Spam and Trash are no longer backed up")
	add(cur.NoDrive && !old.NoDrive, "Drive is no longer backed up")
	add(old.Calendar && !cur.Calendar, "Calendars and contacts are no longer backed up")
	add(old.SharedDrives && !cur.SharedDrives, "Shared drives are no longer backed up")
	if cur.SharedDrives && old.SharedDrives {
		// No IDs: every shared drive, except the excluded ones.
		switch {
		case len(cur.DriveIDs) == 0:
			list("Excluded from now on: %s", missing(cur.ExcludeDriveIDs, old.ExcludeDriveIDs))
		case len(old.DriveIDs) == 0:
			list("Instead of everything, only: %s", cur.DriveIDs)
		default:
			list("No longer backed up: %s", missing(old.DriveIDs, cur.DriveIDs))
		}
	}
	if !cur.NoDrive && !old.NoDrive {
		list("Drive no longer backed up for: %s", missing(cur.ExcludeDrive, old.ExcludeDrive))
	}
	list("Excluded from now on: %s", missing(cur.ExcludeUsers, old.ExcludeUsers))
	return out
}

func sameLimit(a, b *speedLimit) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// groupProtect are the protection settings of a job for several agents:
// those of the jobs it makes, so no setting is compared for single jobs
// only (0.80 S9: the disks left out of a Hyper-V cluster's VMs were).
func groupProtect(g JobGroup) protectSet { return protectOf(g.member(0)) }

// scopeNarrowed tells whether a job that took in new agents by itself (all,
// all Windows, ...) does so no longer for some of them. The agents there now
// are compared one by one (groupDrops).
func scopeNarrowed(old, cur JobGroup) bool {
	return old.Scope != GroupAgents && cur.Scope != old.Scope && cur.Scope != GroupAll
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
