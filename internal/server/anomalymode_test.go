package server_test

import (
	"fmt"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/server"
)

// stats sets the statistics of a finished backup of job and checks it.
func (x *sourceEnv) checked(t *testing.T, job int64, files, added, changed int) int64 {
	t.Helper()
	id := x.done(t, job)
	x.exec(t, `UPDATE runs SET stats=jsonb_build_object('files',$2::int,'files_new',$3::int,'files_changed',$4::int) WHERE id=$1`, id, files, added, changed)
	if err := x.store.CheckAnomalyForTest(x.ctx, id); err != nil {
		t.Fatal(err)
	}
	return id
}

func (x *sourceEnv) held(job int64) bool {
	j, _ := x.store.GetJob(x.ctx, job)
	return j.RetentionHold
}

// #231: the number of files of a reviewed backup can be accepted as usual.
func TestAcceptFiles(t *testing.T) {
	x := newSourceEnv(t)
	job := x.job(t, server.Job{Kind: server.JobFiles, Name: "docs", Paths: []string{"/srv"}})
	path := fmt.Sprintf("/jobs/%d", job)
	for range 5 {
		x.checked(t, job, 180, 6, 0)
	}
	if x.checked(t, job, 346, 166, 0); !x.held(job) {
		t.Fatal("166 new files are not flagged")
	}
	release := func(c *client, accept string) string {
		_, _, p := x.admin.do("GET", path, nil)
		m := reviewedField.FindStringSubmatch(p)
		if m == nil || !strings.Contains(p, `name="accept_files"`) || strings.Contains(p, `name="accept_volume"`) {
			t.Fatal("the choice for the number of files is missing, or that for the volume is there")
		}
		_, loc, _ := c.do("POST", path+"/release-hold", url.Values{"reviewed": {m[1]}, "accept_files": {accept}, "reauth_password": {"admin-pass-123"}})
		return unflash(loc)
	}
	if loc := release(x.admin, "1"); !strings.Contains(loc, "Retention resumed") || x.held(job) {
		t.Fatal(loc)
	}
	if _, _, p := x.admin.do("GET", path, nil); !strings.Contains(p, "up to 332 new and changed files") {
		t.Error("the page does not say what was accepted")
	}
	if x.checked(t, job, 600, 254, 0); x.held(job) {
		t.Error("flagged although the number was accepted")
	}
	if x.checked(t, job, 600, 0, 250); !x.held(job) {
		t.Error("changed files pass as accepted new ones")
	}
	if loc := release(x.admin, ""); !strings.Contains(loc, "Retention resumed") {
		t.Fatal(loc)
	}
	// Taken back.
	x.admin.do("POST", path+"/files-reset", url.Values{})
	if x.checked(t, job, 850, 300, 0); !x.held(job) {
		t.Error("not flagged after the acceptance was taken back")
	}
	admin, admin2 := fourEyesPair(t, x.env)
	if loc := release(admin, "1"); !strings.Contains(loc, "Waiting for approval") {
		t.Fatal(loc)
	}
	if _, loc, _ := admin2.do("POST", fmt.Sprintf("/approvals/%d/approve", newestPending(t, x.env, "job.release_hold_files")), url.Values{}); x.held(job) {
		t.Fatal(unflash(loc))
	}
}

