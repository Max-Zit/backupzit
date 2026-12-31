package server_test

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/server"
	"github.com/max-zit/backupzit/internal/testutil"
)

const (
	fzOrigin   = "https://fullzit.example.com"
	fzRedirect = fzOrigin + "/connect/callback"
	fzVerifier = "verifier-verifier-verifier-verifier-verifier-1"
	fzState    = "state-state-state-state-state-state-1"
)

func challengeOf(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// fzLink is the address FullZit opens; change alters its parameters.
func fzLink(change url.Values) string {
	q := url.Values{"client": {"fullzit"}, "v": {"1"}, "name": {"FullZit fullzit.example.com"}, "redirect_uri": {fzRedirect}, "state": {fzState},
		"code_challenge": {challengeOf(fzVerifier)}, "access": {"read_act"}}
	for k, v := range change {
		if v == nil {
			q.Del(k)
		} else {
			q[k] = v
		}
	}
	return "/connect?" + q.Encode()
}

var ticketRe = regexp.MustCompile(`name="request" value="([^"]+)"`)

// fzForm opens the page and returns the form with its signed request.
func fzForm(t *testing.T, c *client, link string, more url.Values) url.Values {
	t.Helper()
	code, _, body := c.do("GET", link, nil)
	m := ticketRe.FindStringSubmatch(body)
	if code != 200 || m == nil {
		t.Fatalf("connect page: %d %.300s", code, body)
	}
	f := url.Values{"request": {m[1]}, "do": {"allow"}, "address": {fzOrigin}, "actions": {"on"}, "reauth_password": {c.pw}}
	for k, v := range more {
		if v == nil {
			f.Del(k)
		} else {
			f[k] = v
		}
	}
	return f
}

// fzAllow clicks Allow and returns the code FullZit gets.
func fzAllow(t *testing.T, c *client, more url.Values) string {
	t.Helper()
	status, loc, body := c.do("POST", "/connect", fzForm(t, c, fzLink(nil), more))
	u, err := url.Parse(loc)
	if status != http.StatusSeeOther || err != nil || !strings.HasPrefix(loc, fzRedirect+"?") || u.Query().Get("state") != fzState || len(u.Query().Get("code")) != 43 {
		t.Fatalf("allow: %d %q %.600s", status, loc, body)
	}
	return u.Query().Get("code")
}

type fzGrant struct {
	Product     string          `json:"product"`
	InstanceID  string          `json:"instance_id"`
	ReadToken   string          `json:"read_token"`
	ActionToken *string         `json:"action_token"`
	ExpiresAt   time.Time       `json:"expires_at"`
	Service     json.RawMessage `json:"service"`
}

func postRaw(t *testing.T, e *env, p, body string) (int, http.Header, string) {
	t.Helper()
	resp, err := e.ts.Client().Post(e.ts.URL+p, "application/json", strings.NewReader(body))
	if err != nil {
		t.Error(err)
		return 0, nil, ""
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, string(b)
}

func fzBody(code, verifier, redirect string) string {
	b, _ := json.Marshal(map[string]string{"code": code, "code_verifier": verifier, "redirect_uri": redirect})
	return string(b)
}

func fzExchange(t *testing.T, e *env, code string) fzGrant {
	t.Helper()
	status, h, body := postRaw(t, e, "/api/v1/connect/token", fzBody(code, fzVerifier, fzRedirect))
	var g fzGrant
	if status != 200 || json.Unmarshal([]byte(body), &g) != nil || g.ReadToken == "" || h.Get("Cache-Control") != "no-store" {
		t.Fatalf("exchange: %d %s", status, body)
	}
	return g
}

func (e *env) count(t *testing.T, q string, args ...any) int {
	t.Helper()
	var n int
	if err := e.pool.QueryRow(e.ctx, q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func addUser(t *testing.T, e *env, name, role string) int64 {
	t.Helper()
	id, err := e.store.CreateUser(e.ctx, server.User{Username: name, Role: role}, "correct-horse-9")
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// The whole way: version, page, wrong and right address, exchange, renewal
// with the same token records, end.
func TestConnectFlow(t *testing.T) {
	e := setup(t)
	smtpSrv, err := testutil.StartSMTPServer()
	if err != nil {
		t.Fatal(err)
	}
	defer smtpSrv.Close()
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	host, port, _ := strings.Cut(smtpSrv.Addr, ":")
	if _, loc, _ := admin.do("POST", "/settings/email", url.Values{"action": {"save"}, "enabled": {"on"}, "host": {host}, "port": {port}, "security": {"none"},
		"from": {"backup@example.com"}, "to": {"it@example.com"}, "on_failure": {"on"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("mail settings: %s", loc)
	}
	boss := addUser(t, e, "boss", "admin")
	if _, err := e.pool.Exec(e.ctx, `UPDATE users SET email='boss@example.com' WHERE id=$1`, boss); err != nil {
		t.Fatal(err)
	}

	resp, err := e.ts.Client().Get(e.ts.URL + "/api/v1/connect")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || strings.TrimSpace(string(b)) != `{"version":1}` || resp.Header.Get("Cache-Control") != "no-store" {
		t.Errorf("version: %d %s", resp.StatusCode, b)
	}

	// An unknown address is not shown, only asked for; the page alone may
	// send its form on to it and cannot be framed.
	req, _ := http.NewRequest("GET", e.ts.URL+fzLink(url.Values{"name": {`<b>"x"`}}), nil)
	resp, err = admin.c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	page := regexp.MustCompile(`(?s)<main>.*</main>`).FindString(string(b))
	visible := regexp.MustCompile(`<[^>]*>`).ReplaceAllString(page, "")
	if resp.StatusCode != 200 || strings.Contains(visible, "fullzit.example.com") || strings.Contains(string(b), "<b>&#34;x") || strings.Contains(string(b), `<b>"x"`) {
		t.Errorf("unknown address page: %d %s", resp.StatusCode, visible)
	}
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "form-action 'self' "+fzOrigin+";") || !strings.Contains(csp, "frame-ancestors 'none'") {
		t.Errorf("CSP: %s", csp)
	}
	if !strings.Contains(page, `name="actions" checked`) || strings.Contains(page, `name="create_jobs" checked`) {
		t.Error("ticks of the first page")
	}

	// Refused: another address, no password, the extra right alone.
	for name, more := range map[string]url.Values{
		"address":     {"address": {"https://other.example.com"}},
		"port":        {"address": {"fullzit.example.com:8443"}},
		"no address":  {"address": nil},
		"no password": {"reauth_password": nil},
		"password":    {"reauth_password": {"wrong"}},
		"jobs only":   {"actions": nil, "create_jobs": {"on"}},
		"form":        {"request": {"x.y"}},
		"no button":   {"do": nil},
	} {
		if code, loc, _ := admin.do("POST", "/connect", fzForm(t, admin, fzLink(nil), more)); code < 400 || loc != "" {
			t.Errorf("%s: %d %q", name, code, loc)
		}
	}
	if n := e.count(t, `SELECT count(*) FROM fullzit_connect_codes`); n != 0 {
		t.Errorf("%d codes after refusals", n)
	}

	code := fzAllow(t, admin, url.Values{"address": {" FullZit.example.com/ "}})
	if n := e.count(t, `SELECT count(*) FROM api_tokens`); n != 0 {
		t.Error("a token before the exchange")
	}
	g := fzExchange(t, e, code)
	if g.Product != "backupzit" || g.InstanceID == "" || g.ActionToken == nil || string(g.Service) != "null" {
		t.Fatalf("grant: %+v", g)
	}
	if d := time.Until(g.ExpiresAt).Hours() / 24; d < 363 || d > 366 {
		t.Errorf("valid for %.0f days", d)
	}
	if code, body := apiCall(t, e, g.ReadToken, "GET", "/api/v1/zit/info"); code != 200 || !strings.Contains(body, g.InstanceID) {
		t.Errorf("read token: %d %s", code, body)
	}
	if code, _ := apiCall(t, e, g.ReadToken, "POST", "/api/v1/jobs/1/run"); code != 403 {
		t.Errorf("read token runs a job: %d", code)
	}
	if code, body := apiCall(t, e, *g.ActionToken, "GET", "/api/v1/zit/info"); code != 200 || !strings.Contains(body, `"actions"`) || strings.Contains(body, "jobs.create") {
		t.Errorf("action token: %d %s", code, body)
	}
	for i := 0; i < 100 && len(smtpSrv.Messages()) == 0; i++ {
		time.Sleep(50 * time.Millisecond)
	}
	if msgs := smtpSrv.Messages(); len(msgs) != 1 || !strings.Contains(fmt.Sprintf("%+v", msgs[0]), "boss@example.com") {
		t.Errorf("notice of a new connection: %+v", msgs)
	}
	if _, _, body := admin.do("GET", "/settings/fullzit", nil); !strings.Contains(body, fzOrigin) || !strings.Contains(body, `/end"`) {
		t.Error("connection not listed in the settings")
	}

	// Again, by another administrator: no address to type, the same records.
	ids := func() string {
		var s string
		if err := e.pool.QueryRow(e.ctx, `SELECT string_agg(id::text, ',' ORDER BY id) FROM api_tokens`).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	before := ids()
	bc := newClient(t, e)
	bc.login("boss", "correct-horse-9")
	code = fzAllow(t, bc, url.Values{"address": nil, "create_jobs": {"on"}})
	if c, _ := apiCall(t, e, g.ReadToken, "GET", "/api/v1/status"); c != 200 {
		t.Errorf("old token before the exchange: %d", c)
	}
	g2 := fzExchange(t, e, code)
	if ids() != before {
		t.Errorf("token records %s, before %s", ids(), before)
	}
	for _, old := range []string{g.ReadToken, *g.ActionToken} {
		if c, _ := apiCall(t, e, old, "GET", "/api/v1/status"); c != 401 {
			t.Errorf("old secret after the renewal: %d", c)
		}
	}
	if c, body := apiCall(t, e, *g2.ActionToken, "GET", "/api/v1/zit/info"); c != 200 || !strings.Contains(body, "jobs.create") {
		t.Errorf("extra right: %d %s", c, body)
	}
	if n := e.count(t, `SELECT count(*) FROM api_tokens t JOIN users u ON u.id=t.user_id WHERE u.username='boss'`); n != 2 {
		t.Errorf("%d tokens of the new approver", n)
	}
	// The extra right is off again on the page, which says it is there now.
	if _, _, body := admin.do("GET", fzLink(nil), nil); strings.Contains(body, `name="create_jobs" checked`) || !strings.Contains(body, "may create jobs now") {
		t.Error("page of a renewal")
	}
	// Reading only: the token for actions goes.
	g3 := fzExchange(t, e, fzAllow(t, admin, url.Values{"actions": nil}))
	if g3.ActionToken != nil || e.count(t, `SELECT count(*) FROM api_tokens`) != 1 {
		t.Error("actions after a renewal for reading only")
	}
	if n := len(smtpSrv.Messages()); n != 2 || !strings.Contains(fmt.Sprint(smtpSrv.Messages()[1]), "more rights") { // the second for the right to create jobs
		t.Errorf("%d notices after renewals", n)
	}

	// End: only the connection's own token for reading.
	hand := apiToken(t, admin, "admin")
	if c, _ := apiCall(t, e, hand, "DELETE", "/api/v1/connect"); c != 403 {
		t.Errorf("another token ends the connection: %d", c)
	}
	if c, _ := apiCall(t, e, g3.ReadToken, "DELETE", "/api/v1/connect"); c != 200 {
		t.Errorf("end: %d", c)
	}
	if c, _ := apiCall(t, e, g3.ReadToken, "GET", "/api/v1/status"); c != 401 {
		t.Errorf("token after the end: %d", c)
	}
	// The button in the console ends both tokens and an allowed code.
	g = fzExchange(t, e, fzAllow(t, admin, nil))
	pending := fzAllow(t, admin, nil)
	var id int64
	if err := e.pool.QueryRow(e.ctx, `SELECT id FROM fullzit_connections`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if _, loc, _ := admin.do("POST", "/settings/fullzit/"+itoa(id)+"/end", url.Values{}); !strings.Contains(loc, "msg=") {
		t.Errorf("end button: %s", loc)
	}
	if n := e.count(t, `SELECT count(*) FROM api_tokens WHERE connection_id IS NOT NULL`); n != 0 {
		t.Errorf("%d tokens after End", n)
	}
	if c, _, _ := postRaw(t, e, "/api/v1/connect/token", fzBody(pending, fzVerifier, fzRedirect)); c != 400 {
		t.Errorf("code allowed before End: %d", c)
	}

	// Nothing secret in the audit log.
	for _, x := range []string{code, pending, fzVerifier, g.ReadToken, *g.ActionToken, g2.ReadToken, fzState} {
		if n := e.count(t, `SELECT count(*) FROM audit_log WHERE detail LIKE '%'||$1||'%'`, x); n != 0 {
			t.Errorf("secret in the audit log")
		}
	}
	for _, a := range []string{"connect.shown", "connect.allow", "connect.exchange", "connect.refused", "connect.end"} {
		if e.count(t, `SELECT count(*) FROM audit_log WHERE action=$1 AND detail LIKE '%'||$2||'%'`, a, fzOrigin) == 0 {
			t.Errorf("no audit entry %s", a)
		}
	}
}

// A wrong request gets an error page here, never a redirect, signed in or not.
func TestConnectBadLinks(t *testing.T) {
	e := setup(t)
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	guest := newClient(t, e)
	links := map[string]string{
		"repeated":   fzLink(nil) + "&state=" + fzState,
		"empty":      "/connect",
		"bad escape": fzLink(nil) + "&name=%zz",
	}
	for name, ch := range map[string]url.Values{
		"client": {"client": {"other"}}, "version": {"v": {"2"}}, "public_key": {"public_key": {"x"}}, "unknown": {"x": {"1"}}, "marker": {"b": {"2"}},
		"access": {"access": {"admin"}}, "short state": {"state": {"abc"}}, "state": {"state": {fzState + "\r\nX: y"}}, "challenge": {"code_challenge": {"abc"}},
		"no name": {"name": nil}, "long name": {"name": {strings.Repeat("x", 61)}}, "bidi name": {"name": {"a\u202eb"}},
	} {
		links[name] = fzLink(ch)
	}
	for _, u := range []string{"http://fullzit.example.com/connect/callback", "https://fullzit.example.com/", "https://fullzit.example.com/connect/callback/", "https://fullzit.example.com/connect/callback?x=1",
		"https://fullzit.example.com/connect/callback?", "https://fullzit.example.com/connect/callback#", "https://fullzit.example.com@evil.example/connect/callback", "https://evil.example\\@fullzit.example.com/connect/callback",
		"https://fullzit.example.com/x/../connect/callback", "https://fullzit.example.com/connect%2fcallback", "https://a;b.example/connect/callback", "https://a b.example/connect/callback", "https://[::1]/connect/callback",
		"https://2130706433/connect/callback", "https://0x7f.1/connect/callback", "https://fullzit.example.com:99999/connect/callback", "https://fullzit.example.com:/connect/callback", "https:///connect/callback",
		"//evil.example/connect/callback", "javascript:alert(1)", "https://" + strings.Repeat("a.", 150) + "example/connect/callback"} {
		links["redirect "+u] = fzLink(url.Values{"redirect_uri": {u}})
	}
	for name, link := range links {
		for who, c := range map[string]*client{"admin": admin, "guest": guest} {
			if code, loc, body := c.do("GET", link, nil); code != 400 || loc != "" || strings.Contains(body, "evil.example") {
				t.Errorf("%s (%s): %d %q", name, who, code, loc)
			}
		}
	}
	// An international name is compared and used in punycode.
	idn := url.Values{"redirect_uri": {"https://füllzit.example/connect/callback"}}
	f := fzForm(t, admin, fzLink(idn), url.Values{"address": {"füllzit.example"}})
	if code, loc, _ := admin.do("POST", "/connect", f); code != 303 || !strings.HasPrefix(loc, "https://xn--fllzit-3ya.example/connect/callback?code=") {
		t.Errorf("international name: %d %s", code, loc)
	}
}

// Strict cookies, sign-in and back, administrators only, CSRF, Cancel and
// changed form fields.
func TestConnectPageAccess(t *testing.T) {
	e := setup(t)
	addUser(t, e, "op1", "operator")
	addUser(t, e, "boss", "admin")
	// The longest request still survives the sign-in.
	long := fzLink(url.Values{"state": {strings.Repeat("s", 200)}, "name": {strings.Repeat("\U0001F600", 60)},
		"redirect_uri": {"https://" + strings.Repeat("abcdefghi.", 24) + "example:8443/connect/callback"}})
	guest := newClient(t, e)
	req, _ := http.NewRequest("GET", e.ts.URL+long, nil)
	resp, err := guest.c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	m := regexp.MustCompile(`<meta http-equiv="refresh" content="0;url=([^"]+)">`).FindStringSubmatch(string(b))
	if resp.StatusCode != 200 || m == nil || resp.Header.Get("Referrer-Policy") != "no-referrer" || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("continue page: %d %v %s", resp.StatusCode, resp.Header, b)
	}
	again := strings.ReplaceAll(m[1], "&amp;", "&")
	if !strings.HasSuffix(again, "&b=1") || !strings.HasPrefix(again, "/connect?") {
		t.Fatalf("again: %s", again)
	}
	code, loc, _ := guest.do("GET", again, nil)
	u, _ := url.Parse(loc)
	if code != 303 || u == nil || u.Path != "/login" {
		t.Fatalf("without a session: %d %s", code, loc)
	}
	next := u.Query().Get("next")
	if strings.Contains(next, "b=1") {
		t.Errorf("marker kept: %s", next)
	}
	_, _, body := guest.do("GET", loc, nil)
	if !strings.Contains(body, `name="next"`) {
		t.Error("sign-in page forgot the way back")
	}
	guest.pw = "admin-pass-123"
	if _, loc, _ = guest.do("POST", "/login", url.Values{"username": {"admin"}, "password": {"admin-pass-123"}, "next": {next}}); loc != next {
		t.Errorf("after the sign-in: %s", loc)
	}
	if code, _, _ := guest.do("GET", loc, nil); code != 200 {
		t.Errorf("page after the sign-in: %d", code)
	}

	op := newClient(t, e)
	op.login("op1", "correct-horse-9")
	if code, _, _ := op.do("GET", fzLink(nil), nil); code != 403 {
		t.Errorf("operator: %d", code)
	}
	if code, _, _ := op.do("POST", "/connect", url.Values{"do": {"allow"}}); code != 403 {
		t.Errorf("operator allows: %d", code)
	}

	admin := guest
	f := fzForm(t, admin, fzLink(nil), nil)
	// Another site's form.
	req, _ = http.NewRequest("POST", e.ts.URL+"/connect", strings.NewReader(f.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "https://evil.example")
	if resp, err = admin.c.Do(req); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 403 {
		t.Errorf("cross-site form: %d", resp.StatusCode)
	}
	// Another administrator's form.
	boss := newClient(t, e)
	boss.login("boss", "correct-horse-9")
	f.Set("reauth_password", boss.pw)
	if code, loc, _ := boss.do("POST", "/connect", f); code != 400 || loc != "" {
		t.Errorf("form of another administrator: %d %s", code, loc)
	}
	// Fields and an address that say something else are not believed.
	f = fzForm(t, admin, fzLink(nil), url.Values{"redirect_uri": {"https://evil.example/connect/callback"}, "state": {strings.Repeat("e", 40)}})
	if _, loc, _ := admin.do("POST", "/connect?redirect_uri=https%3A%2F%2Fevil.example%2Fconnect%2Fcallback", f); !strings.HasPrefix(loc, fzRedirect+"?") || !strings.Contains(loc, fzState) {
		t.Errorf("changed fields: %s", loc)
	}
	// A page left open.
	f = fzForm(t, admin, fzLink(nil), nil)
	server.SetClock(e.srv, func() time.Time { return time.Now().Add(31 * time.Minute) })
	if code, loc, _ := admin.do("POST", "/connect", f); code != 400 || loc != "" {
		t.Errorf("old form: %d %s", code, loc)
	}
	server.SetClock(e.srv, time.Now)

	// Cancel: back to FullZit only when the address was typed or is known.
	cancel := func(more url.Values) (int, string) {
		more["do"], more["reauth_password"] = []string{"cancel"}, nil
		code, loc, _ := admin.do("POST", "/connect", fzForm(t, admin, fzLink(nil), more))
		return code, loc
	}
	denied := fzRedirect + "?error=access_denied&state=" + fzState
	if code, loc := cancel(url.Values{"address": {""}}); code != 200 || loc != "" {
		t.Errorf("cancel for an unknown address: %d %s", code, loc)
	}
	if code, loc := cancel(url.Values{}); code != 303 || loc != denied {
		t.Errorf("cancel, address typed: %d %s", code, loc)
	}
	fzExchange(t, e, fzAllow(t, admin, nil))
	if code, loc := cancel(url.Values{"address": nil}); code != 303 || loc != denied {
		t.Errorf("cancel, known address: %d %s", code, loc)
	}
}

// Codes: once, in time, with the right verifier and address, by one of two
// at the same time; wrong ones are limited without blocking the sign-in.
func TestConnectCodes(t *testing.T) {
	e := setup(t)
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	now := time.Now()
	server.SetClock(e.srv, func() time.Time { return now })
	const p = "/api/v1/connect/token"
	var answer string
	bad := func(name, body string) {
		t.Helper()
		now = now.Add(time.Minute) // not the limiter's turn yet
		code, _, got := postRaw(t, e, p, body)
		if code != 400 || answer != "" && got != answer {
			t.Errorf("%s: %d %s", name, code, got)
		}
		answer = got
	}
	fresh := func() string { return fzAllow(t, admin, nil) }
	ok := fresh()
	bad("not json", "x")
	bad("unknown", fzBody(strings.Repeat("A", 43), fzVerifier, fzRedirect))
	bad("public_key", strings.Replace(fzBody(ok, fzVerifier, fzRedirect), "{", `{"public_key":"x",`, 1))
	bad("too long", strings.Repeat(" ", 5000)+fzBody(ok, fzVerifier, fzRedirect))
	bad("two values", fzBody(ok, fzVerifier, fzRedirect)+"{}")
	c := fresh()
	bad("verifier", fzBody(c, strings.Repeat("z", 43), fzRedirect))
	bad("right verifier after a wrong one", fzBody(c, fzVerifier, fzRedirect))
	bad("redirect_uri", fzBody(fresh(), fzVerifier, "https://fullzit.example.com:443/connect/callback"))
	c = fresh()
	if _, err := e.pool.Exec(e.ctx, `UPDATE fullzit_connect_codes SET expires_at=now()-interval '1 second' WHERE used_at IS NULL AND id=(SELECT max(id) FROM fullzit_connect_codes)`); err != nil {
		t.Fatal(err)
	}
	bad("late", fzBody(c, fzVerifier, fzRedirect))
	if n := e.count(t, `SELECT count(*) FROM api_tokens`); n != 0 {
		t.Fatalf("%d tokens from wrong codes", n)
	}

	// Used twice: what it made ends.
	g := fzExchange(t, e, ok)
	bad("twice", fzBody(ok, fzVerifier, fzRedirect))
	if n := e.count(t, `SELECT count(*) FROM api_tokens`); n != 0 {
		t.Errorf("%d tokens after a code was used twice", n)
	}
	if code, _ := apiCall(t, e, g.ReadToken, "GET", "/api/v1/status"); code != 401 {
		t.Errorf("token of a code used twice: %d", code)
	}
	// Not what a later code made, and not after its 2 minutes.
	c1 := fresh()
	fzExchange(t, e, c1)
	c2 := fzAllow(t, admin, nil)
	g = fzExchange(t, e, c2)
	bad("an older code", fzBody(c1, fzVerifier, fzRedirect))
	if _, err := e.pool.Exec(e.ctx, `UPDATE fullzit_connect_codes SET expires_at=now()-interval '1 second'`); err != nil {
		t.Fatal(err)
	}
	bad("twice, late", fzBody(c2, fzVerifier, fzRedirect))
	if code, _ := apiCall(t, e, g.ReadToken, "GET", "/api/v1/status"); code != 200 {
		t.Errorf("connection after late second uses: %d", code)
	}

	// At the same time: at most one gets tokens, and they are ended.
	now = now.Add(time.Minute)
	c = fresh()
	var wg sync.WaitGroup
	var mu sync.Mutex
	got := map[int]int{}
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			code, _, _ := postRaw(t, e, p, fzBody(c, fzVerifier, fzRedirect))
			mu.Lock()
			got[code]++
			mu.Unlock()
		}()
	}
	wg.Wait()
	if got[200] != 1 || got[400] != 5 {
		t.Errorf("one code, six exchanges: %v", got)
	}
	if n := e.count(t, `SELECT count(*) FROM api_tokens`); n != 0 {
		t.Errorf("%d tokens after the race", n)
	}
	// Two codes for one new address at the same time: one connection.
	c1, c2 = fresh(), fresh()
	for _, c := range []string{c1, c2} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if code, _, body := postRaw(t, e, p, fzBody(c, fzVerifier, fzRedirect)); code != 200 {
				t.Errorf("two codes: %d %s", code, body)
			}
		}()
	}
	wg.Wait()
	if n := e.count(t, `SELECT count(*) FROM fullzit_connections`); n != 1 || e.count(t, `SELECT count(*) FROM api_tokens`) != 2 {
		t.Errorf("%d connections", n)
	}

	// The limit: 10 a minute, then 429, for a right code too.
	now = now.Add(2 * time.Minute)
	c = fresh()
	for i := range 10 {
		if code, _, _ := postRaw(t, e, p, fzBody(strings.Repeat("B", 43), fzVerifier, fzRedirect)); code != 400 {
			t.Fatalf("wrong code %d: %d", i, code)
		}
	}
	code, h, _ := postRaw(t, e, p, fzBody(c, fzVerifier, fzRedirect))
	if code != 429 || h.Get("Retry-After") == "" {
		t.Errorf("11th: %d %v", code, h)
	}
	if n := e.count(t, `SELECT count(*) FROM login_blocks`); n != 0 {
		t.Error("wrong codes blocked the address")
	}
	if !newClient(t, e).login("admin", "admin-pass-123") {
		t.Error("sign-in after wrong codes")
	}
	now = now.Add(time.Minute)
	fzExchange(t, e, c)
}

// The tokens end with the approver's rights, and a code is worth nothing
// when they are lost before the exchange.
func TestConnectApprover(t *testing.T) {
	e := setup(t)
	// The refused tokens below must not block this address.
	if err := e.store.SetSetting(e.ctx, "login_protection", map[string]any{"max_attempts": 100, "max_user_attempts": 100, "window_minutes": 15, "block_minutes": 15, "trusted_networks": []string{"127.0.0.1"}}); err != nil {
		t.Fatal(err)
	}
	id := addUser(t, e, "boss", "admin")
	boss := newClient(t, e)
	set := func(role string, disabled bool) {
		t.Helper()
		if err := e.store.UpdateUser(e.ctx, server.User{ID: id, Role: role, Disabled: disabled}); err != nil {
			t.Fatal(err)
		}
	}
	for name, lose := range map[string]func(){
		"disabled": func() { set("admin", true) },
		"operator": func() { set("operator", false) },
		"password reset": func() {
			admin := newClient(t, e)
			admin.login("admin", "admin-pass-123")
			if _, loc, _ := admin.do("POST", "/users/"+itoa(id)+"/password", url.Values{"password": {"correct-horse-9"}, "password2": {"correct-horse-9"}, "reauth_password": {"admin-pass-123"}}); !strings.Contains(loc, "msg=") {
				t.Fatalf("reset: %s", loc)
			}
		},
	} {
		set("admin", false)
		boss.login("boss", "correct-horse-9")
		g := fzExchange(t, e, fzAllow(t, boss, nil))
		pending := fzAllow(t, boss, nil)
		lose()
		set("admin", false) // coming back does not bring them back
		for _, tok := range []string{g.ReadToken, *g.ActionToken} {
			if code, _ := apiCall(t, e, tok, "GET", "/api/v1/status"); code != 401 {
				t.Errorf("%s: token answers %d", name, code)
			}
		}
		if code, _, _ := postRaw(t, e, "/api/v1/connect/token", fzBody(pending, fzVerifier, fzRedirect)); code != 400 {
			t.Errorf("%s: code allowed before gives %d", name, code)
		}
		if n := e.count(t, `SELECT count(*) FROM fullzit_connections`); n != 0 {
			t.Errorf("%s: %d connections left", name, n)
		}
	}

	// Straight in the database (no code of ours ran): still no use.
	boss.login("boss", "correct-horse-9")
	g := fzExchange(t, e, fzAllow(t, boss, nil))
	pending := fzAllow(t, boss, nil)
	if _, err := e.pool.Exec(e.ctx, `UPDATE users SET role='operator' WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	if code, _ := apiCall(t, e, g.ReadToken, "GET", "/api/v1/status"); code != 401 {
		t.Errorf("token of an operator: %d", code)
	}
	if code, _, _ := postRaw(t, e, "/api/v1/connect/token", fzBody(pending, fzVerifier, fzRedirect)); code != 400 {
		t.Errorf("code of an operator: %d", code)
	}
	set("admin", false)
	boss.login("boss", "correct-horse-9")
	fzExchange(t, e, fzAllow(t, boss, nil))
	if err := e.store.DeleteUser(e.ctx, id); err != nil {
		t.Fatal(err)
	}
	if n := e.count(t, `SELECT count(*) FROM fullzit_connections`) + e.count(t, `SELECT count(*) FROM api_tokens`); n != 0 {
		t.Error("connection of a deleted approver")
	}

	// Required two-factor sign-in must be set up before Allow.
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	if _, loc, _ := admin.do("POST", "/settings/sessions", url.Values{"lifetime_hours": {"12"}, "idle_minutes": {"0"}, "require_2fa": {"admins"}, "reauth_password": {"admin-pass-123"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("2FA rule: %s", loc)
	}
	if _, loc, _ := admin.do("GET", fzLink(nil), nil); !strings.HasPrefix(loc, "/account/2fa") {
		t.Errorf("page without the required 2FA: %s", loc)
	}
}

// Directory accounts: 90 days; a role taken away in the directory ends the
// tokens; single sign-on confirms by a fresh sign-in, but a FullZit that is
// the identity provider cannot approve itself.
func TestConnectDirectoryAccounts(t *testing.T) {
	e := setup(t)
	idp := newFakeOIDC(t, "bz-admins")
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	if _, loc, _ := admin.do("POST", "/settings/sso", url.Values{"reauth_password": {"admin-pass-123"}, "protocol": {"oidc"}, "issuer": {idp.ts.URL}, "client_id": {"console"}, "client_secret": {"s3cret"},
		"ca_cert": {idp.caPEM()}, "admin_group": {"bz-admins"}, "viewer_group": {"others"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("SSO settings: %s", loc)
	}
	signIn := func(c *client, next string) string {
		t.Helper()
		_, auth, _ := c.do("GET", "/login/sso?"+url.Values{"next": {next}}.Encode(), nil)
		au, err := url.Parse(auth)
		if err != nil {
			t.Fatal(err)
		}
		idp.mu.Lock()
		idp.nonce = au.Query().Get("nonce")
		idp.mu.Unlock()
		status, loc, body := c.do("GET", "/login/sso/callback?code=c1&state="+url.QueryEscape(au.Query().Get("state")), nil)
		return ssoLanding(t, status, loc, body)
	}
	alice := newClient(t, e)
	link := fzLink(url.Values{"name": {strings.Repeat("\U0001F600", 60)}, "state": {strings.Repeat("s", 200)}})
	if loc := signIn(alice, link); loc != link {
		t.Errorf("after single sign-on: %s", loc)
	}
	// An ordinary sign-in confirms nothing.
	if code, loc, _ := alice.do("POST", "/connect", fzForm(t, alice, fzLink(nil), nil)); code != 403 || loc != "" {
		t.Errorf("ordinary single sign-on: %d %s", code, loc)
	}
	confirm := func(next string) string {
		t.Helper()
		_, status, loc, body := idp.visit(t, alice, "/account/confirm?"+url.Values{"next": {next}}.Encode())
		return ssoConfirmed(t, status, loc, body)
	}
	if loc := confirm(link); loc != link {
		t.Errorf("after the confirmation: %s", loc)
	}
	g := fzExchange(t, e, fzAllow(t, alice, nil))
	if d := time.Until(g.ExpiresAt).Hours() / 24; d < 88 || d > 91 {
		t.Errorf("single sign-on account: %.0f days", d)
	}
	// Older than 5 minutes: sign in again.
	if _, err := e.pool.Exec(e.ctx, `UPDATE sessions SET confirmed_at=now()-interval '6 minutes'`); err != nil {
		t.Fatal(err)
	}
	if code, loc, _ := alice.do("POST", "/connect", fzForm(t, alice, fzLink(nil), nil)); code != 403 || loc != "" {
		t.Errorf("old single sign-on: %d %s", code, loc)
	}
	// The identity provider's own host asks, on another port.
	confirm("/")
	self := "https://127.0.0.1:9443"
	own := fzLink(url.Values{"redirect_uri": {self + "/connect/callback"}})
	if code, loc, _ := alice.do("POST", "/connect", fzForm(t, alice, own, url.Values{"address": {self}})); code != 403 || loc != "" {
		t.Errorf("FullZit approved itself: %d %s", code, loc)
	}
	if code, loc, _ := admin.do("POST", "/connect", fzForm(t, admin, own, url.Values{"address": {self}})); code != 303 {
		t.Errorf("local administrator for the same address: %d %s", code, loc)
	}
	// The group is gone at the next sign-in.
	idp.groups = []string{"others"}
	signIn(alice, "/")
	if code, _ := apiCall(t, e, g.ReadToken, "GET", "/api/v1/status"); code != 401 {
		t.Errorf("token after the directory took the role: %d", code)
	}

	// LDAP: the directory is asked, at the exchange and at every use.
	id := addUser(t, e, "lena", "admin")
	lena := newClient(t, e)
	lena.login("lena", "correct-horse-9")
	if err := e.store.SetSetting(e.ctx, "ldap", server.LDAPSettings{Enabled: true}); err != nil {
		t.Fatal(err)
	}
	role := "admin"
	defer server.UseLDAPLookup(func(string) (string, error) { return role, nil })()
	code := fzAllow(t, lena, nil)
	if _, err := e.pool.Exec(e.ctx, `UPDATE users SET source='ldap' WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	g = fzExchange(t, e, code)
	if d := time.Until(g.ExpiresAt).Hours() / 24; d > 91 {
		t.Errorf("LDAP account: %.0f days", d)
	}
	role = "operator"
	e.srv.ForgetLDAPTokenChecks()
	if c, _ := apiCall(t, e, g.ReadToken, "GET", "/api/v1/status"); c != 401 {
		t.Errorf("read token of an LDAP operator: %d", c)
	}
}

// A token with the narrow right may make exactly the listed calls: every
// route of the API is tried.
func TestActionTokenRoutes(t *testing.T) {
	e := setup(t)
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	hand := apiToken(t, admin, "actions")
	g := fzExchange(t, e, fzAllow(t, admin, nil))
	raw, err := os.ReadFile("openapi.json") // TestOpenAPIMatchesRoutes keeps it complete
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Paths map[string]map[string]json.RawMessage `json:"paths"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	may := []string{"POST /api/v1/jobs/{id}/run", "POST /api/v1/jobs/{id}/test", "POST /api/v1/jobs/{id}/check", "POST /api/v1/jobs/{id}/enable", "POST /api/v1/jobs/{id}/disable"}
	open := []string{"GET /api/v1/connect", "POST /api/v1/connect/token", "GET /api/v1/openapi.json"} // no token
	// Reading, but with the right to restore files only (TestFileRestoreAPI).
	closed := []string{"GET /api/v1/runs/{id}/log", "GET /api/v1/runs/{id}/files", "GET /api/v1/runs/{id}/files/find"}
	n := 0
	for p, ops := range doc.Paths {
		for m := range ops {
			route := strings.ToUpper(m) + " " + p
			if slices.Contains(open, route) {
				continue
			}
			n++
			want := slices.Contains(may, route) || m == "get" && !slices.Contains(closed, route)
			for who, tok := range map[string]string{"hand-made": hand, "connection": *g.ActionToken} {
				code, body := apiCall(t, e, tok, strings.ToUpper(m), strings.ReplaceAll(p, "{id}", "999999"))
				if (code != 403) != want || code == 401 {
					t.Errorf("%s token, %s: %d %s", who, route, code, body)
				}
			}
		}
	}
	if n < 20 {
		t.Fatalf("only %d routes", n)
	}
	// It reads as a viewer: an operator role would open more.
	if _, body := apiCall(t, e, hand, "GET", "/api/v1/zit/info"); !strings.Contains(body, `"role":"viewer"`) || !strings.Contains(body, `"scopes":["read","actions"]`) {
		t.Errorf("token info: %s", body)
	}
	// A right this version does not know allows nothing.
	if _, err := e.pool.Exec(e.ctx, `UPDATE api_tokens SET scope='later' WHERE scope='actions'`); err != nil {
		t.Fatal(err)
	}
	if code, _ := apiCall(t, e, hand, "GET", "/api/v1/status"); code != 403 {
		t.Errorf("unknown scope: %d", code)
	}
	// Only who manages jobs can make one.
	addUser(t, e, "view1", "viewer")
	v := newClient(t, e)
	v.login("view1", "correct-horse-9")
	if _, loc, _ := v.do("POST", "/account/tokens", url.Values{"name": {"x"}, "role": {"actions"}, "days": {"30"}, "reauth_password": {v.pw}}); !strings.Contains(loc, "err=") {
		t.Errorf("viewer made a token for actions: %s", loc)
	}
}

// Jobs from templates through a connection: four-eyes approval, a renewal in
// between, and End.
func TestConnectJobsAndApproval(t *testing.T) {
	e := setup(t)
	addUser(t, e, "boss", "admin")
	admin, boss := newClient(t, e), newClient(t, e)
	admin.login("admin", "admin-pass-123")
	boss.login("boss", "correct-horse-9")
	target, _ := e.store.CreateTarget(e.ctx, server.Target{Name: "t", Kind: "local", URL: t.TempDir()})
	a1, a2 := enrollAs(t, e, "web1", "Debian GNU/Linux 12"), enrollAs(t, e, "web2", "Debian GNU/Linux 12")
	tpl, err := e.store.CreateJobTemplate(e.ctx, server.JobTemplate{Name: "data", Kind: server.JobFiles, TargetID: target, Paths: []string{"/srv"}, Schedule: "0 22 * * *"})
	if err != nil {
		t.Fatal(err)
	}
	jobID, err := e.store.CreateJob(e.ctx, server.Job{Kind: server.JobFiles, AgentID: a1.ID, TargetID: target, Name: "own", Paths: []string{"/etc"}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.store.SetSetting(e.ctx, "four_eyes", true); err != nil {
		t.Fatal(err)
	}
	with := url.Values{"create_jobs": {"on"}}
	ask := func(tok, key string, agent int64) (int, int64) {
		t.Helper()
		code, body := apiPostKey(t, e, tok, "/api/v1/jobs", key, fmt.Sprintf(`{"template_id":%d,"agent_id":%d,"name":"n"}`, tpl, agent))
		var x struct {
			ApprovalID int64 `json:"approval_id"`
		}
		_ = json.Unmarshal([]byte(body), &x)
		return code, x.ApprovalID
	}
	g := fzExchange(t, e, fzAllow(t, admin, with))
	if code, _ := apiCall(t, e, *g.ActionToken, "POST", "/api/v1/jobs/"+itoa(jobID)+"/disable"); code != 409 {
		t.Errorf("disable with four-eyes: %d", code)
	}
	code, first := ask(*g.ActionToken, "k1", a1.ID)
	if code != 202 || first == 0 {
		t.Fatalf("job request: %d %d", code, first)
	}
	g = fzExchange(t, e, fzAllow(t, admin, with))
	if code, again := ask(*g.ActionToken, "k1", a1.ID); code != 202 || again != first {
		t.Errorf("same key after a renewal: %d, approval %d instead of %d", code, again, first)
	}
	if _, loc, _ := boss.do("POST", "/approvals/"+itoa(first)+"/approve", url.Values{}); !strings.Contains(loc, "msg=") {
		t.Errorf("approve after a renewal: %s", loc)
	}
	if len(jobsFrom(t, e, tpl)) != 1 {
		t.Error("no job after the approval")
	}
	if _, second := ask(*g.ActionToken, "k2", a2.ID); second == 0 {
		t.Fatal("second request")
	}
	if code, _ := apiCall(t, e, g.ReadToken, "DELETE", "/api/v1/connect"); code != 200 {
		t.Fatalf("end: %d", code)
	}
	if n := e.count(t, `SELECT count(*) FROM approvals WHERE status='pending'`); n != 0 {
		t.Errorf("%d requests wait after End", n)
	}
}
