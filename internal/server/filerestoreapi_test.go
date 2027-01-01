package server_test

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/archiver"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/server"
	"github.com/max-zit/backupzit/internal/testutil"
)

// Single files over the API (filerestoreapi.go): only with the right of the
// connection, only backups of files, only into a new folder, and to another
// computer only once an administrator approved the two.
func TestFileRestoreAPI(t *testing.T) {
	// The agents run on this computer, which is not the console here.
	defer server.UseConsoleHost("console", "192.0.2.1")()
	e := setup(t)
	ctx := e.ctx
	s3, err := testutil.StartS3Server("backups")
	if err != nil {
		t.Fatal(err)
	}
	defer s3.Close()
	target, err := e.store.CreateTarget(ctx, server.Target{Name: "s3", Kind: "s3", URL: "s3://" + s3.Host + "/backups/files?tls=false", S3AccessKey: "AK", S3SecretKey: "SK"})
	if err != nil {
		t.Fatal(err)
	}
	a, b, other := enrollAs(t, e, "old-pc", "Debian GNU/Linux 12"), enrollAs(t, e, "new-pc", "Debian GNU/Linux 12"), enrollAs(t, e, "win", "Windows 11")
	version := func(v string) {
		t.Helper()
		if _, err := e.pool.Exec(ctx, `UPDATE agents SET version=$1`, v); err != nil {
			t.Fatal(err)
		}
	}
	version("0.84.0")
	src := t.TempDir()
	put := func(p, s string) string {
		t.Helper()
		p = filepath.Join(src, p)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	prices := unixPath(put("Sales/Prices.xlsx", "good"))
	old := unixPath(put("Sales/Old/prices-2025.xlsx", "older"))
	put("Sales/other.txt", "x")
	backup := func(kind string) int64 {
		t.Helper()
		jobID, err := e.store.CreateJob(ctx, server.Job{AgentID: a.ID, TargetID: target, Name: "Docs " + kind, Paths: []string{src}, Enabled: true})
		if err != nil {
			t.Fatal(err)
		}
		runID, err := e.store.QueueBackup(ctx, jobID, "manual")
		if err != nil {
			t.Fatal(err)
		}
		run, err := e.store.ClaimRun(ctx, a.ID)
		if err != nil || run == nil || run.ID != runID {
			t.Fatalf("claim: %+v %v", run, err)
		}
		be, err := backend.Open(ctx, run.RepoURL, backend.Options{S3AccessKey: "AK", S3SecretKey: "SK"})
		if err != nil {
			t.Fatal(err)
		}
		r, err := repo.Init(ctx, be, repo.Password(""))
		if err != nil {
			r, err = repo.Open(ctx, be, repo.Password(""))
		}
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		sn, err := archiver.Run(ctx, r, archiver.Options{Paths: []string{src}})
		if err != nil {
			t.Fatal(err)
		}
		if err := e.store.FinishRun(ctx, a.ID, runID, api.RunResult{Status: api.StatusSuccess, SnapshotID: sn.ID.String()}); err != nil {
			t.Fatal(err)
		}
		return runID
	}
	run := backup("one")
	base := "/api/v1/runs/" + itoa(run) + "/files"

	addUser(t, e, "boss", "admin")
	admin, boss := newClient(t, e), newClient(t, e)
	admin.login("admin", "admin-pass-123")
	boss.login("boss", "correct-horse-9")
	features := func(tok string) []string {
		_, body := apiCall(t, e, tok, "GET", "/api/v1/zit/info")
		var x struct {
			Features []string `json:"features"`
		}
		_ = json.Unmarshal([]byte(body), &x)
		return x.Features
	}
	type answer struct {
		RunID      int64  `json:"run_id"`
		ApprovalID int64  `json:"approval_id"`
		Error      string `json:"error"`
	}
	restore := func(tok, key string, agent int64, paths ...string) (int, answer) {
		t.Helper()
		paths = slices.Clone(paths)
		for i := range paths { // the computer runs Linux, the tests may run on Windows
			paths[i] = unixPath(paths[i])
		}
		b, _ := json.Marshal(map[string]any{"paths": paths, "agent_id": agent, "reason": "an empty version was saved"})
		code, body := apiPostKey(t, e, tok, base+"/restore", key, string(b))
		var x answer
		_ = json.Unmarshal([]byte(body), &x)
		return code, x
	}
	none := func(what string) {
		t.Helper()
		if n := e.count(t, `SELECT count(*) FROM runs WHERE kind='restore'`); n != 0 {
			t.Fatalf("%s: %d restores queued", what, n)
		}
	}

	// Without the right: neither looking nor restoring, also for a token made by hand.
	g := fzExchange(t, e, fzAllow(t, admin, nil))
	users, err := e.store.ListUsers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	owner := users[slices.IndexFunc(users, func(u server.User) bool { return u.Username == "admin" })]
	hand, err := e.store.CreateAPIToken(ctx, owner, "hand", "admin", 0)
	if err != nil {
		t.Fatal(err)
	}
	for name, tok := range map[string]string{"read": g.ReadToken, "action": *g.ActionToken, "by hand": hand} {
		if code, _ := apiCall(t, e, tok, "GET", base+"?path="); code != 403 {
			t.Errorf("%s token lists files: %d", name, code)
		}
		if code, _ := restore(tok, "", 0, prices); code != 403 {
			t.Errorf("%s token restores: %d", name, code)
		}
		if slices.Contains(features(tok), "files.restore") {
			t.Errorf("%s token has the feature", name)
		}
	}
	none("without the right")
	// The page refuses the right without the one it needs.
	for _, f := range []url.Values{{"actions": nil, "restore_files": {"on"}}, {"restore_other": {"on"}}} {
		if code, loc, _ := admin.do("POST", "/connect", fzForm(t, admin, fzLink(nil), f)); code == 303 && strings.HasPrefix(loc, fzRedirect) {
			t.Errorf("allowed: %v", f)
		}
	}

	g = fzExchange(t, e, fzAllow(t, admin, url.Values{"restore_files": {"on"}, "restore_free": {"on"}}))
	tok := *g.ActionToken
	if f := features(tok); !slices.Contains(f, "files.restore") || slices.Contains(f, "files.restore_other") {
		t.Errorf("features: %v", f)
	}
	if code, _ := apiCall(t, e, g.ReadToken, "GET", base+"?path="); code != 403 {
		t.Errorf("the read token lists files: %d", code)
	}
	code, body := apiCall(t, e, tok, "GET", base+"?path="+url.QueryEscape(unixPath(filepath.Join(src, "Sales"))))
	if code != 200 || !strings.Contains(body, `"Prices.xlsx"`) || !strings.Contains(body, `"folder"`) || strings.Contains(body, "good") {
		t.Errorf("list: %d %s", code, body)
	}
	code, body = apiCall(t, e, tok, "GET", base+"/find?name=PRICES")
	if code != 200 || strings.Count(body, `"path"`) != 2 || !strings.Contains(body, `"complete":true`) {
		t.Errorf("find: %d %s", code, body)
	}
	for _, q := range []string{"?path=/etc/backupzit", "?path=/none", "?path=../x", "?limit=0", "/find?name=a", "/find?name=ab&under=/none"} {
		if code, body := apiCall(t, e, tok, "GET", base+q); code < 400 || code >= 500 {
			t.Errorf("%s: %d %s", q, code, body)
		}
	}

	// What is refused before anything is queued.
	for name, paths := range map[string][]string{"nothing": {}, "two folders": {prices, old}, "missing": {filepath.Join(src, "Sales", "prices.xlsx")},
		"dots": {src + "/Sales/../Sales/x"}, "secret": {"/etc/backupzit/agent.json"}, "root": {"/"}} {
		if code, x := restore(tok, "", 0, paths...); code < 400 || code >= 500 {
			t.Errorf("%s: %d %+v", name, code, x)
		}
	}
	for _, body := range []string{`{"paths":["` + filepath.ToSlash(prices) + `"]}`, `{"paths":["` + filepath.ToSlash(prices) + `"],"reason":"x","target":"/etc"}`, `[]`} {
		if code, _ := apiPostKey(t, e, tok, base+"/restore", "", body); code != 400 {
			t.Errorf("%s: %d", body, code)
		}
	}
	if code, _ := restore(tok, "", b.ID, prices); code != 403 {
		t.Errorf("another computer without the right: %d", code)
	}
	version("0.83.0")
	if code, _ := restore(tok, "", 0, prices); code != 409 {
		t.Errorf("an old agent: %d", code)
	}
	version("0.84.0")
	none("refused requests")

	// Beside the original, without asking.
	code, x := restore(tok, "k1", 0, prices)
	if code != 202 || x.RunID == 0 {
		t.Fatalf("restore: %d %+v", code, x)
	}
	if code, again := restore(tok, "k1", 0, prices); code != 202 || again.RunID != x.RunID {
		t.Errorf("same key: %d %+v", code, again)
	}
	if code, _ := restore(tok, "k1", 0, old); code != 409 {
		t.Errorf("same key, other request: %d", code)
	}
	work := func(agentID int64) *api.Run {
		t.Helper()
		r, err := e.store.ClaimRun(ctx, agentID)
		if err != nil || r == nil {
			t.Fatalf("claim: %+v %v", r, err)
		}
		ar, err := e.srv.APIRun(ctx, r.ID)
		if err != nil {
			t.Fatal(err)
		}
		return ar
	}
	ar := work(a.ID)
	if ar == nil || ar.ID != x.RunID || ar.RestoreNew == nil || ar.RestoreNew.Where != api.RestoreBeside || ar.RestoreTarget != "" ||
		!strings.Contains(ar.RestoreNew.Name, fmt.Sprintf("(run %d)", x.RunID)) || !slices.Equal(ar.Includes, []string{prices}) {
		t.Fatalf("the agent's work: %+v", ar)
	}
	details, _ := json.Marshal(api.RestoreNewDetails{RestoredTo: "/x/Restored"})
	if err := e.store.FinishRun(ctx, a.ID, x.RunID, api.RunResult{Status: api.StatusSuccess, Details: details}); err != nil {
		t.Fatal(err)
	}
	if _, body := apiCall(t, e, g.ReadToken, "GET", "/api/v1/runs/"+itoa(x.RunID)); !strings.Contains(body, `"restored_to":"/x/Restored"`) {
		t.Errorf("no folder in the run: %s", body)
	}

	// Asking is the default; the administrator who connected may decide.
	g = fzExchange(t, e, fzAllow(t, admin, url.Values{"restore_files": {"on"}, "restore_other": {"on"}}))
	tok = *g.ActionToken
	restores := func() int { return e.count(t, `SELECT count(*) FROM runs WHERE kind='restore'`) }
	code, x = restore(tok, "k2", 0, prices)
	if code != 202 || x.ApprovalID == 0 || restores() != 1 {
		t.Fatalf("asking: %d %+v", code, x)
	}
	state := func(id int64) string {
		_, body := apiCall(t, e, g.ReadToken, "GET", "/api/v1/approvals/"+itoa(id))
		return body
	}
	if s := state(x.ApprovalID); !strings.Contains(s, `"pending"`) {
		t.Errorf("state: %s", s)
	}
	if code, _ := apiCall(t, e, hand, "GET", "/api/v1/approvals/"+itoa(x.ApprovalID)); code != 404 {
		t.Errorf("another token sees the request: %d", code)
	}
	if _, _, page := admin.do("GET", "/approvals", nil); !strings.Contains(page, "/approvals/"+itoa(x.ApprovalID)+"/approve") || !strings.Contains(page, "/cancel") {
		t.Error("the page does not let the administrator who connected FullZit approve")
	}
	approve := func(c *client, id int64) string {
		_, loc, _ := c.do("POST", "/approvals/"+itoa(id)+"/approve", url.Values{"reauth_password": {c.pw}})
		return loc
	}
	if loc := approve(admin, x.ApprovalID); !strings.Contains(loc, "msg=") || restores() != 2 {
		t.Errorf("approve: %s", loc)
	}
	if s := state(x.ApprovalID); !strings.Contains(s, `"approved"`) || !strings.Contains(s, `"run_id"`) {
		t.Errorf("state after approval: %s", s)
	}

	// Another computer: asked once for the two, in one direction.
	if code, _ := restore(tok, "", other.ID, prices); code != 409 {
		t.Errorf("Linux files on Windows: %d", code)
	}
	code, x = restore(tok, "", b.ID, prices, old)
	if code != 202 || x.ApprovalID == 0 {
		t.Fatalf("other computer: %d %+v", code, x)
	}
	if loc := approve(boss, x.ApprovalID); !strings.Contains(loc, "msg=") {
		t.Fatalf("approve the two: %s", loc)
	}
	ar = work(b.ID)
	if ar == nil || ar.RestoreNew == nil || ar.RestoreNew.Where != api.RestoreElsewhere || !strings.HasPrefix(ar.RestoreNew.Name, "old-pc ") {
		t.Fatalf("work of the new computer: %+v", ar)
	}
	if code, x := restore(tok, "", b.ID, old); code != 202 || x.RunID == 0 {
		t.Errorf("second restore to the approved computer: %d %+v", code, x)
	}
	_, _, page := admin.do("GET", "/settings/fullzit", nil)
	if !strings.Contains(page, "/pair-end") {
		t.Error("the pair is not listed")
	}
	var conn int64
	if err := e.pool.QueryRow(ctx, `SELECT connection_id FROM restore_pairs`).Scan(&conn); err != nil {
		t.Fatal(err)
	}
	admin.do("POST", "/settings/fullzit/"+itoa(conn)+"/pair-end", url.Values{"from": {itoa(a.ID)}, "to": {itoa(b.ID)}})
	code, x = restore(tok, "", b.ID, prices)
	if code != 202 || x.ApprovalID == 0 {
		t.Errorf("after the pair was ended: %d %+v", code, x)
	}

	// Four eyes: not the administrator who connected.
	if err := e.store.SetSetting(ctx, "four_eyes", true); err != nil {
		t.Fatal(err)
	}
	_, y := restore(tok, "", 0, old)
	if code, _ := restore(tok, "", 0, old); code != 409 {
		t.Errorf("the same request twice: %d", code)
	}
	if loc := approve(admin, y.ApprovalID); y.ApprovalID == 0 || !strings.Contains(loc, "err=") {
		t.Errorf("own request with four eyes: %+v %s", y, loc)
	}

	// A copy whose jobs are gone: the computer that copied is not the owner.
	if _, err := e.pool.Exec(ctx, `UPDATE runs SET kind='copy', job_id=NULL, source_kind='files' WHERE id=$1`, run); err != nil {
		t.Fatal(err)
	}
	if code, x := restore(tok, "", a.ID, prices); code != 409 || !strings.Contains(x.Error, "which computer") {
		t.Errorf("a copy of an unknown computer: %d %+v", code, x)
	}
	if _, err := e.pool.Exec(ctx, `UPDATE runs SET kind='backup', source_kind='' WHERE id=$1`, run); err != nil {
		t.Fatal(err)
	}
	var job int64
	if err := e.pool.QueryRow(ctx, `SELECT min(id) FROM jobs`).Scan(&job); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(ctx, `UPDATE runs SET job_id=$2 WHERE id=$1`, run, job); err != nil {
		t.Fatal(err)
	}

	// Not a backup of files; an expired one; too many.
	n := restores()
	for _, set := range []string{`source_kind='m365'`, `source_kind='vm'`, `source_kind='nas'`, `source_kind='', expired=true`} {
		if _, err := e.pool.Exec(ctx, `UPDATE runs SET `+set+` WHERE id=$1`, run); err != nil {
			t.Fatal(err)
		}
		if code, _ := restore(tok, "", 0, prices); code != 409 {
			t.Errorf("%s: %d", set, code)
		}
	}
	if loc := approve(boss, y.ApprovalID); !strings.Contains(loc, "err=") || restores() != n {
		t.Errorf("approved although the backup expired: %s", loc)
	}
	if _, err := e.pool.Exec(ctx, `UPDATE runs SET expired=false WHERE id=$1`, run); err != nil {
		t.Fatal(err)
	}
	for i := 0; ; i++ {
		if code, _ := restore(tok, "", 0, filepath.Join(src, "Sales", []string{"Old", "other.txt", "Prices.xlsx"}[i%3])); code == 429 {
			break
		}
		if i > 12 {
			t.Fatal("no limit per hour")
		}
		if _, err := e.pool.Exec(ctx, `UPDATE approvals SET status='rejected' WHERE status='pending' AND id<>$1`, x.ApprovalID); err != nil {
			t.Fatal(err)
		}
	}

	// The end of the connection takes what waits with it.
	if code, _ := apiCall(t, e, g.ReadToken, "DELETE", "/api/v1/connect"); code != 200 {
		t.Fatalf("end: %d", code)
	}
	if n := e.count(t, `SELECT count(*) FROM approvals WHERE status='pending'`) + e.count(t, `SELECT count(*) FROM restore_pairs`) + e.count(t, `SELECT count(*) FROM file_restores`); n != 0 {
		t.Errorf("%d rows are left after the end", n)
	}
	if loc := approve(boss, x.ApprovalID); strings.Contains(loc, "msg=") {
		t.Errorf("approved after the end: %s", loc)
	}
}

// unixPath is p as the backup of a Linux computer names it, also when the tests
// run on Windows: C:\a is C/a in a backup.
func unixPath(p string) string {
	if v := filepath.VolumeName(p); v != "" {
		p = "/" + strings.TrimSuffix(v, ":") + p[len(v):]
	}
	return filepath.ToSlash(p)
}
