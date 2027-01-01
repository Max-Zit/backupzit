package server

import (
	"net/url"
	"slices"
	"strconv"
	"time"

	"github.com/max-zit/backupzit/internal/api"
)

// Activity filters (#171): status, job, agent, run type and date range as
// GET parameters, so a filtered list can be bookmarked; 100 runs a page.

// runsPageSize is the number of runs on one Activity page.
const runsPageSize = 100

// runsMaxPages is the last Activity page (100,000 runs): a higher page
// number is that one, so the OFFSET of the query stays bounded.
const runsMaxPages = 1000

// runType is a choice of the run type filter: a group of run kinds.
type runType struct {
	Key, Title string
	Kinds      []string
}

// runTypes are the choices of the run type filter.
var runTypes = []runType{
	{"backup", "Backups", []string{api.KindBackup, api.KindImageBackup, api.KindVMBackup, api.KindSystemBackup, api.KindSQLBackup, api.KindSQLLog, api.KindRecover}},
	{"restore", "Restores", []string{api.KindRestore, api.KindImageRestore, api.KindImageFileRestore, api.KindVMRestore, api.KindSystemRestore, api.KindVMFileRestore,
		api.KindSQLRestore, api.KindM365Restore, api.KindVMInstant, api.KindVMInstantFinish, api.KindVMInstantDiscard}},
	{"copy", "Backup copies and replication", []string{api.KindCopy, api.KindVMReplica, api.KindVMReplicaStart}},
	{"test", "Restore tests", []string{api.KindVerify}},
	{"storage", "Storage checks and maintenance", []string{api.KindRepoCheck, api.KindRepoRepair, api.KindRepoScan, api.KindLeftoverCleanup, api.KindTargetTest}},
	{"agent", "Agent updates and logs", []string{api.KindAgentUpdate, api.KindAgentUninstall, api.KindAgentLog}},
}

// jobTypes are the job kinds offered by the activity filters.
var jobTypes = []struct{ Key, Title string }{
	{JobFiles, "Files and folders"},
	{JobNAS, "NAS / file share"},
	{JobM365, "Microsoft 365"},
	{JobImage, "Disk image"},
	{JobVM, "Virtual machines"},
	{JobSQL, "Databases"},
	{JobSystem, "Linux system"},
	{JobCopy, "Backup copy"},
}

// queryJobType ignores unknown job kinds, like the run type filter.
func queryJobType(v url.Values) string {
	for _, jt := range jobTypes {
		if jt.Key == v.Get("job_type") {
			return jt.Key
		}
	}
	return ""
}

// runTypeKinds returns the kinds of a run type choice (nil: unknown key).
func runTypeKinds(key string) []string {
	for _, t := range runTypes {
		if t.Key == key {
			return t.Kinds
		}
	}
	return nil
}

// runsQuery is the Activity filter as the page shows it.
type runsQuery struct {
	Status, Type, JobType, From, To string
	JobID, AgentID                  int64
	Page                            int // 1: the newest runs
}

// parseRunsQuery reads the filter from the query string. Unknown or
// malformed values are ignored (the list is then not narrowed by them).
// Dates are days in loc; To includes its whole day.
func parseRunsQuery(v url.Values, loc *time.Location) (runsQuery, RunFilter) {
	var q runsQuery
	var f RunFilter
	q.JobType = queryJobType(v)
	f.JobKind = q.JobType
	if st := v.Get("status"); slices.Contains(runStatuses, st) {
		q.Status, f.Status = st, st
	}
	if k := runTypeKinds(v.Get("type")); k != nil {
		q.Type, f.Kinds = v.Get("type"), k
	}
	if id, err := strconv.ParseInt(v.Get("job"), 10, 64); err == nil && id > 0 {
		q.JobID, f.JobID = id, id
	}
	if id, err := strconv.ParseInt(v.Get("agent"), 10, 64); err == nil && id > 0 {
		q.AgentID, f.AgentID = id, id
	}
	if d, err := time.ParseInLocation("2006-01-02", v.Get("from"), loc); err == nil {
		q.From, f.Since = d.Format("2006-01-02"), d
	}
	if d, err := time.ParseInLocation("2006-01-02", v.Get("to"), loc); err == nil {
		q.To, f.Until = d.Format("2006-01-02"), d.AddDate(0, 0, 1)
	}
	q.Page = 1
	if p, err := strconv.Atoi(v.Get("page")); err == nil && p > 1 {
		// A page far back is the last one kept: the database skips at most
		// runsMaxPages pages of runs.
		q.Page = min(p, runsMaxPages)
	}
	f.Offset = (q.Page - 1) * runsPageSize
	return q, f
}

// Filtered reports whether any filter is set.
func (q runsQuery) Filtered() bool {
	return q.Status != "" || q.Type != "" || q.JobType != "" || q.From != "" || q.To != "" || q.JobID != 0 || q.AgentID != 0
}

// URL returns the Activity address of this filter on page.
func (q runsQuery) URL(page int) string {
	v := url.Values{}
	if q.Status != "" {
		v.Set("status", q.Status)
	}
	if q.Type != "" {
		v.Set("type", q.Type)
	}
	if q.JobType != "" {
		v.Set("job_type", q.JobType)
	}
	if q.JobID != 0 {
		v.Set("job", strconv.FormatInt(q.JobID, 10))
	}
	if q.AgentID != 0 {
		v.Set("agent", strconv.FormatInt(q.AgentID, 10))
	}
	if q.From != "" {
		v.Set("from", q.From)
	}
	if q.To != "" {
		v.Set("to", q.To)
	}
	if page > 1 {
		v.Set("page", strconv.Itoa(page))
	}
	if len(v) == 0 {
		return "/runs"
	}
	return "/runs?" + v.Encode()
}

// dashboardRunFilter is the filter of the dashboard's Recent activity:
// run and job types, and agent updates hidden unless asked for (#171).
func dashboardRunFilter(v url.Values) (typ string, updates bool, f RunFilter) {
	f.Limit = 15
	f.JobKind = queryJobType(v)
	if k := runTypeKinds(v.Get("type")); k != nil {
		typ, f.Kinds = v.Get("type"), k
	}
	updates = v.Get("updates") == "1" || typ == "agent"
	if !updates {
		f.ExcludeKinds = []string{api.KindAgentUpdate}
	}
	return typ, updates, f
}
