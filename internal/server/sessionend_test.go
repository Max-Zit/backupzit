package server_test

import (
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/server"
)

var sessionLeftRe = regexp.MustCompile(`data-session-left="(\d+)" data-session-next="([^"]*)"`)

// sessionLeft reads the session end a signed-in page carries (#153).
func sessionLeft(t *testing.T, c *client, p string) (time.Duration, string) {
	t.Helper()
	code, _, page := c.do("GET", p, nil)
	m := sessionLeftRe.FindStringSubmatch(page)
	if code != http.StatusOK || m == nil {
		t.Fatalf("GET %s: %d, no session end on the page", p, code)
	}
	ms, _ := strconv.ParseInt(m[1], 10, 64)
	return time.Duration(ms) * time.Millisecond, m[2]
}

var leftRe = regexp.MustCompile(`^\{"left":(\d+)\}$`)

func askLeft(t *testing.T, c *client) time.Duration {
	t.Helper()
	code, _, body := c.do("GET", "/session/left", nil)
	m := leftRe.FindStringSubmatch(body)
	if code != http.StatusOK || m == nil {
		t.Fatalf("/session/left: %d %q", code, body)
	}
	ms, _ := strconv.ParseInt(m[1], 10, 64)
	return time.Duration(ms) * time.Millisecond
}

// #153: every signed-in page knows when its session ends (idle timeout or
// absolute end, whichever is first); /session/left answers the same
// without extending the session and without counting as a failed sign-in.
func TestSessionEndOnPage(t *testing.T) {
	e := setup(t)
	admin := newClient(t, e)
	if !admin.login("admin", "admin-pass-123") {
		t.Fatal("login")
	}
	// Default: 60 minutes idle, 12 hours at most.
	left, next := sessionLeft(t, admin, "/runs?status=failed")
	if left < 59*time.Minute || left > 60*time.Minute {
		t.Errorf("idle end on the page: %v", left)
	}
	if next != "/runs?status=failed" {
		t.Errorf("return path on the page: %q", next)
	}
	if l := askLeft(t, admin); l < 59*time.Minute || l > 60*time.Minute {
		t.Errorf("/session/left: %v", l)
	}
	// Idle 30 minutes ago: asking says 30 minutes and is not activity.
	if _, err := e.pool.Exec(e.ctx, `UPDATE sessions SET last_seen_at = now() - interval '30 minutes'`); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if l := askLeft(t, admin); l < 29*time.Minute || l > 30*time.Minute {
			t.Errorf("/session/left after 30 idle minutes: %v", l)
		}
	}
	var idle float64
	if err := e.pool.QueryRow(e.ctx, `SELECT EXTRACT(EPOCH FROM now()-last_seen_at)::float8 FROM sessions`).Scan(&idle); err != nil || idle < 29*60 {
		t.Errorf("asking extended the session: idle %vs, %v", idle, err)
	}
	// The absolute end comes first: 10 minutes left of the 12 hours.
	if _, err := e.pool.Exec(e.ctx, `UPDATE sessions SET expires_at = now() + interval '10 minutes'`); err != nil {
		t.Fatal(err)
	}
	if left, _ := sessionLeft(t, admin, "/jobs"); left < 9*time.Minute || left > 10*time.Minute {
		t.Errorf("absolute end on the page: %v", left)
	}
	// No idle timeout: the absolute end.
	if _, err := e.pool.Exec(e.ctx, `UPDATE sessions SET expires_at = now() + interval '12 hours'`); err != nil {
		t.Fatal(err)
	}
	admin.do("POST", "/settings/sessions", url.Values{"lifetime_hours": {"12"}, "idle_minutes": {"0"}, "reauth_password": {"admin-pass-123"}})
	if left, _ := sessionLeft(t, admin, "/jobs"); left < 11*time.Hour+59*time.Minute || left > 12*time.Hour {
		t.Errorf("end without idle timeout: %v", left)
	}
	admin.do("POST", "/settings/sessions", url.Values{"lifetime_hours": {"12"}, "idle_minutes": {"60"}, "reauth_password": {"admin-pass-123"}})

	// Ended by inactivity: 0, answered with 200, never a lock-out, however
	// often a page asks; the page then shows the sign-in.
	if _, err := e.pool.Exec(e.ctx, `UPDATE sessions SET last_seen_at = now() - interval '61 minutes'`); err != nil {
		t.Fatal(err)
	}
	for range 20 {
		if l := askLeft(t, admin); l != 0 {
			t.Fatalf("ended session: %v left", l)
		}
	}
	anon := newClient(t, e)
	for range 20 {
		if l := askLeft(t, anon); l != 0 {
			t.Fatalf("no session: %v left", l)
		}
	}
	if code, loc, _ := admin.do("GET", "/jobs?x=1", nil); code != http.StatusSeeOther || loc != "/login?next=%2Fjobs%3Fx%3D1" {
		t.Errorf("ended session: %d %q", code, loc)
	}
	if !admin.login("admin", "admin-pass-123") {
		t.Fatal("sign-in refused after the session end checks")
	}
	// The sign-in page has no session end (no timer there).
	if _, _, page := anon.do("GET", "/login", nil); strings.Contains(page, "data-session-left") {
		t.Error("the sign-in page carries a session end")
	}
}

