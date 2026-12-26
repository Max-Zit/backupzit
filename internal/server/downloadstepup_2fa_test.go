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

// 0.73 second review R73-6: turning the two-factor sign-in on or off ends
// the download confirmations the user's sessions hold; the next download of
// a system backup asks again.
func TestDownloadConfirmationEndsWith2FAChange(t *testing.T) {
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
	var sysRun int64
	if err := e.pool.QueryRow(ctx, `INSERT INTO runs(agent_id, kind, trigger, status, repo_url, target_id, snapshot_id, started_at, finished_at)
		VALUES ($1, 'system-backup', 'manual', 'success', $2, $3, 'abcd', now(), now()) RETURNING id`, agents[0].ID, filepath.Join(t.TempDir(), "srv1"), tid).Scan(&sysRun); err != nil {
		t.Fatal(err)
	}
	sysDL := fmt.Sprintf("/runs/%d/files-download", sysRun)
	form := func(extra ...string) url.Values {
		v := url.Values{"path": {"etc"}, "sel": {"etc/shadow"}}
		for i := 0; i+1 < len(extra); i += 2 {
			v.Set(extra[i], extra[i+1])
		}
		return v
	}
	asks := func(loc string) bool { return strings.Contains(unflash(loc), "to confirm") }

	now := time.Unix(1_800_000_000, 0)
	server.SetClock(e.srv, func() time.Time { return now })
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	other := newClient(t, e) // a second session of the same user
	other.login("admin", "admin-pass-123")
	for _, c := range []*client{admin, other} {
		if _, loc, _ := c.do("POST", sysDL, form("reauth_password", "admin-pass-123")); asks(loc) {
			t.Fatalf("download with the password still asks: %s", unflash(loc))
		}
	}

	// Two-factor sign-in turned on in one session: both ask again.
	_, _, page := admin.do("GET", "/account/2fa", nil)
	m := regexp.MustCompile(`<code class="secret">([A-Z2-7 ]+)</code>`).FindStringSubmatch(page)
	if m == nil {
		t.Fatal("no two-factor secret")
	}
	secret := strings.ReplaceAll(m[1], " ", "")
	if code, _, _ := admin.do("POST", "/account/2fa/enable", url.Values{"setup": {setupOf(page)}, "code": {server.TOTPCodeForTest(secret, now)}, "password": {"admin-pass-123"}}); code != 200 {
		t.Fatalf("enable 2FA: %d", code)
	}
	for name, c := range map[string]*client{"this session": admin, "the other session": other} {
		if _, loc, _ := c.do("POST", sysDL, form()); !asks(loc) {
			t.Errorf("%s: download without confirmation after 2FA was turned on: %s", name, unflash(loc))
		}
	}

	// Confirmed with a code, then the two-factor sign-in turned off (this
	// session stays signed in): it asks again.
	now = now.Add(time.Minute)
	if _, loc, _ := admin.do("POST", sysDL, form("reauth_code", server.TOTPCodeForTest(secret, now))); asks(loc) {
		t.Fatalf("download with the code: %s", unflash(loc))
	}
	now = now.Add(time.Minute)
	if _, loc, _ := admin.do("POST", "/account/2fa/disable", url.Values{"password": {"admin-pass-123"}, "code": {server.TOTPCodeForTest(secret, now)}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("disable 2FA: %s", unflash(loc))
	}
	if _, loc, _ := admin.do("POST", sysDL, form()); !asks(loc) {
		t.Errorf("download without confirmation after 2FA was turned off: %s", unflash(loc))
	}
}
