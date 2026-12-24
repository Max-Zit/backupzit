package server_test

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/server"
	"github.com/max-zit/backupzit/internal/testutil"
)

// tagLab is a console with two customers: agents a1 and a2 have the tag
// "Kunde A" (a2 in small letters), b has "Kunde B", px has none. Whatever
// belongs to the customers carries "alpha" or "bravo" in its name or
// message, and what px says about itself "pxsecret".
type tagLab struct {
	*env
	agent map[string]int64
	job   map[string]int64
	at    time.Time
}

func newTagLab(t *testing.T) *tagLab {
	t.Helper()
	x := &tagLab{env: setup(t), agent: map[string]int64{}, job: map[string]int64{}}
	y, m, d := time.Now().AddDate(0, 0, -1).Date()
	x.at = time.Date(y, m, d, 12, 0, 0, 0, time.Local) // yesterday: the daily report's period
	tid, err := x.store.CreateTarget(x.ctx, server.Target{Name: "nas", Kind: "local", URL: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range []struct {
		key, host string
		tags      []string
	}{{"a1", "alpha-1", []string{"Office", "Kunde A"}}, {"a2", "alpha-2", []string{"kunde a"}}, {"b", "bravo-1", []string{"Kunde B"}}, {"px", "pxsecret", nil}} {
		var id int64
		if err := x.pool.QueryRow(x.ctx, `INSERT INTO agents(uuid, secret_hash, hostname, repo_dir, version, last_seen_at) VALUES($1,'x',$2,$3,'0.81.0',now()) RETURNING id`,
			"u-"+a.key, a.host, "dir_"+a.key).Scan(&id); err != nil {
			t.Fatal(err)
		}
		x.agent[a.key] = id
		x.tag(t, a.key, a.tags...)
	}
	for _, j := range []struct{ key, agent, kind, source string }{
		{"alpha files", "a1", "files", ""}, {"alpha vms", "a1", "vm", ""}, {"alpha two", "a2", "files", ""},
		{"bravo files", "b", "files", ""}, {"bravo vms", "b", "vm", ""},
		{"alpha copy", "a2", "copy", "alpha files"},
		// Copies across the customers: in neither report.
		{"bravo on alpha", "a1", "copy", "bravo files"}, {"alpha on bravo", "b", "copy", "alpha files"},
	} {
		var src *int64
		if j.source != "" {
			id := x.job[j.source]
			src = &id
		}
		var id int64
		if err := x.pool.QueryRow(x.ctx, `INSERT INTO jobs(agent_id, target_id, name, paths, kind, source_job_id, schedule) VALUES($1,$2,$3,'{/data}',$4,$5,'manual') RETURNING id`,
			x.agent[j.agent], tid, j.key, j.kind, src).Scan(&id); err != nil {
			t.Fatal(err)
		}
		x.job[j.key] = id
	}
	guests := func(n string) string {
		return fmt.Sprintf(`{"guests":[{"vmid":1,"type":"vmware","name":%q,"consistency":"crash-consistent","disks":1,"size":10,"stored":5}]}`, n)
	}
	for _, r := range []struct{ agent, job, name, kind, status, trigger, repo, part, msg, details string }{
		{"a1", "alpha files", "", "backup", "success", "schedule", "/nas/dir_a1", "", "alpha ok", ""},
		{"a2", "alpha two", "", "backup", "failed", "schedule", "/nas/dir_a2", "", "alpha disk full", ""},
		{"a2", "alpha copy", "", "copy", "success", "schedule", "/off/dir_a1", "", "alpha copied", ""},
		{"a1", "alpha files", "", "verify", "success", "schedule", "/nas/dir_a1", "", "alpha tested", ""},
		// A VMware job split over its proxies: the part of px is the job's.
		{"a1", "alpha vms", "", "vm-backup", "success", "schedule", "/nas/esx", "proxy:1", "alpha part 1", guests("alpha-vm1")},
		{"px", "alpha vms", "", "vm-backup", "warning", "schedule", "/nas/esx", "proxy:2", "alpha part 2", guests("alpha-vm2")},
		{"px", "alpha files", "", "restore", "success", "manual", "/nas/dir_a1", "", "pxsecret folder", ""},
		{"b", "bravo files", "", "backup", "success", "schedule", "/nas/dir_b", "", "bravo ok", ""},
		{"b", "bravo files", "", "verify", "failed", "schedule", "/nas/dir_b", "", "bravo test failed", ""},
		{"b", "bravo vms", "", "vm-backup", "success", "schedule", "/nas/esx2", "", "bravo vms", guests("bravo-vm1")},
		// Another customer's data on this customer's agent.
		{"a1", "bravo files", "", "restore", "success", "manual", "/nas/dir_b", "", "bravo restored", ""},
		{"a1", "bravo on alpha", "", "copy", "failed", "schedule", "/off/dir_b", "", "bravo copy failed", guests("bravo-vm1")},
		{"b", "alpha on bravo", "", "copy", "failed", "schedule", "/off/dir_a1", "", "alpha copy failed", guests("alpha-vm1")},
		// Deleted jobs.
		{"a1", "", "alpha old", "backup", "success", "schedule", "/nas/dir_a1", "", "alpha old ok", ""},
		{"a1", "", "alpha imported", "backup", "success", "imported", "/nas/elsewhere", "", "alpha import", ""},
		{"a1", "", "bravo old copy", "copy", "success", "schedule", "/off/dir_b", "", "bravo old copy", guests("bravo-vm9")},
		{"a1", "", "bravo old part", "vm-backup", "success", "schedule", "/nas/esx2", "proxy:1", "bravo old part", guests("bravo-vm9")},
		{"a1", "", "", "restore", "success", "manual", "/nas/dir_b", "", "bravo old restore", ""},
		// The folder must match to the letter: _ is no wildcard.
		{"a1", "", "", "restore", "success", "manual", "/nas/dirXa1", "", "bravo look-alike", ""},
		// The console's own work can name what is on a shared storage.
		{"a1", "", "", "repo-scan", "success", "manual", "", "", "found bravo-1", ""},
	} {
		var job *int64
		if r.job != "" {
			id := x.job[r.job]
			job = &id
		}
		var det *string
		if r.details != "" {
			det = &r.details
		}
		if _, err := x.pool.Exec(x.ctx, `INSERT INTO runs(agent_id, job_id, job_name, kind, status, trigger, repo_url, part, message, details, target_id, queued_at, started_at, finished_at, stats, notified, chat_notified)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10::text::jsonb,$11,$12,$12,$12,'{"bytes":100,"bytes_read":10,"bytes_stored":1}',true,true)`,
			x.agent[r.agent], job, r.name, r.kind, r.status, r.trigger, r.repo, r.part, r.msg, det, tid, x.at); err != nil {
			t.Fatal(err)
		}
	}
	return x
}

func (x *tagLab) tag(t *testing.T, agent string, tags ...string) {
	t.Helper()
	if err := x.store.SetAgentLabels(x.ctx, x.agent[agent], "", tags); err != nil {
		t.Fatal(err)
	}
}

func (x *tagLab) report(t *testing.T, f server.ReportFilter) *server.Report {
	t.Helper()
	p, _ := server.ResolvePeriod("yesterday", "", "", time.Now())
	rep, err := x.store.BuildReport(x.ctx, p, f)
	if err != nil {
		t.Fatal(err)
	}
	return rep
}

// all is everything a report says, in every form it leaves the console.
func all(rep *server.Report) string {
	j, _ := json.Marshal(rep)
	return strings.Join([]string{string(j), rep.ReportTextForTest(), string(rep.CSV()), string(rep.VMCSV()), rep.Scope(), rep.FileName(), rep.PDFFileName()}, "\n")
}

func TestReportByTagKeepsCustomersApart(t *testing.T) {
	x := newTagLab(t)
	a := x.report(t, server.ReportFilter{Tag: "KUNDE A"})
	if s := all(a); strings.Contains(s, "bravo") || strings.Contains(s, "pxsecret") {
		t.Errorf("the report of Kunde A names others:\n%s", s)
	}
	// files, two, copy, 2 parts, old, imported.
	if a.Backups != 7 || a.Failed != 1 || a.Warning != 1 || a.Restores != 1 || a.Tests != 1 || a.TestsFailed != 0 || len(a.VMs) != 2 ||
		a.BytesStored != 7 || a.BytesRead != 70 || a.MaxDay != 7 || len(a.Problems) != 2 || len(a.Runs) != 9 {
		t.Errorf("Kunde A: %d backups, %d failed, %d warnings, %d restores, %d/%d tests, %d VMs, %d stored, %d read, %d a day, %d problems, %d runs", a.Backups, a.Failed, a.Warning,
			a.Restores, a.TestsFailed, a.Tests, len(a.VMs), a.BytesStored, a.BytesRead, a.MaxDay, len(a.Problems), len(a.Runs))
	}
	if a.Tag != "Kunde A" || a.Scope() != "tag Kunde A" || !strings.HasPrefix(a.FileName(), "backupzit-report-Kunde-A-") {
		t.Errorf("names: %q %q %q", a.Tag, a.Scope(), a.FileName())
	}
	b := x.report(t, server.ReportFilter{Tag: "Kunde B"})
	if s := all(b); strings.Contains(s, "alpha") || strings.Contains(s, "pxsecret") {
		t.Errorf("the report of Kunde B names others:\n%s", s)
	}
	if b.Backups != 2 || b.Failed != 0 || b.Tests != 1 || b.TestsFailed != 1 || b.Restores != 1 || len(b.VMs) != 1 {
		t.Errorf("Kunde B: %d backups, %d failed, %d/%d tests, %d restores, %d VMs", b.Backups, b.Failed, b.TestsFailed, b.Tests, b.Restores, len(b.VMs))
	}
	if n := x.report(t, server.ReportFilter{}); n.Backups <= a.Backups+b.Backups || n.Scope() != "all agents" {
		t.Errorf("without a tag: %d backups, %q", n.Backups, n.Scope())
	}
}

func TestReportTagCombinations(t *testing.T) {
	x := newTagLab(t)
	ag, jb := x.agent, x.job
	for _, c := range []struct {
		name    string
		f       server.ReportFilter
		backups int
		scope   string
		outside bool
	}{
		{"agent of the tag", server.ReportFilter{Tag: "Kunde A", AgentID: ag["a2"]}, 2, "tag Kunde A, agent alpha-2", false},
		{"job of the tag", server.ReportFilter{Tag: "Kunde A", JobID: jb["alpha vms"]}, 2, "tag Kunde A, job alpha vms", false},
		{"agent and its job", server.ReportFilter{Tag: "Kunde A", AgentID: ag["a1"], JobID: jb["alpha files"]}, 1, "tag Kunde A, job alpha files", false},
		{"agent and another agent's job", server.ReportFilter{Tag: "Kunde A", AgentID: ag["a2"], JobID: jb["alpha files"]}, 0, "tag Kunde A, job alpha files", false},
		{"agent of another tag", server.ReportFilter{Tag: "Kunde A", AgentID: ag["b"]}, 0, "tag Kunde A", true},
		{"proxy without the tag", server.ReportFilter{Tag: "Kunde A", AgentID: ag["px"]}, 0, "tag Kunde A", true},
		{"job of another tag", server.ReportFilter{Tag: "Kunde A", JobID: jb["bravo files"]}, 0, "tag Kunde A", true},
		{"copy of another tag's backups", server.ReportFilter{Tag: "Kunde A", JobID: jb["bravo on alpha"]}, 0, "tag Kunde A", true},
		{"job that is gone", server.ReportFilter{Tag: "Kunde A", JobID: 999999}, 0, "tag Kunde A", true},
	} {
		rep := x.report(t, c.f)
		if rep.Backups != c.backups || rep.Scope() != c.scope || rep.TagOutside != c.outside || rep.TagUnused {
			t.Errorf("%s: %d backups, scope %q, outside %v", c.name, rep.Backups, rep.Scope(), rep.TagOutside)
		}
		if strings.Contains(all(rep), "bravo") {
			t.Errorf("%s: names the other customer", c.name)
		}
	}
}

func TestReportTagWithoutAgents(t *testing.T) {
	x := newTagLab(t)
	x.tag(t, "a1", "Renamed")
	x.tag(t, "a2")
	for _, f := range []server.ReportFilter{{Tag: "Kunde A"}, {Tag: "Kunde A", AgentID: x.agent["a1"]}, {Tag: "Kunde A", JobID: x.job["alpha files"]}} {
		rep := x.report(t, f)
		if !rep.TagUnused || len(rep.Runs) != 0 || rep.Backups != 0 || len(rep.Jobs) != 0 {
			t.Errorf("%+v: a tag nobody has: %+v", f, rep)
		}
		if s := rep.ReportTextForTest(); !strings.Contains(s, "No computer has the tag Kunde A, so this report is empty.") || strings.Contains(s, "alpha") {
			t.Errorf("text:\n%s", s)
		}
		if b, err := rep.ReportPDFForTest(); err != nil || len(b) < 1000 {
			t.Errorf("PDF: %d bytes, %v", len(b), err)
		}
	}
	// A removed agent no longer counts.
	if _, err := x.pool.Exec(x.ctx, `UPDATE agents SET removed_at=now() WHERE id=$1`, x.agent["b"]); err != nil {
		t.Fatal(err)
	}
	if rep := x.report(t, server.ReportFilter{Tag: "Kunde B"}); !rep.TagUnused || len(rep.Runs) != 0 {
		t.Errorf("tag of a removed agent: %d runs", len(rep.Runs))
	}
}

func TestReportTagPagesAndAPI(t *testing.T) {
	x := newTagLab(t)
	x.tag(t, "a2", "kunde a", "Müller/日本 \"x\"")
	admin := newClient(t, x.env)
	admin.login("admin", "admin-pass-123")
	chosen := func(page, tag string) bool { return strings.Contains(page, `<option value="`+tag+`" selected>`) }
	code, _, page := admin.do("GET", "/reports?period=yesterday&tag=kunde+a", nil)
	if code != 200 || !chosen(page, "Kunde A") || !strings.Contains(page, "tag Kunde A") || strings.Contains(page, "bravo ok") || strings.Contains(page, "bravo test failed") {
		t.Errorf("reports page by tag: %d", code)
	}
	if !strings.Contains(page, `name="tag" value="kunde a"`) {
		t.Error("the form to email the report loses the tag")
	}
	// Without a period the page shows 7 days, still by tag.
	if _, _, page := admin.do("GET", "/reports?tag=Kunde+B", nil); !strings.Contains(page, "tag Kunde B") || strings.Contains(page, "alpha disk full") {
		t.Error("the default period loses the tag")
	}
	// An error keeps the choice; so does a tag nobody has any more.
	if _, _, page := admin.do("GET", "/reports?period=custom&tag=Kunde+A", nil); !strings.Contains(page, "flash err") || !chosen(page, "Kunde A") {
		t.Error("an error loses the tag")
	}
	if _, _, page := admin.do("GET", "/reports?period=last7&tag=Gone", nil); !chosen(page, "Gone") || !strings.Contains(page, "No computer has the tag Gone") || strings.Contains(page, "alpha disk full") {
		t.Error("a tag nobody has")
	}
	if code, _, _ := admin.do("GET", "/reports/csv?period=last7&tag="+url.QueryEscape("a\nb"), nil); code != 400 {
		t.Errorf("line break in a tag: %d", code)
	}
	// Downloads: only the tag's data, and a clean header.
	for _, p := range []string{"csv", "pdf", "csv?vms=1"} {
		sep := "?"
		if strings.Contains(p, "?") {
			sep = "&"
		}
		resp, err := admin.c.Get(admin.url + "/reports/" + p + sep + "period=yesterday&tag=" + url.QueryEscape("müller/日本 \"X\""))
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		_, par, err := mime.ParseMediaType(resp.Header.Get("Content-Disposition"))
		if resp.StatusCode != 200 || err != nil || !strings.HasPrefix(par["filename"], "backupzit-report-Müller-日本-x-20") {
			t.Errorf("%s: %d, %q, %v", p, resp.StatusCode, resp.Header.Get("Content-Disposition"), err)
		}
		if p != "pdf" && (strings.Contains(string(b), "bravo") || strings.Contains(string(b), "alpha-1")) {
			t.Errorf("%s holds other agents:\n%s", p, b)
		}
	}

	// REST API, as a viewer.
	uid, err := x.store.CreateUser(x.ctx, server.User{Username: "v1", DisplayName: "V", Role: "viewer"}, "viewer-pass-123")
	if err != nil {
		t.Fatal(err)
	}
	tok, err := x.store.CreateAPIToken(x.ctx, server.User{ID: uid, Username: "v1", Role: "viewer", Source: "local"}, "t", "viewer", 30)
	if err != nil {
		t.Fatal(err)
	}
	get := func(q string) (int, string, map[string]any) {
		req, _ := http.NewRequest("GET", x.ts.URL+"/api/v1/report?period=yesterday"+q, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := x.ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		m := map[string]any{}
		_ = json.Unmarshal(b, &m)
		return resp.StatusCode, string(b), m
	}
	if code, body, m := get("&tag=kunde%20a"); code != 200 || m["backups"] != float64(7) || m["tag"] != "Kunde A" || m["note"] != "" || strings.Contains(body, "bravo") || strings.Contains(body, "pxsecret") {
		t.Errorf("API by tag: %d %s", code, body)
	}
	if code, body, m := get("&tag=Gone"); code != 200 || m["backups"] != float64(0) || !strings.Contains(fmt.Sprint(m["note"]), "No computer has the tag Gone") {
		t.Errorf("API, tag nobody has: %d %s", code, body)
	}
	if code, body, m := get("&tag=Kunde%20A&agent=" + fmt.Sprint(x.agent["b"])); code != 200 || m["backups"] != float64(0) || strings.Contains(body, "bravo") {
		t.Errorf("API, agent of another tag: %d %s", code, body)
	}
	if code, _, _ := get("&tag=" + strings.Repeat("x", 33)); code != 400 {
		t.Errorf("API, tag too long: %d", code)
	}

	// A viewer reads reports by tag but neither mails nor schedules them.
	v := newClient(t, x.env)
	v.login("v1", "viewer-pass-123")
	if code, _, page := v.do("GET", "/reports?period=yesterday&tag=Kunde+A", nil); code != 200 || strings.Contains(page, `action="/reports/schedules"`) {
		t.Errorf("viewer: %d", code)
	}
	form := url.Values{"name": {"x"}, "frequency": {"daily"}, "hour": {"0"}, "tag": {"Kunde A"}, "period": {"yesterday"}}
	for _, p := range []string{"/reports/schedules", "/reports/email"} {
		if code, loc, _ := v.do("POST", p, form); code != 403 {
			t.Errorf("viewer POST %s: %d %s", p, code, loc)
		}
	}
	// A refused schedule: nothing stored, and the form is one that is kept.
	if _, loc, _ := admin.do("POST", "/reports/schedules", url.Values{"name": {"x"}, "frequency": {"daily"}, "tag": {strings.Repeat("x", 33)}}); !strings.Contains(loc, "err=") {
		t.Errorf("a tag too long for a schedule: %s", loc)
	}
	if list, _ := x.store.ListReportSchedules(x.ctx); len(list) != 0 {
		t.Errorf("%d schedules stored", len(list))
	}
	if !strings.Contains(page, `data-keep-form="report-schedule"`) {
		t.Error("the schedule form is not kept after an error")
	}
}

// A scheduled report looks its tag up when it is made.
func TestScheduledReportByTag(t *testing.T) {
	x := newTagLab(t)
	smtpSrv, err := testutil.StartSMTPServer()
	if err != nil {
		t.Fatal(err)
	}
	defer smtpSrv.Close()
	host, port, _ := net.SplitHostPort(smtpSrv.Addr)
	p, _ := strconv.Atoi(port)
	if err := x.store.SetSetting(x.ctx, "email", server.EmailSettings{Enabled: true, Host: host, Port: p, Security: "none",
		From: "backup@example.com", To: []string{"it@example.com"}}); err != nil {
		t.Fatal(err)
	}
	const tag = "Kunde Ö"
	x.tag(t, "a1", tag)
	x.tag(t, "a2")
	admin := newClient(t, x.env)
	admin.login("admin", "admin-pass-123")
	if _, loc, _ := admin.do("POST", "/reports/schedules", url.Values{"name": {"Customer"}, "frequency": {"daily"}, "hour": {"0"}, "tag": {tag},
		"recipients": {"customer@example.com"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("create: %s", loc)
	}
	if list, _ := x.store.ListReportSchedules(x.ctx); len(list) != 1 || list[0].Tag != tag {
		t.Fatalf("schedules: %+v", list)
	}
	if _, _, page := admin.do("GET", "/reports", nil); !strings.Contains(page, "<td>tag Kunde Ö</td>") {
		t.Error("the list does not show the schedule's tag")
	}
	n := server.NewNotifier(x.store, slog.New(slog.NewTextHandler(io.Discard, nil)), func() string { return "https://backup.example" })
	b64 := regexp.MustCompile(`(?m)^[A-Za-z0-9+/=\r\n]{60,}$`)
	send := func() (subject, all string) {
		t.Helper()
		if _, err := x.pool.Exec(x.ctx, `UPDATE report_schedules SET last_period=''`); err != nil {
			t.Fatal(err)
		}
		before := len(smtpSrv.Messages())
		n.Pass(x.ctx, time.Now())
		msgs := smtpSrv.Messages()
		if len(msgs) != before+1 {
			t.Fatalf("%d new emails", len(msgs)-before)
		}
		data := msgs[len(msgs)-1].Data
		head, _, _ := strings.Cut(strings.ReplaceAll(data, "\r\n", "\n"), "\n\n")
		head = strings.ReplaceAll(head, "\n ", " ")
		for _, h := range strings.Split(head, "\n") {
			if v, ok := strings.CutPrefix(h, "Subject: "); ok {
				subject, _ = new(mime.WordDecoder).DecodeHeader(v)
			}
		}
		for _, l := range strings.Split(data, "\n") {
			if strings.HasPrefix(l, "Content-Disposition:") {
				for _, r := range l {
					if r > 126 {
						t.Errorf("header not ASCII: %q", l)
						break
					}
				}
			}
		}
		all = data
		for _, m := range b64.FindAllString(data, -1) {
			if b, err := base64.StdEncoding.DecodeString(strings.NewReplacer("\r", "", "\n", "").Replace(m)); err == nil {
				all += string(b)
			}
		}
		return subject, all
	}
	sub, body := send()
	if !strings.Contains(sub, "tag Kunde Ö") || !strings.Contains(body, "alpha files") || strings.Contains(body, "alpha two") || strings.Contains(body, "bravo") {
		t.Errorf("first report: %q\n%s", sub, body[:min(len(body), 3000)])
	}
	if !strings.Contains(body, "filename*=utf-8''backupzit-report-Kunde-%C3%96-") {
		t.Error("the attachments do not name the tag")
	}
	// Tagged after the schedule was made.
	x.tag(t, "a2", strings.ToLower(tag))
	if sub, body = send(); !strings.Contains(body, "alpha two") || strings.Contains(body, "bravo") {
		t.Errorf("a computer tagged later is missing: %q", sub)
	}
	// Renamed: empty, never everything.
	x.tag(t, "a1", "Other")
	x.tag(t, "a2", "Other")
	sub, body = send()
	if !strings.Contains(sub, "ATTENTION") || !strings.Contains(body, "No computer has the tag Kunde Ö") || strings.Contains(body, "alpha") || strings.Contains(body, "bravo") || strings.Contains(body, "pxsecret") {
		t.Errorf("report of a renamed tag: %q\n%s", sub, body[:min(len(body), 3000)])
	}
	// A schedule without a tag still covers everything.
	if _, err := x.pool.Exec(x.ctx, `DELETE FROM report_schedules`); err != nil {
		t.Fatal(err)
	}
	if _, err := x.pool.Exec(x.ctx, `INSERT INTO report_schedules(name, frequency, hour) VALUES('old','daily',0)`); err != nil {
		t.Fatal(err)
	}
	if sub, body = send(); !strings.Contains(sub, "all agents") || !strings.Contains(body, "alpha two") || !strings.Contains(body, "bravo files") {
		t.Errorf("schedule without a tag: %q", sub)
	}
}