// #153: after the sign-in (password, two-factor) the console goes back
// to the page the session ended on, and only to a page of the console.
func TestSignInReturnsToPage(t *testing.T) {
	e := setup(t)
	now := time.Unix(1_800_000_000, 0)
	server.SetClock(e.srv, func() time.Time { return now })

	c := newClient(t, e)
	code, loc, _ := c.do("GET", "/runs?status=failed", nil)
	if code != http.StatusSeeOther || loc != "/login?next=%2Fruns%3Fstatus%3Dfailed" {
		t.Fatalf("not signed in: %d %q", code, loc)
	}
	if _, _, page := c.do("GET", loc, nil); !strings.Contains(page, `name="next" value="/runs?status=failed"`) {
		t.Error("the sign-in form does not carry the page")
	}
	if _, loc, _ := c.do("POST", "/login", url.Values{"username": {"admin"}, "password": {"admin-pass-123"}, "next": {"/runs?status=failed"}}); loc != "/runs?status=failed" {
		t.Errorf("after sign-in: %q", loc)
	}
	// Another site, a scheme, a backslash or a loop: the dashboard.
	for _, bad := range []string{"//evil.example/", "https://evil.example/", `/\evil.example`, "/login", "javascript:alert(1)", "/logout"} {
		c := newClient(t, e)
		if _, loc, _ := c.do("POST", "/login", url.Values{"username": {"admin"}, "password": {"admin-pass-123"}, "next": {bad}}); loc != "/" {
			t.Errorf("next %q: went to %q", bad, loc)
		}
		if _, _, page := c.do("GET", "/login?next="+url.QueryEscape(bad), nil); strings.Contains(page, `name="next"`) {
			t.Errorf("next %q: kept on the sign-in page", bad)
		}
	}

	// Through two-factor sign-in.
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	admin.do("POST", "/users", url.Values{"reauth_password": {"admin-pass-123"}, "username": {"ana"}, "role": {"operator"}, "password": {"correct-horse-9"}, "password2": {"correct-horse-9"}})
	ana := newClient(t, e)
	if !ana.login("ana", "correct-horse-9") {
		t.Fatal("login ana")
	}
	_, _, page := ana.do("GET", "/account/2fa", nil)
	m := regexp.MustCompile(`<code class="secret">([A-Z2-7 ]+)</code>`).FindStringSubmatch(page)
	if m == nil {
		t.Fatal("no 2FA secret")
	}
	secret := strings.ReplaceAll(m[1], " ", "")
	if code, _, _ := ana.do("POST", "/account/2fa/enable", url.Values{"setup": {setupOf(page)}, "code": {server.TOTPCodeForTest(secret, now)}, "password": {"correct-horse-9"}}); code != 200 {
		t.Fatalf("enable 2FA: %d", code)
	}
	now = now.Add(30 * time.Second)
	c2 := newClient(t, e)
	_, loc, _ = c2.do("POST", "/login", url.Values{"username": {"ana"}, "password": {"correct-horse-9"}, "next": {"/jobs"}})
	if loc != "/login/2fa?next=%2Fjobs" {
		t.Fatalf("second step: %q", loc)
	}
	if _, _, page := c2.do("GET", loc, nil); !strings.Contains(page, `name="next" value="/jobs"`) {
		t.Error("the two-factor form does not carry the page")
	}
	// A wrong code keeps the page for the next try.
	if _, _, page := c2.do("POST", "/login/2fa", url.Values{"code": {"000000"}, "next": {"/jobs"}}); !strings.Contains(page, `name="next" value="/jobs"`) {
		t.Error("a wrong code lost the page")
	}
	if _, loc, _ := c2.do("POST", "/login/2fa", url.Values{"code": {server.TOTPCodeForTest(secret, now)}, "next": {"/jobs"}}); loc != "/jobs" {
		t.Errorf("after two-factor sign-in: %q", loc)
	}
}

// 0.78 F1: the automatic reload of a page with active runs (marked with a
// cookie by app.js) does not count as activity, so the idle timeout still
// ends the session; the page still carries the right session end.
func TestAutoRefreshIsNotActivity(t *testing.T) {
	e := setup(t)
	admin := newClient(t, e)
	if !admin.login("admin", "admin-pass-123") {
		t.Fatal("login")
	}
	if _, err := e.pool.Exec(e.ctx, `UPDATE sessions SET last_seen_at = now() - interval '30 minutes'`); err != nil {
		t.Fatal(err)
	}
	idle := func() float64 {
		var s float64
		if err := e.pool.QueryRow(e.ctx, `SELECT EXTRACT(EPOCH FROM now()-last_seen_at)::float8 FROM sessions`).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	u, _ := url.Parse(admin.url)
	admin.c.Jar.SetCookies(u, []*http.Cookie{{Name: "bz_autorefresh", Value: "1", Path: "/"}})
	left, _ := sessionLeft(t, admin, "/runs")
	if left < 29*time.Minute || left > 30*time.Minute {
		t.Errorf("session end on an automatically reloaded page: %v", left)
	}
	if s := idle(); s < 29*60 {
		t.Errorf("the automatic reload extended the session: idle %vs", s)
	}
	// The console clears the mark: the next request is the user's again.
	for _, c := range admin.c.Jar.Cookies(u) {
		if c.Name == "bz_autorefresh" {
			t.Fatal("the reload mark was not cleared")
		}
	}
	if left, _ := sessionLeft(t, admin, "/runs"); left < 59*time.Minute {
		t.Errorf("session end after a click: %v", left)
	}
	if s := idle(); s > 60 {
		t.Errorf("a request of the user did not count: idle %vs", s)
	}
	// Once the idle time is over, an automatic reload ends at the sign-in.
	if _, err := e.pool.Exec(e.ctx, `UPDATE sessions SET last_seen_at = now() - interval '61 minutes'`); err != nil {
		t.Fatal(err)
	}
	admin.c.Jar.SetCookies(u, []*http.Cookie{{Name: "bz_autorefresh", Value: "1", Path: "/"}})
	if code, loc, _ := admin.do("GET", "/runs", nil); code != http.StatusSeeOther || !strings.HasPrefix(loc, "/login") {
		t.Errorf("reload after the idle timeout: %d %q", code, loc)
	}
}
