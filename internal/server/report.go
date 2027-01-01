package server

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/mail"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/max-zit/backupzit/internal/api"
)

// ---- periods

// Period is a reporting interval [From, To).
type Period struct {
	Key   string // preset name or "custom"
	From  time.Time
	To    time.Time
	Label string
}

var periodPresets = []struct{ Key, Name string }{
	{"today", "Today"}, {"yesterday", "Yesterday"}, {"last7", "Last 7 days"}, {"last30", "Last 30 days"},
	{"thisweek", "This week"}, {"lastweek", "Last week"}, {"thismonth", "This month"}, {"lastmonth", "Last month"},
	{"last90", "Last 90 days"}, {"custom", "Custom range"},
}

func midnight(t time.Time) time.Time {
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, t.Location())
}

func weekStart(t time.Time) time.Time { // Monday
	d := midnight(t)
	return d.AddDate(0, 0, -((int(d.Weekday()) + 6) % 7))
}

// ResolvePeriod turns a preset (or "custom" with from/to dates, to
// inclusive) into a time range in the server's local time.
func ResolvePeriod(key, from, to string, now time.Time) (Period, error) {
	now = now.Local()
	today := midnight(now)
	p := Period{Key: key}
	switch key {
	case "today":
		p.From, p.To = today, today.AddDate(0, 0, 1)
	case "", "yesterday":
		p.Key, p.From, p.To = "yesterday", today.AddDate(0, 0, -1), today
	case "last7":
		p.From, p.To = today.AddDate(0, 0, -6), today.AddDate(0, 0, 1)
	case "last30":
		p.From, p.To = today.AddDate(0, 0, -29), today.AddDate(0, 0, 1)
	case "last90":
		p.From, p.To = today.AddDate(0, 0, -89), today.AddDate(0, 0, 1)
	case "thisweek":
		p.From, p.To = weekStart(now), today.AddDate(0, 0, 1)
	case "lastweek":
		p.To = weekStart(now)
		p.From = p.To.AddDate(0, 0, -7)
	case "thismonth":
		p.From, p.To = time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location()), today.AddDate(0, 0, 1)
	case "lastmonth":
		p.To = time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())
		p.From = p.To.AddDate(0, -1, 0)
	case "custom":
		f, err1 := time.ParseInLocation("2006-01-02", from, now.Location())
		t, err2 := time.ParseInLocation("2006-01-02", to, now.Location())
		if err1 != nil || err2 != nil {
			return p, errors.New("choose a start and end date")
		}
		if t.Before(f) {
			f, t = t, f
		}
		if t.Sub(f) > 3*366*24*time.Hour {
			return p, errors.New("a report can cover at most three years")
		}
		p.From, p.To = f, t.AddDate(0, 0, 1)
	default:
		return p, fmt.Errorf("unknown period %q", key)
	}
	last := p.To.AddDate(0, 0, -1)
	if p.From.Equal(last) {
		p.Label = p.From.Format("Mon 2 Jan 2006")
	} else {
		p.Label = p.From.Format("2 Jan 2006") + " – " + last.Format("2 Jan 2006")
	}
	return p, nil
}

// ---- report

// Report summarizes backup activity in a period.
type Report struct {
	Period    Period
	AgentName string
	JobName   string
	Generated time.Time

	Backups, Success, Warning, Failed, Restores int
	Tests, TestsFailed                          int
	Suspicious                                  int
	SuccessRate                                 float64
	BytesRead, BytesStored                      uint64
	Duration                                    time.Duration

	Jobs     []JobReport
	Days     []DayReport
	Problems []Run
	Runs     []Run
	MaxDay   int
	// VMs are the guests of the period's VM backups and VM copies, one line
	// per guest and run (#107), oldest first.
	VMs []VMLine
	// VMsLeftOut is how many guests are not listed (maxRunGuests).
	VMsLeftOut int
	// RunID: the report of one run (runReport), from RunFrom to RunTo.
	RunID          int64
	RunFrom, RunTo time.Time
	// Tag: only the agents with this tag (reporttag.go). TagUnused: no agent
	// has it; TagOutside: the chosen agent or job does not belong to it.
	Tag                   string
	TagUnused, TagOutside bool
}

// VMLine is one guest of a VM backup or copy run.
type VMLine struct {
	RunID                 int64
	At                    time.Time
	Job, Host, Kind       string
	VM, Type, Consistency string
	Size, Stored          uint64
	Disks                 int
}

type JobReport struct {
	JobID                          *int64
	Name, Hostname                 string
	Runs, Success, Warning, Failed int
	LastStatus                     string
	LastRun, LastSuccess           *time.Time
	BytesStored, ProtectedBytes    uint64
	ProtectedFiles                 uint64
	Duration                       time.Duration
	SuccessRate                    float64
	Missed                         bool   // no successful backup in the period
	LastTest                       string // status of the newest restore test
	LastTestAt                     *time.Time
	// VMs are the job's guests as its newest good run in the period saw
	// them (#107), by name.
	VMs []VMLine
	// VMsLeftOut is how many more that run has.
	VMsLeftOut int
}