// #231: a job that only warns or is not checked. It takes a second factor, with
// four-eyes approval a second administrator, and everybody hears of it.
func TestAnomalyMode(t *testing.T) {
	x := newSourceEnv(t)
	mail := x.smtp(t, server.EmailSettings{To: []string{"it@example.com"}})
	x.exec(t, `UPDATE users SET email='boss@example.com' WHERE username='admin'`)
	job := x.job(t, server.Job{Kind: server.JobFiles, Name: "docs", Paths: []string{"/srv"}})
	x.exec(t, `UPDATE jobs SET retention='{"keep_last":3}' WHERE id=$1`, job)
	path := fmt.Sprintf("/jobs/%d/suspicious", job)
	mode := func() string {
		j, _ := x.store.GetJob(x.ctx, job)
		return j.AnomalyMode
	}
	set := func(c *client, v url.Values) string {
		_, loc, _ := c.do("POST", path, v)
		return unflash(loc)
	}
	// A password is not enough.
	if _, _, p := x.admin.do("GET", path, nil); !strings.Contains(p, "needs two-factor sign-in") || strings.Contains(p, "reauth_password") {
		t.Error("the page asks for a password")
	}
	if loc := set(x.admin, url.Values{"before": {""}, "mode": {"off"}, "reauth_password": {"admin-pass-123"}}); !strings.Contains(loc, "needs two-factor") || mode() != "" {
		t.Fatalf("with the password: %s, mode %q", loc, mode())
	}
	at := time.Unix(1_800_000_000, 0)
	server.SetClock(x.srv, func() time.Time { return at })
	secret, _ := t1Enable2FA(t, x.admin, "admin-pass-123", at)
	code := func() string {
		at = at.Add(time.Minute)
		return server.TOTPCodeForTest(secret, at)
	}
	for _, v := range []url.Values{
		{"before": {""}, "mode": {"off"}},
		{"before": {""}, "mode": {"off"}, "reauth_password": {"admin-pass-123"}},
		{"before": {""}, "mode": {"off"}, "reauth_code": {"000000"}},
		{"before": {"warn"}, "mode": {"off"}, "reauth_code": {code()}},
		{"before": {""}, "mode": {"never"}, "reauth_code": {code()}},
	} {
		if loc := set(x.admin, v); mode() != "" || strings.Contains(loc, "Saved") {
			t.Errorf("%v: %s, mode %q", v, loc, mode())
		}
	}
	if loc := set(x.admin, url.Values{"before": {""}, "mode": {"warn"}, "reauth_code": {code()}}); mode() != "warn" {
		t.Fatal(loc)
	}
	ms := mail.Messages()
	if len(ms) != 1 || !slices.Contains(ms[0].To, "it@example.com") || !slices.Contains(ms[0].To, "boss@example.com") {
		t.Errorf("mails: %+v", ms)
	}

	// Warned, retention goes on, nobody has to review it.
	for range 5 {
		x.checked(t, job, 180, 6, 0)
	}
	id := x.checked(t, job, 180, 0, 170)
	r, _ := x.store.GetRun(x.ctx, id)
	if r.Anomaly == "" || !r.AnomalyAck || x.held(job) {
		t.Errorf("only warn: %q, reviewed %v, retention paused %v", r.Anomaly, r.AnomalyAck, x.held(job))
	}
	claim := func() *api.Run {
		t.Helper()
		run, err := x.store.QueueBackup(x.ctx, job, "manual")
		if err != nil {
			t.Fatal(err)
		}
		ar, err := x.srv.ToAPIRunForTest(x.ctx, run)
		if err != nil {
			t.Fatal(err)
		}
		x.exec(t, `DELETE FROM runs WHERE id=$1`, run)
		return ar
	}
	if ar := claim(); ar.Retention == nil || len(ar.RecentStats) != 0 {
		t.Errorf("only warn: the agent gets retention %v and %d backups to compare", ar.Retention, len(ar.RecentStats))
	}
	if _, _, p := x.admin.do("GET", fmt.Sprintf("/jobs/%d", job), nil); !strings.Contains(p, "Suspicious backups of this job only warn") {
		t.Error("the page of the job does not say it")
	}

	// Off: nothing is flagged. Editing the job leaves it.
	if loc := set(x.admin, url.Values{"before": {"warn"}, "mode": {"off"}, "reauth_code": {code()}}); mode() != "off" {
		t.Fatal(loc)
	}
	id = x.checked(t, job, 180, 0, 170)
	if r, _ := x.store.GetRun(x.ctx, id); r.Anomaly != "" || x.held(job) {
		t.Errorf("off: flagged %q", r.Anomaly)
	}
	j, _ := x.store.GetJob(x.ctx, job)
	j.AnomalyMode = ""
	if err := x.store.UpdateJob(x.ctx, j); err != nil || mode() != "off" {
		t.Errorf("edited: %v, mode %q", err, mode())
	}

	// On again: no confirmation, no mail.
	n := len(mail.Messages())
	if loc := set(x.admin, url.Values{"before": {"off"}, "mode": {""}}); mode() != "" || len(mail.Messages()) != n {
		t.Fatalf("on again: %s, mode %q", loc, mode())
	}
	if ar := claim(); len(ar.RecentStats) == 0 {
		t.Error("on again: the agent gets nothing to compare")
	}
	if x.checked(t, job, 180, 0, 170); !x.held(job) {
		t.Error("on again: retention not paused")
	}

	// An operator cannot.
	x.exec(t, `UPDATE users SET role='operator' WHERE username='admin'`)
	if c, _, _ := x.admin.do("POST", path, url.Values{"before": {""}, "mode": {"off"}, "reauth_code": {code()}}); c != 403 || mode() != "" {
		t.Errorf("operator: %d", c)
	}
	x.exec(t, `UPDATE users SET role='admin' WHERE username='admin'`)
}

