package server_test

import (
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/server"
)

// 0.72 review (step-up asymmetry): downloading files of a disk image or a
// VM disk asks for the password or the two-factor code, like showing a
// recovery key, so a stolen session alone cannot carry decrypted system
// files out of the backups. Downloads from file backups do not ask (they
// are covered by the file browser tests).
func TestImageAndVMDownloadNeedConfirmation(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	tid, err := e.store.CreateTarget(ctx, server.Target{Name: "nas", Kind: "local", URL: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	if _, err := e.store.EnrollAgent(ctx, api.EnrollRequest{Token: token, Hostname: "pc1", OS: "windows", Arch: "amd64", Version: "test"}); err != nil {
		t.Fatal(err)
	}
	agents, _ := e.store.ListAgents(ctx)
	repoURL := filepath.Join(t.TempDir(), "pc1")
	var imgRun, vmRun int64
	if err := e.pool.QueryRow(ctx, `INSERT INTO runs(agent_id, kind, trigger, status, repo_url, target_id, snapshot_id, started_at, finished_at)
		VALUES ($1, 'image-backup', 'manual', 'success', $2, $3, 'abcd', now(), now()) RETURNING id`, agents[0].ID, repoURL, tid).Scan(&imgRun); err != nil {
		t.Fatal(err)
	}
	if err := e.pool.QueryRow(ctx, `INSERT INTO runs(agent_id, kind, trigger, status, repo_url, target_id, snapshot_id, details, started_at, finished_at)
		VALUES ($1, 'vm-backup', 'manual', 'success', $2, $3, 'abcd', '{"guests":[{"vmid":100,"type":"qemu","name":"web"}]}', now(), now()) RETURNING id`, agents[0].ID, repoURL, tid).Scan(&vmRun); err != nil {
		t.Fatal(err)
	}
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	for _, c := range []struct {
		name, path string
		form       url.Values
	}{
		{"image", fmt.Sprintf("/runs/%d/image-download", imgRun), url.Values{"part": {"1"}, "path": {`\`}, "sel": {`\Windows\System32\config\SAM`}}},
		{"VM", fmt.Sprintf("/runs/%d/vmdownload", vmRun), url.Values{"vmid": {"100"}, "path": {"/"}, "sel": {"/etc/shadow"}}},
	} {
		_, loc, _ := admin.do("POST", c.path, c.form)
		if m := unflash(loc); !strings.Contains(m, "Enter your password to confirm") || strings.Contains(m, "wrong") {
			t.Errorf("%s download without confirmation: %s", c.name, unflash(loc))
		}
		c.form.Set("reauth_password", "wrong-password-1")
		if _, loc, _ = admin.do("POST", c.path, c.form); !strings.Contains(unflash(loc), "The password is wrong. Enter your password to confirm") {
			t.Errorf("%s download with a wrong password: %s", c.name, unflash(loc))
		}
		// With the password it goes on (and fails later: there is no
		// repository behind this test run).
		c.form.Set("reauth_password", "admin-pass-123")
		if _, loc, _ = admin.do("POST", c.path, c.form); strings.Contains(unflash(loc), "password") {
			t.Errorf("%s download with the password still asks for it: %s", c.name, unflash(loc))
		}
		// The next test case must ask again (0.73 review L1 window).
		if _, err := e.pool.Exec(ctx, `UPDATE sessions SET download_ok_until=NULL`); err != nil {
			t.Fatal(err)
		}
	}
}

// 0.73 review M1 and L1: files of a system backup (a whole machine) and
// of the containers in a VM backup ask for the confirmation too; files of
// an ordinary file backup do not. One confirmation lets further downloads
// of the same session go without a code for a few minutes (also a two-
// factor code already used in this 30-second step), but no other
// confirmation and no other session.
func TestFileDownloadConfirmationAndGrace(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	tid, err := e.store.CreateTarget(ctx, server.Target{Name: "nas", Kind: "local", URL: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	if _, err := e.store.EnrollAgent(ctx, api.EnrollRequest{Token: token, Hostname: "srv1", OS: "linux", Arch: "amd64", Version: "test"}); err != nil {
		t.Fatal(err)
	}
	agents, _ := e.store.ListAgents(ctx)
	repoURL := filepath.Join(t.TempDir(), "srv1")
	run := func(kind string) int64 {
		var id int64
		if err := e.pool.QueryRow(ctx, `INSERT INTO runs(agent_id, kind, trigger, status, repo_url, target_id, snapshot_id, started_at, finished_at)
			VALUES ($1, $2, 'manual', 'success', $3, $4, 'abcd', now(), now()) RETURNING id`, agents[0].ID, kind, repoURL, tid).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	sysRun, fileRun, imgRun := run("system-backup"), run("backup"), run("image-backup")
	sysDL := fmt.Sprintf("/runs/%d/files-download", sysRun)
	form := func(extra ...string) url.Values {
		v := url.Values{"path": {"etc"}, "sel": {"etc/shadow"}}
		for i := 0; i+1 < len(extra); i += 2 {
			v.Set(extra[i], extra[i+1])
		}
		return v
	}
	asks := func(loc string) bool { return strings.Contains(unflash(loc), "to confirm") }

	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	if _, loc, _ := admin.do("POST", fmt.Sprintf("/runs/%d/files-download", fileRun), form()); asks(loc) {
		t.Errorf("a file backup download asks for confirmation: %s", unflash(loc))
	}
	if _, loc, _ := admin.do("POST", sysDL, form()); !asks(loc) {
		t.Errorf("system backup download without confirmation: %s", unflash(loc))
	}
	if _, loc, _ := admin.do("POST", sysDL, form("reauth_password", "wrong-password-1")); !asks(loc) {
		t.Errorf("system backup download with a wrong password: %s", unflash(loc))
	}
	// With the password it goes on (and fails later: no repository).
	if _, loc, _ := admin.do("POST", sysDL, form("reauth_password", "admin-pass-123")); asks(loc) {
		t.Errorf("system backup download with the password still asks: %s", unflash(loc))
	}
	// Within the window: no code for any download kind.
	if _, loc, _ := admin.do("POST", sysDL, form()); asks(loc) {
		t.Errorf("second download within the window asks again: %s", unflash(loc))
	}
	if _, loc, _ := admin.do("POST", fmt.Sprintf("/runs/%d/image-download", imgRun), url.Values{"part": {"1"}, "path": {`\`}, "sel": {`\Windows\System32\config\SAM`}}); asks(loc) {
		t.Errorf("image download within the window asks again: %s", unflash(loc))
	}
	// The window is for downloads only: creating a user still asks.
	if _, loc, _ := admin.do("POST", "/users", url.Values{"username": {"eve"}, "role": {"admin"}, "password": {"correct-horse-9"}, "password2": {"correct-horse-9"}}); !strings.Contains(loc, "err=") {
		t.Errorf("a download confirmation let a user be created without one: %s", loc)
	}
	// Another session of the same user is not confirmed.
	other := newClient(t, e)
	other.login("admin", "admin-pass-123")
	if _, loc, _ := other.do("POST", sysDL, form()); !asks(loc) {
		t.Errorf("the window of one session covers another: %s", unflash(loc))
	}
	// After the window it asks again.
	if _, err := e.pool.Exec(ctx, `UPDATE sessions SET download_ok_until=now() - interval '1 second'`); err != nil {
		t.Fatal(err)
	}
	if _, loc, _ := admin.do("POST", sysDL, form()); !asks(loc) {
		t.Errorf("download after the window without confirmation: %s", unflash(loc))
	}

	// Two-factor sign-in: the same code again within one step, inside the
	// window, is no failed sign-in and no refusal.
	now := time.Unix(1_800_000_000, 0)
	server.SetClock(e.srv, func() time.Time { return now })
	admin.do("POST", "/users", url.Values{"reauth_password": {"admin-pass-123"}, "username": {"ana"}, "role": {"restore"}, "password": {"correct-horse-9"}, "password2": {"correct-horse-9"}})
	ana := newClient(t, e)
	ana.login("ana", "correct-horse-9")
	_, _, page := ana.do("GET", "/account/2fa", nil)
	m := regexp.MustCompile(`<code class="secret">([A-Z2-7 ]+)</code>`).FindStringSubmatch(page)
	if m == nil {
		t.Fatal("no two-factor secret")
	}
	secret := strings.ReplaceAll(m[1], " ", "")
	if code, _, _ := ana.do("POST", "/account/2fa/enable", url.Values{"setup": {setupOf(page)}, "code": {server.TOTPCodeForTest(secret, now)}, "password": {"correct-horse-9"}}); code != 200 {
		t.Fatalf("enable 2FA: %d", code)
	}
	now = now.Add(time.Minute)
	code := server.TOTPCodeForTest(secret, now)
	if _, loc, _ := ana.do("POST", sysDL, form("reauth_code", code)); asks(loc) {
		t.Fatalf("download with the code: %s", unflash(loc))
	}
	for i := 0; i < 8; i++ {
		if _, loc, _ := ana.do("POST", sysDL, form("reauth_code", code)); asks(loc) || strings.Contains(loc, "Too%20many") || strings.Contains(unflash(loc), "Too many") {
			t.Fatalf("download %d with the same code within the window: %s", i+2, unflash(loc))
		}
	}
}