type DayReport struct {
	Date                            time.Time
	Success, Warning, Failed, Total int
}

func isBackupKind(k string) bool {
	return k == api.KindBackup || k == api.KindImageBackup || k == api.KindVMBackup || k == api.KindSystemBackup || k == api.KindSQLBackup || k == api.KindSQLLog
}

// ListRunsBetween returns the runs that finished in [from, to), newest first:
// each belongs to one period, also when it ran past the end of one (C9).
func (s *Store) ListRunsBetween(ctx context.Context, from, to time.Time, agentID, jobID int64) ([]Run, error) {
	rows, err := s.db.Query(ctx, `SELECT `+reportCols+runFrom+` WHERE r.finished_at >= $1 AND r.finished_at < $2 AND r.kind <> 'vmware-probe'
		AND ($3::bigint=0 OR r.agent_id=$3) AND ($4::bigint=0 OR r.job_id=$4) ORDER BY r.finished_at DESC, r.id DESC LIMIT 50000`, from, to, agentID, jobID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, reportRun())
}

type runStats struct {
	Files       uint64 `json:"files"`
	Bytes       uint64 `json:"bytes"`
	BytesRead   uint64 `json:"bytes_read"`
	BytesStored uint64 `json:"bytes_stored"`
}

// BuildReport computes the report for a period.
func (s *Store) BuildReport(ctx context.Context, p Period, f ReportFilter) (*Report, error) {
	if f.Tag != "" {
		return s.buildTagReport(ctx, p, f)
	}
	runs, err := s.ListRunsBetween(ctx, p.From, p.To, f.AgentID, f.JobID)
	if err != nil {
		return nil, err
	}
	rep := reportOf(p, runs)
	if f.AgentID != 0 {
		if a, err := s.GetAgent(ctx, f.AgentID); err == nil {
			rep.AgentName = a.Name()
		}
	}
	if f.JobID != 0 {
		if j, err := s.GetJob(ctx, f.JobID); err == nil {
			rep.JobName = j.Name
		}
	}
	return rep, nil
}

// runReport is the report of one finished run, attached to its email when
// the job asks for it (#107): the same figures, PDF and CSVs as a report of
// the job, built from the run itself.
func runReport(r Run) *Report {
	from := r.QueuedAt
	if r.StartedAt != nil {
		from = *r.StartedAt
	}
	to := from
	if r.FinishedAt != nil {
		to = *r.FinishedAt
	}
	from, to = from.Local(), to.Local()
	rep := reportOf(Period{Key: "run", From: midnight(from), To: midnight(to).AddDate(0, 0, 1)}, []Run{r})
	rep.RunID, rep.RunFrom, rep.RunTo = r.ID, from, to
	rep.JobName, rep.AgentName = deref(r.JobName), r.Hostname
	rep.Period.Label = rep.periodText()
	return rep
}