// With four-eyes approval the one who asks needs the second factor too, and a
// request for a job that was changed meanwhile fails.
func TestAnomalyModeFourEyes(t *testing.T) {
	x := newSourceEnv(t)
	job := x.job(t, server.Job{Kind: server.JobFiles, Name: "docs", Paths: []string{"/srv"}})
	path := fmt.Sprintf("/jobs/%d/suspicious", job)
	admin, admin2 := fourEyesPair(t, x.env)
	mail := x.smtp(t, server.EmailSettings{To: []string{"it@example.com"}})
	at := time.Unix(1_800_000_000, 0)
	server.SetClock(x.srv, func() time.Time { return at })
	ask := func(v url.Values) string {
		v.Set("before", "")
		_, loc, _ := admin.do("POST", path, v)
		return unflash(loc)
	}
	if loc := ask(url.Values{"mode": {"off"}, "reauth_password": {"admin-pass-123"}}); strings.Contains(loc, "Waiting") {
		t.Fatalf("asked with a password: %s", loc)
	}
	secret, _ := t1Enable2FA(t, admin, "admin-pass-123", at)
	mode := func() string {
		j, _ := x.store.GetJob(x.ctx, job)
		return j.AnomalyMode
	}
	approve := func() string {
		_, _, p := admin2.do("GET", "/approvals", nil)
		if !strings.Contains(p, "Off: backups are not checked") {
			t.Error("the approver does not see what is asked for")
		}
		_, loc, _ := admin2.do("POST", fmt.Sprintf("/approvals/%d/approve", newestPending(t, x.env, "job.anomaly_mode")), url.Values{})
		return unflash(loc)
	}
	for _, meanwhile := range []string{"warn", ""} {
		at = at.Add(time.Minute)
		if loc := ask(url.Values{"mode": {"off"}, "reauth_code": {server.TOTPCodeForTest(secret, at)}}); !strings.Contains(loc, "Waiting for approval") || mode() != "" {
			t.Fatal(loc)
		}
		x.exec(t, `UPDATE jobs SET anomaly_mode=$2 WHERE id=$1`, job, meanwhile)
		loc := approve()
		if meanwhile != "" {
			if mode() != meanwhile || !strings.Contains(loc, "changed meanwhile") {
				t.Errorf("changed meanwhile: %s, mode %q", loc, mode())
			}
			x.exec(t, `UPDATE jobs SET anomaly_mode='' WHERE id=$1`, job)
			continue
		}
		if mode() != "off" {
			t.Fatal(loc)
		}
	}
	ms := mail.Messages()
	if last := ms[len(ms)-1].Data; !strings.Contains(last, "Approved by admin2") || !strings.Contains(last, "admin changed the check") {
		t.Errorf("mail: %s", last)
	}
}