// reportOf computes the report of runs (newest first) in a period.
func reportOf(p Period, runs []Run) *Report {
	rep := &Report{Period: p, Generated: time.Now(), Runs: runs}
	days := map[string]*DayReport{}
	for d := p.From; d.Before(p.To); d = d.AddDate(0, 0, 1) {
		dr := &DayReport{Date: d}
		days[d.Format("2006-01-02")] = dr
		rep.Days = append(rep.Days, *dr)
	}
	jobs := map[string]*JobReport{}
	tests := map[string]Run{}
	var order []string
	for i := len(runs) - 1; i >= 0; i-- { // oldest first
		r := runs[i]
		if r.Kind == api.KindVerify && r.FinishedAt != nil {
			rep.Tests++
			if r.Status == api.StatusFailed {
				rep.TestsFailed++
				rep.Problems = append([]Run{r}, rep.Problems...)
			}
			tests[fmt.Sprintf("%d/%s", r.AgentID, deref(r.JobName))] = r // oldest first: newest wins
			continue
		}
		origKind := r.Kind
		if r.Kind == api.KindCopy {
			r.Kind = api.KindBackup // copies count like backups of their job
		}
		if !isBackupKind(r.Kind) {
			if strings.Contains(r.Kind, "restore") {
				rep.Restores++
			}
			continue
		}
		if r.Status != api.StatusSuccess && r.Status != api.StatusWarning && r.Status != api.StatusFailed {
			continue // still queued or running
		}
		rep.Backups++
		var st runStats
		if len(r.Stats) > 0 {
			_ = json.Unmarshal(r.Stats, &st)
		}
		rep.BytesRead += st.BytesRead
		rep.BytesStored += st.BytesStored
		rep.Duration += r.Duration()
		key := fmt.Sprintf("%d/%s", r.AgentID, deref(r.JobName))
		jr := jobs[key]
		if jr == nil {
			jr = &JobReport{JobID: r.JobID, Name: deref(r.JobName), Hostname: r.Hostname}
			if jr.Name == "" {
				jr.Name = "(ad hoc)"
			}
			jobs[key] = jr
			order = append(order, key)
		}
		jr.Runs++
		jr.BytesStored += st.BytesStored
		jr.Duration += r.Duration()
		jr.LastStatus = r.Status
		at := r.QueuedAt
		if r.FinishedAt != nil {
			at = *r.FinishedAt
		}
		jr.LastRun = &at
		dr := days[at.Local().Format("2006-01-02")]
		switch r.Status {
		case api.StatusSuccess:
			rep.Success++
			jr.Success++
		case api.StatusWarning:
			rep.Warning++
			jr.Warning++
		case api.StatusFailed:
			rep.Failed++
			jr.Failed++
		}
		if r.Status != api.StatusFailed {
			jr.LastSuccess = &at
			jr.ProtectedBytes, jr.ProtectedFiles = st.Bytes, st.Files
			if lines, left := vmLines(r, origKind, at, jr.Name); len(lines)+left > 0 {
				rep.VMs = append(rep.VMs, lines...)
				rep.VMsLeftOut += left
				jr.VMs, jr.VMsLeftOut = lines, left // the newest good run wins
			}
		}
		if r.Anomaly != "" {
			rep.Suspicious++
		}
		if r.Status == api.StatusFailed || r.Status == api.StatusWarning || r.Anomaly != "" {
			rep.Problems = append([]Run{r}, rep.Problems...) // newest first
		}
		if dr != nil {
			dr.Total++
			switch r.Status {
			case api.StatusSuccess:
				dr.Success++
			case api.StatusWarning:
				dr.Warning++
			case api.StatusFailed:
				dr.Failed++
			}
		}
	}
	for i := range rep.Days {
		rep.Days[i] = *days[rep.Days[i].Date.Format("2006-01-02")]
		if rep.Days[i].Total > rep.MaxDay {
			rep.MaxDay = rep.Days[i].Total
		}
	}
	if rep.Backups > 0 {
		rep.SuccessRate = 100 * float64(rep.Success+rep.Warning) / float64(rep.Backups)
	}
	for _, k := range order {
		jr := jobs[k]
		jr.SuccessRate = 100 * float64(jr.Success+jr.Warning) / float64(jr.Runs)
		jr.Missed = jr.LastSuccess == nil
		if t, ok := tests[k]; ok {
			jr.LastTest, jr.LastTestAt = t.Status, t.FinishedAt
		}
		rep.Jobs = append(rep.Jobs, *jr)
	}
	sort.Slice(rep.Jobs, func(i, j int) bool {
		if rep.Jobs[i].Hostname != rep.Jobs[j].Hostname {
			return rep.Jobs[i].Hostname < rep.Jobs[j].Hostname
		}
		return rep.Jobs[i].Name < rep.Jobs[j].Name
	})
	if len(rep.Problems) > 200 {
		rep.Problems = rep.Problems[:200]
	}
	return rep
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// Scope describes the report's filters for titles.
func (rep *Report) Scope() string { return rep.ScopeIn(languages[0]) }

// ScopeIn is Scope in a language.
func (rep *Report) ScopeIn(l *language) string {
	var parts []string
	if rep.Tag != "" {
		parts = append(parts, l.T("tag %s", rep.Tag))
	}
	switch {
	case rep.JobName != "":
		parts = append(parts, l.T("job %s", rep.JobName))
	case rep.AgentName != "":
		parts = append(parts, l.T("agent %s", rep.AgentName))
	}
	if len(parts) == 0 {
		return l.T("all agents")
	}
	return strings.Join(parts, ", ")
}

// periodText is the report period with numeric dates, the same in every
// language (the console page shows Period.Label).
func (rep *Report) periodText() string {
	if rep.RunID != 0 {
		end := rep.RunTo.Format("15:04")
		if !midnight(rep.RunTo).Equal(midnight(rep.RunFrom)) {
			end = rep.RunTo.Format("2006-01-02 15:04")
		}
		return rep.RunFrom.Format("2006-01-02 15:04") + " – " + end
	}
	last := rep.Period.To.AddDate(0, 0, -1)
	if rep.Period.From.Equal(last) {
		return rep.Period.From.Format("2006-01-02")
	}
	return rep.Period.From.Format("2006-01-02") + " – " + last.Format("2006-01-02")
}

// CSV lists every backup run of the report.
func (rep *Report) CSV() []byte {
	var b bytes.Buffer
	w := csv.NewWriter(&b)
	_ = w.Write([]string{"run", "type", "agent", "job", "status", "queued", "started", "finished", "duration_s", "files", "size_bytes", "read_bytes", "uploaded_bytes", "message"})
	for i := len(rep.Runs) - 1; i >= 0; i-- {
		r := rep.Runs[i]
		var st runStats
		if len(r.Stats) > 0 {
			_ = json.Unmarshal(r.Stats, &st)
		}
		ts := func(t *time.Time) string {
			if t == nil {
				return ""
			}
			return t.Local().Format("2006-01-02 15:04:05")
		}
		_ = w.Write([]string{strconv.FormatInt(r.ID, 10), r.Kind, csvSafe(r.Hostname), csvSafe(deref(r.JobName)), r.Status,
			r.QueuedAt.Local().Format("2006-01-02 15:04:05"), ts(r.StartedAt), ts(r.FinishedAt),
			strconv.Itoa(int(r.Duration().Seconds())), strconv.FormatUint(st.Files, 10), strconv.FormatUint(st.Bytes, 10),
			strconv.FormatUint(st.BytesRead, 10), strconv.FormatUint(st.BytesStored, 10), csvSafe(r.Message)})
	}
	w.Flush()
	return b.Bytes()
}

// csvSafe defuses spreadsheet formulas in values that come from agents or
// users ("CSV injection").
func csvSafe(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}

// jobFigures are a job's size of the newest backup, the data uploaded and
// the run time of its backups in the period (#107).
func jobFigures(l *language, j JobReport) string {
	return l.T("protected %s, uploaded %s, run time %s", humanBytes(j.ProtectedBytes), humanBytes(j.BytesStored), reportDuration(j.Duration))
}

// reportDuration rounds like the console pages: seconds below a minute,
// minutes above.
func reportDuration(d time.Duration) string {
	if d < time.Minute {
		return d.Round(time.Second).String()
	}
	return d.Round(time.Minute).String()
}

// Text renders the report for email.
func (rep *Report) Text(l *language, consoleURL string) string {
	var b strings.Builder
	b.WriteString(l.T("BackupZit report: %s (%s)", rep.periodText(), rep.ScopeIn(l)) + "\n\n")
	if note := rep.NoteIn(l); note != "" {
		b.WriteString(note + "\n\n")
	}
	if note := rep.LeftOutIn(l); note != "" {
		b.WriteString(note + "\n\n")
	}
	b.WriteString(l.T("Backups: %d (successful %d, with warnings %d, failed %d)", rep.Backups, rep.Success, rep.Warning, rep.Failed) + "\n")
	b.WriteString(l.T("Success rate: %.1f %%", rep.SuccessRate) + "\n")
	b.WriteString(l.T("Data read: %s", humanBytes(rep.BytesRead)) + "\n")
	b.WriteString(l.T("Uploaded: %s", humanBytes(rep.BytesStored)) + "\n")
	b.WriteString(l.T("Restores: %d", rep.Restores) + "\n\n")
	if len(rep.Jobs) > 0 {
		title := l.T("Jobs")
		b.WriteString(title + "\n" + strings.Repeat("-", len([]rune(title))) + "\n")
		for _, j := range rep.Jobs {
			last := l.T("never")
			if j.LastSuccess != nil {
				last = j.LastSuccess.Local().Format("2006-01-02 15:04")
			}
			fmt.Fprintf(&b, "%-28s %-20s %s\n", trunc(j.Name, 28), trunc(j.Hostname, 20),
				l.T("runs %d, successful %d, with warnings %d, failed %d, last good: %s", j.Runs, j.Success, j.Warning, j.Failed, last))
			if j.Runs > 0 {
				fmt.Fprintf(&b, "%-49s %s\n", "", jobFigures(l, j))
			}
			vms, more := j.shownVMs()
			for _, v := range vms { // #107
				fmt.Fprintf(&b, "%-49s %s\n", "", vmFigures(l, v))
			}
			if more > 0 {
				fmt.Fprintf(&b, "%-49s %s\n", "", l.T("... and %d more", more))
			}
		}
		b.WriteString("\n")
	}
	if len(rep.Problems) > 0 {
		title := l.T("Problems")
		b.WriteString(title + "\n" + strings.Repeat("-", len([]rune(title))) + "\n")
		for i, r := range rep.Problems {
			if i == 30 {
				b.WriteString(l.T("... and %d more (see the attached CSV)", len(rep.Problems)-30) + "\n")
				break
			}
			fmt.Fprintf(&b, "#%d %s %s %s %s: %s\n", r.ID, r.QueuedAt.Local().Format("2006-01-02 15:04"), strings.ToUpper(l.T(r.Status)),
				deref(r.JobName), r.Hostname, trunc(r.Message, 200))
		}
		b.WriteString("\n")
	}
	if consoleURL != "" {
		fmt.Fprintf(&b, "%s %s/reports\n", l.T("Console:"), strings.TrimRight(consoleURL, "/"))
	}
	return b.String()
}

func trunc(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

func (rep *Report) Subject(l *language) string {
	return "[BackupZit] " + l.T("Report %s (%s): %s", rep.periodText(), rep.ScopeIn(l), reportState(l, rep.Failed > 0 || rep.TagUnused || rep.TagOutside, rep.Warning > 0))
}

func (rep *Report) FileName() string {
	if rep.RunID != 0 {
		return fmt.Sprintf("backupzit-run-%d.csv", rep.RunID)
	}
	scope := ""
	if rep.Tag != "" {
		scope = tagFilePart(rep.Tag) + "-"
	}
	return fmt.Sprintf("backupzit-report-%s%s-%s.csv", scope, rep.Period.From.Format("20060102"), rep.Period.To.AddDate(0, 0, -1).Format("20060102"))
}

// ---- web

func (s *Server) reportFromRequest(r *http.Request) (*Report, error) {
	q := r.URL.Query()
	if r.Method == http.MethodPost {
		q = r.PostForm
	}
	p, err := ResolvePeriod(q.Get("period"), q.Get("from"), q.Get("to"), time.Now())
	if err != nil {
		return nil, err
	}
	agentID, _ := strconv.ParseInt(q.Get("agent"), 10, 64)
	jobID, _ := strconv.ParseInt(q.Get("job"), 10, 64)
	tag, err := cleanLabel(q.Get("tag"), maxTagLen, errTagControl, errTagLong)
	if err != nil {
		return nil, err
	}
	return s.store.BuildReport(r.Context(), p, ReportFilter{AgentID: agentID, JobID: jobID, Tag: tag})
}

func (s *Server) handleReports(w http.ResponseWriter, r *http.Request, user string) {
	agents, err := s.store.ListAgents(r.Context())
	if err != nil {
		s.serverError(w, err)
		return
	}
	jobs, err := s.store.ListJobs(r.Context())
	if err != nil {
		s.serverError(w, err)
		return
	}
	schedules, err := s.store.ListReportSchedules(r.Context())
	if err != nil {
		s.serverError(w, err)
		return
	}
	pd := pageData{Title: "Reports", Nav: "reports", User: user}
	rep, err := s.reportFromRequest(r)
	if err != nil {
		pd.Error = err.Error()
	}
	q := r.URL.Query()
	if q.Get("period") == "" {
		q.Set("period", "last7")
		if rep2, err := s.reportFromRequest(&http.Request{Method: http.MethodGet, URL: &url.URL{RawQuery: q.Encode()}}); err == nil {
			rep2.Generated = time.Now()
			rep = rep2
		}
	}
	tags, tag := tagChoices(agents, q.Get("tag"))
	pd.Data = map[string]any{"Report": rep, "Tags": tags, "Tag": tag, "Agents": agents, "Jobs": jobs, "Presets": periodPresets, "Q": q,
		"Query": q.Encode(), "Schedules": schedules}
	s.render(w, r, "reports", pd)
}

func (s *Server) handleReportCSV(w http.ResponseWriter, r *http.Request, _ string) {
	rep, err := s.reportFromRequest(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if r.URL.Query().Get("vms") == "1" { // one line per VM and run (#107)
		setAttachment(w, rep.VMFileName(), "text/csv; charset=utf-8", -1)
		_, _ = w.Write(rep.VMCSV())
		return
	}
	setAttachment(w, rep.FileName(), "text/csv; charset=utf-8", -1)
	_, _ = w.Write(rep.CSV())
}

func (s *Server) handleReportEmail(w http.ResponseWriter, r *http.Request, _ string) {
	_ = r.ParseForm()
	back := "/reports?" + r.PostForm.Encode()
	rep, err := s.reportFromRequest(r)
	if err != nil {
		redirectErr(w, r, back, err)
		return
	}
	var e EmailSettings
	if err := s.store.GetSetting(r.Context(), settingEmail, &e); err != nil || e.Host == "" || len(e.To) == 0 {
		redirectErr(w, r, back, errors.New("configure email under Settings first"))
		return
	}
	if to := splitAddrs(r.PostForm.Get("to")); len(to) > 0 {
		e.To = to
	}
	if err := checkAddrs(e.To); err != nil {
		redirectErr(w, r, back, err)
		return
	}
	atts, note := reportAttachments(r.Context(), rep, notifyLanguage(e), s.consoleURL())
	if err := sendMailWith(r.Context(), e, rep.Subject(notifyLanguage(e)), rep.Text(notifyLanguage(e), s.consoleURL())+note, atts); err != nil {
		redirectErr(w, r, back, fmt.Errorf("send report: %w", err))
		return
	}
	s.audit(r, "report.send", "%s to %s", rep.FileName(), strings.Join(e.To, ", "))
	redirectMsg(w, r, back, "Report sent to "+strings.Join(e.To, ", ")+".")
}

func (s *Server) consoleURL() string { return s.ConsoleURL() }

func checkAddrs(list []string) error {
	for _, a := range list {
		if _, err := mail.ParseAddress(a); err != nil || strings.ContainsAny(a, "<>\r\n") {
			return fmt.Errorf("invalid email address %q", a)
		}
	}
	return nil
}

// ---- scheduled reports

type ReportSchedule struct {
	ID         int64
	Name       string
	Frequency  string // daily | weekly | monthly
	AgentID    *int64
	JobID      *int64
	AgentName  *string
	JobName    *string
	Tag        string // only the agents with this tag when the report is made; "" = no tag
	Recipients []string
	Hour       int
	LastPeriod string
	// Failures counts the tries of the present period that failed, LastError
	// says why; the next one is at RetryAt. AttemptAt is when the last began.
	Failures           int
	AttemptAt, RetryAt *time.Time
	LastError          string
	// BegunAt is when the first of them began: the report stays the one of
	// that day, also when a later try is after midnight.
	BegunAt *time.Time
}

// reportRetries is how long a report waits after each failed try: a mail server
// that restarts is back in minutes. The last one repeats.
var reportRetries = []time.Duration{5 * time.Minute, 15 * time.Minute, 30 * time.Minute, time.Hour, 2 * time.Hour, 4 * time.Hour, 8 * time.Hour, 12 * time.Hour}

func reportRetry(n int) time.Duration {
	return reportRetries[min(max(n, 1), len(reportRetries))-1]
}

// due is the period to report on at now: the one begun before and not sent yet,
// until the next report is due; then that one, with tries of its own.
func (rs *ReportSchedule) due(now time.Time) (p Period, key string, ok bool) {
	p, key = rs.periodFor(now)
	next := key != rs.LastPeriod && now.Local().Hour() >= rs.Hour
	if rs.BegunAt != nil && !rs.BegunAt.After(now.Add(clockSlack)) {
		if old, oldKey := rs.periodFor(*rs.BegunAt); oldKey == key || !next {
			return old, oldKey, true
		}
	}
	rs.Failures, rs.BegunAt, rs.RetryAt = 0, &now, nil
	return p, key, next
}

// periodFor returns the completed period a schedule reports on at now.
func (rs ReportSchedule) periodFor(now time.Time) (Period, string) {
	key := map[string]string{"daily": "yesterday", "weekly": "lastweek", "monthly": "lastmonth"}[rs.Frequency]
	p, _ := ResolvePeriod(key, "", "", now)
	return p, rs.Frequency + ":" + p.From.Format("2006-01-02")
}

func (rs ReportSchedule) Describe() string { return rs.DescribeIn(languages[0]) }

// DescribeIn is Describe in a console language.
func (rs ReportSchedule) DescribeIn(l *language) string {
	switch rs.Frequency {
	case "daily":
		return l.T("Every day at %02d:00, covering the previous day", rs.Hour)
	case "weekly":
		return l.T("Every Monday at %02d:00, covering the previous week", rs.Hour)
	case "monthly":
		return l.T("On the 1st of every month at %02d:00, covering the previous month", rs.Hour)
	}
	return rs.Frequency
}

func (s *Store) ListReportSchedules(ctx context.Context) ([]ReportSchedule, error) {
	rows, err := s.db.Query(ctx, `SELECT rs.id, rs.name, rs.frequency, rs.agent_id, rs.job_id, `+agentNameSQL+`, j.name, rs.tag, rs.recipients, rs.hour, rs.last_period, rs.failures, rs.attempt_at, rs.retry_at, rs.last_error, rs.begun_at
		FROM report_schedules rs LEFT JOIN agents a ON a.id=rs.agent_id LEFT JOIN jobs j ON j.id=rs.job_id ORDER BY rs.name`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (ReportSchedule, error) {
		var x ReportSchedule
		err := r.Scan(&x.ID, &x.Name, &x.Frequency, &x.AgentID, &x.JobID, &x.AgentName, &x.JobName, &x.Tag, &x.Recipients, &x.Hour, &x.LastPeriod, &x.Failures, &x.AttemptAt, &x.RetryAt, &x.LastError, &x.BegunAt)
		return x, err
	})
}

func (s *Store) CreateReportSchedule(ctx context.Context, x ReportSchedule) (int64, error) {
	x.Name = strings.TrimSpace(x.Name)
	if x.Name == "" {
		return 0, errors.New("name is required")
	}
	if x.Frequency != "daily" && x.Frequency != "weekly" && x.Frequency != "monthly" {
		return 0, errors.New("choose daily, weekly or monthly")
	}
	if x.Hour < 0 || x.Hour > 23 {
		return 0, errors.New("hour must be 0-23")
	}
	if err := checkAddrs(x.Recipients); err != nil {
		return 0, err
	}
	tag, err := cleanLabel(x.Tag, maxTagLen, errTagControl, errTagLong)
	if err != nil {
		return 0, err
	}
	if x.Recipients == nil {
		x.Recipients = []string{}
	}
	// The first report is the next completed period, not the current one.
	_, key := x.periodFor(time.Now())
	var id int64
	err = s.db.QueryRow(ctx, `INSERT INTO report_schedules(name, frequency, agent_id, job_id, tag, recipients, hour, last_period)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8) RETURNING id`, x.Name, x.Frequency, x.AgentID, x.JobID, tag, x.Recipients, x.Hour, key).Scan(&id)
	return id, err
}

func (s *Store) DeleteReportSchedule(ctx context.Context, id int64) error {
	_, err := s.db.Exec(ctx, `DELETE FROM report_schedules WHERE id=$1`, id)
	return err
}

func optionalID(v string) *int64 {
	id, err := strconv.ParseInt(v, 10, 64)
	if err != nil || id <= 0 {
		return nil
	}
	return &id
}

func (s *Server) handleReportScheduleCreate(w http.ResponseWriter, r *http.Request, _ string) {
	hour, _ := strconv.Atoi(r.FormValue("hour"))
	x := ReportSchedule{Name: r.FormValue("name"), Frequency: r.FormValue("frequency"), Hour: hour,
		AgentID: optionalID(r.FormValue("agent")), JobID: optionalID(r.FormValue("job")), Tag: strings.TrimSpace(r.FormValue("tag")), Recipients: splitAddrs(r.FormValue("recipients"))}
	if _, err := s.store.CreateReportSchedule(r.Context(), x); err != nil {
		redirectErr(w, r, "/reports#scheduled", err)
		return
	}
	scope := ""
	if x.Tag != "" {
		scope = fmt.Sprintf(", tag %q", x.Tag)
	}
	s.audit(r, "report_schedule.create", "%q, %s%s, to %s", x.Name, x.Frequency, scope, strings.Join(x.Recipients, ", "))
	redirectMsg(w, r, "/reports", "Scheduled report created.")
}

func (s *Server) handleReportScheduleDelete(w http.ResponseWriter, r *http.Request, _ string) {
	id, _ := pathID(r)
	if err := s.store.DeleteReportSchedule(r.Context(), id); err != nil {
		redirectErr(w, r, "/reports", err)
		return
	}
	s.audit(r, "report_schedule.delete", "scheduled report %d", id)
	redirectMsg(w, r, "/reports", "Scheduled report removed.")
}

// scheduledReports sends reports whose period has completed.
func (n *Notifier) scheduledReports(ctx context.Context, l *language, e EmailSettings, now time.Time) {
	list, err := n.store.ListReportSchedules(ctx)
	if err != nil {
		n.log.Error("report schedules", "err", err)
		return
	}
	for _, rs := range list {
		given := rs.Failures
		p, key, due := rs.due(now)
		if !due {
			continue
		}
		if given > 0 && rs.Failures == 0 {
			n.log.Error("a scheduled report was never sent: the next one is due", "report", rs.Name, "tries", given)
		}
		if rs.RetryAt != nil && now.Before(*rs.RetryAt) && !rs.RetryAt.After(now.Add(12*time.Hour+clockSlack)) {
			continue
		}
		// Noted before it begins: a report that takes the console down with it
		// must not be tried again at once after the restart.
		if _, err := n.store.db.Exec(ctx, `UPDATE report_schedules SET failures=$4, attempt_at=$2, retry_at=$3, last_error='', begun_at=$5 WHERE id=$1`,
			rs.ID, now, now.Add(reportRetry(rs.Failures+1)), rs.Failures+1, rs.BegunAt); err != nil {
			n.log.Error("note the try of a scheduled report", "report", rs.Name, "err", err)
			continue
		}
		failed := func(what string, err error) {
			n.log.Error(what, "report", rs.Name, "failures", rs.Failures+1, "err", err)
			if _, err := n.store.db.Exec(ctx, `UPDATE report_schedules SET last_error=$2 WHERE id=$1`, rs.ID, clip(err.Error(), 500)); err != nil {
				n.log.Error("note a failed scheduled report", "report", rs.Name, "err", err)
			}
		}
		f := ReportFilter{Tag: rs.Tag}
		if rs.AgentID != nil {
			f.AgentID = *rs.AgentID
		}
		if rs.JobID != nil {
			f.JobID = *rs.JobID
		}
		rep, err := n.store.BuildReport(ctx, p, f)
		if err != nil {
			failed("build scheduled report", err)
			continue
		}
		to := e
		if len(rs.Recipients) > 0 {
			to.To = rs.Recipients
		}
		atts, note := reportAttachments(ctx, rep, l, n.publicURL())
		if ctx.Err() != nil {
			// The console stops: sent whole after the next start.
			_, _ = n.store.db.Exec(context.WithoutCancel(ctx), `UPDATE report_schedules SET failures=$2, retry_at=NULL WHERE id=$1`, rs.ID, rs.Failures)
			return
		}
		if err := n.sendWith(ctx, to, rep.Subject(l), rep.Text(l, n.publicURL())+note, atts); err != nil {
			failed("send scheduled report", err)
			continue
		}
		if _, err := n.store.db.Exec(ctx, `UPDATE report_schedules SET last_period=$2, failures=0, retry_at=NULL, last_error='', begun_at=NULL WHERE id=$1`, rs.ID, key); err != nil {
			n.log.Error("note a sent report", "report", rs.Name, "err", err)
		}
		n.log.Info("scheduled report sent", "report", rs.Name, "period", p.Label)
	}
}

// reportAttention lists the scheduled reports that could not be sent.
func (s *Server) reportAttention(ctx context.Context, l *language, now time.Time) []Attention {
	list, err := s.store.ListReportSchedules(ctx)
	if err != nil {
		s.log.Error("dashboard: read the report schedules", "err", err)
		return nil
	}
	var out []Attention
	for _, rs := range list {
		// One without an error is being made now, or ended with the console.
		if rs.Failures == 0 || rs.LastError == "" && rs.AttemptAt != nil && now.Sub(*rs.AttemptAt) < 15*time.Minute {
			continue
		}
		why := rs.LastError
		if why == "" {
			why = l.T("the console stopped while it was being made")
		}
		next := now
		if rs.RetryAt != nil && rs.RetryAt.After(now) {
			next = *rs.RetryAt
		}
		out = append(out, Attention{Severity: "warning", Title: l.T("Report %s", rs.Name), Link: "/reports#scheduled",
			Detail: l.T("could not be sent (%d tries): %s. Next try: %s", rs.Failures, why, next.Local().Format("2006-01-02 15:04"))})
	}
	return out
}

// Bar is one stacked column of the daily chart, in SVG units (viewBox
// 0 0 1000 200, bars grow up from y=180).
type Bar struct {
	X, W              float64
	Ok, Warn, Fail    float64 // heights
	OkY, WarnY, FailY float64
	Label, Title      string
	ShowLabel         bool
}

func (rep *Report) Bars() []Bar {
	n := len(rep.Days)
	if n == 0 {
		return nil
	}
	slot := 1000.0 / float64(n)
	w := slot * 0.7
	max := float64(rep.MaxDay)
	if max == 0 {
		max = 1
	}
	every := (n + 13) / 14 // at most ~14 labels
	var out []Bar
	for i, d := range rep.Days {
		b := Bar{X: float64(i)*slot + (slot-w)/2, W: w}
		b.Ok = 160 * float64(d.Success) / max
		b.Warn = 160 * float64(d.Warning) / max
		b.Fail = 160 * float64(d.Failed) / max
		b.OkY = 180 - b.Ok
		b.WarnY = b.OkY - b.Warn
		b.FailY = b.WarnY - b.Fail
		b.Label = d.Date.Format("2 Jan")
		b.ShowLabel = i%every == 0
		b.Title = fmt.Sprintf("%s: %d ok, %d warnings, %d failed", d.Date.Format("Mon 2 Jan"), d.Success, d.Warning, d.Failed)
		out = append(out, b)
	}
	return out
}

// vmLines lists the guests of a good VM backup or copy run (#107), and how
// many more it has.
func vmLines(r Run, kind string, at time.Time, job string) ([]VMLine, int) {
	r.Kind = kind
	d := reportGuests(r, maxReportGuests)
	if d == nil {
		return nil, 0
	}
	out := make([]VMLine, 0, len(d.Guests))
	for _, g := range d.Guests {
		out = append(out, VMLine{RunID: r.ID, At: at, Job: job, Host: r.Hostname, Kind: kind, VM: g.Name, Type: g.Type,
			Consistency: g.Consistency, Size: g.Size, Stored: g.Stored, Disks: g.Disks})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].VM < out[j].VM })
	return out, d.LeftOut
}

// maxListedVMs is how many guests of a job the text and the PDF of a report
// list.
const maxListedVMs = 500

// shownVMs are the guests of the job for the text and the PDF, and how many
// more there are.
func (j JobReport) shownVMs() ([]VMLine, int) {
	n := min(len(j.VMs), maxListedVMs)
	return j.VMs[:n], len(j.VMs) - n + j.VMsLeftOut
}

// LeftOutIn says that the report does not list every guest ("" when it does).
func (rep *Report) LeftOutIn(l *language) string {
	if rep.VMsLeftOut == 0 {
		return ""
	}
	return l.T("%d lines of virtual machines are left out of this report: of one backup it lists at most %d.", rep.VMsLeftOut, maxRunGuests)
}

// VMCSV lists every guest of the period's VM backups and copies, one line
// per guest and run (#107).
func (rep *Report) VMCSV() []byte {
	var b bytes.Buffer
	w := csv.NewWriter(&b)
	_ = w.Write([]string{"run", "type", "finished", "agent", "job", "vm", "guest_type", "disks", "size_bytes", "stored_bytes", "consistency"})
	for _, v := range rep.VMs {
		_ = w.Write([]string{strconv.FormatInt(v.RunID, 10), v.Kind, v.At.Local().Format("2006-01-02 15:04:05"), csvSafe(v.Host), csvSafe(v.Job),
			csvSafe(v.VM), csvSafe(v.Type), strconv.Itoa(v.Disks), strconv.FormatUint(v.Size, 10), strconv.FormatUint(v.Stored, 10), csvSafe(v.Consistency)})
	}
	w.Flush()
	return b.Bytes()
}

// VMFileName is the file name of VMCSV.
func (rep *Report) VMFileName() string {
	return strings.TrimSuffix(rep.FileName(), ".csv") + "-vms.csv"
}

// vmFigures is a job's guest line in the report: name, size and how
// consistent its newest backup was (#107).
func vmFigures(l *language, v VMLine) string {
	return l.T("VM %s: %s, %s", v.VM, humanBytes(v.Size), l.T(consistencyWord(v.Consistency)))
}

// consistencyWord shortens a guest's consistency to its kind.
func consistencyWord(c string) string {
	switch {
	case strings.HasPrefix(c, "application"):
		return "application-consistent"
	case strings.HasPrefix(c, "crash"):
		return "crash-consistent"
	case c == "":
		return "consistency unknown"
	}
	return c
}
