package server_test

import (
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/server"
	"github.com/max-zit/backupzit/internal/webauthn"
	"github.com/max-zit/backupzit/internal/webauthn/webauthntest"
)

const keyHost = "backup.example.com"

type factorEnv struct {
	*env
	now   atomic.Int64
	ana   *client
	pw    string
	uid   int64
	app1  string
	setup string // of the last set-up page (newSecret)
}

func newFactorEnv(t *testing.T) *factorEnv {
	x := &factorEnv{env: setup(t), pw: "correct-horse-9"}
	x.now.Store(1_800_000_000)
	server.SetClock(x.srv, func() time.Time { return time.Unix(x.now.Load(), 0) })
	admin := newClient(t, x.env)
	admin.login("admin", "admin-pass-123")
	admin.do("POST", "/users", url.Values{"reauth_password": {"admin-pass-123"}, "username": {"ana"}, "role": {"viewer"}, "password": {x.pw}, "password2": {x.pw}})
	x.ana = newClient(t, x.env)
	x.ana.login("ana", x.pw)
	x.app1, _ = t1Enable2FA(t, x.ana, x.pw, x.at())
	users, _ := x.store.ListUsers(x.ctx)
	for _, u := range users {
		if u.Username == "ana" {
			x.uid = u.ID
		}
	}
	return x
}

func (x *factorEnv) at() time.Time { return time.Unix(x.now.Load(), 0) }

// code is the next unused code of an app.
func (x *factorEnv) code(secret string) string {
	x.now.Add(60)
	return server.TOTPCodeForTest(secret, x.at())
}

func (x *factorEnv) post(t *testing.T, path string, v url.Values) string {
	t.Helper()
	_, loc, _ := x.ana.do("POST", path, v)
	return loc + " " + unflash(loc)
}

var factorRow = regexp.MustCompile(`/account/2fa/factors/(\d+)/rename" class="factor-name"><input name="name" value="([^"]*)"`)

// factors are the names and IDs the page lists.
func (x *factorEnv) factors(t *testing.T) map[string]string {
	t.Helper()
	_, _, page := x.ana.do("GET", "/account/2fa", nil)
	out := map[string]string{}
	for _, m := range factorRow.FindAllStringSubmatch(page, -1) {
		out[m[2]] = m[1]
	}
	return out
}

func (x *factorEnv) newSecret(t *testing.T) string {
	t.Helper()
	code, loc, page := x.ana.do("GET", "/account/2fa/app?new=1", nil)
	m := regexp.MustCompile(`<code class="secret">([A-Z2-7 ]+)</code>`).FindStringSubmatch(page)
	if m == nil {
		t.Fatalf("no key on the page: %d %s", code, unflash(loc))
	}
	x.setup = setupOf(page)
	return strings.ReplaceAll(m[1], " ", "")
}

var setupField = regexp.MustCompile(`name="setup" value="([^"]+)"`)

// setupOf is the signed key in the form of a set-up page.
func setupOf(page string) string {
	if m := setupField.FindStringSubmatch(page); m != nil {
		return m[1]
	}
	return ""
}

// signIn tries a sign-in with a code.
func (x *factorEnv) signIn(t *testing.T, code string) (*client, bool) {
	t.Helper()
	c := newClient(t, x.env)
	if _, loc, _ := c.do("POST", "/login", url.Values{"username": {"ana"}, "password": {x.pw}}); loc != "/login/2fa" {
		t.Fatalf("password step: %s", loc)
	}
	_, loc, _ := c.do("POST", "/login/2fa", url.Values{"code": {code}})
	return c, loc == "/"
}

// Several apps on one account: each signs in with a code of its own, once;
// adding and removing ask for password and code; a removed one is out.
func TestSeveralAuthenticatorApps(t *testing.T) {
	x := newFactorEnv(t)
	second := x.newSecret(t)
	if second == x.app1 {
		t.Fatal("the new app got the same key")
	}
	// Setting up another one leaves the first in use.
	if _, ok := x.signIn(t, x.code(x.app1)); !ok {
		t.Fatal("the first app does not work during the set-up")
	}
	if _, ok := x.signIn(t, x.code(second)); ok {
		t.Fatal("an app that was never confirmed signs in")
	}
	add := func(pw, code string) string {
		_, loc, body := x.ana.do("POST", "/account/2fa/app", url.Values{"name": {"Work phone"}, "setup": {x.setup}, "new_code": {server.TOTPCodeForTest(second, x.at())}, "password": {pw}, "code": {code}})
		return loc + body
	}
	x.now.Add(60)
	for what, loc := range map[string]string{
		"without a password": add("", server.TOTPCodeForTest(x.app1, x.at())),
		"wrong password":     add("nope-nope-1", server.TOTPCodeForTest(x.app1, x.at())),
		"without a code":     add(x.pw, ""),
		"its own code":       add(x.pw, server.TOTPCodeForTest(second, x.at())),
	} {
		if strings.Contains(loc, "msg=") || !strings.Contains(loc, second+".") || len(x.factors(t)) != 1 {
			t.Errorf("%s: added, or the page lost the key", what)
		}
	}
	x.now.Add(3600) // the failures above are forgotten
	second = x.newSecret(t)
	if loc := add(x.pw, x.code(x.app1)); !strings.Contains(loc, "msg=") {
		t.Fatalf("add: %s", loc)
	}
	have := x.factors(t)
	if len(have) != 2 || have["Work phone"] == "" {
		t.Fatalf("apps %v", have)
	}
	thief, ok := x.signIn(t, x.code(second))
	if !ok {
		t.Fatal("the second app does not sign in")
	}
	if _, ok := x.signIn(t, server.TOTPCodeForTest(second, x.at())); ok {
		t.Error("a code signs in twice")
	}
	if _, ok := x.signIn(t, server.TOTPCodeForTest(x.app1, x.at())); !ok {
		t.Error("the code of one app used up that of the other")
	}
	// Remove one: only with both, and its sessions end.
	remove := func(id string, v url.Values) string { return x.post(t, "/account/2fa/factors/"+id+"/remove", v) }
	if loc := remove(have["Work phone"], url.Values{"password": {x.pw}}); !strings.Contains(loc, "err=") {
		t.Errorf("removed without a code: %s", loc)
	}
	if loc := remove(have["Work phone"], url.Values{"password": {x.pw}, "code": {x.code(x.app1)}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("remove: %s", loc)
	}
	if _, loc, _ := thief.do("GET", "/account", nil); !strings.HasPrefix(loc, "/login") {
		t.Error("the session of the removed app goes on")
	}
	if _, ok := x.signIn(t, x.code(second)); ok {
		t.Error("the removed app still signs in")
	}
	for _, id := range x.factors(t) {
		if loc := remove(id, url.Values{"password": {x.pw}, "code": {x.code(x.app1)}}); !strings.Contains(loc, "last authenticator app") {
			t.Errorf("last app: %s", loc)
		}
	}
	// Rename and somebody else's factor.
	for _, id := range x.factors(t) {
		if loc := x.post(t, "/account/2fa/factors/"+id+"/rename", url.Values{"name": {"  My   phone "}}); !strings.Contains(loc, "msg=") || x.factors(t)["My phone"] != id {
			t.Errorf("rename: %s", loc)
		}
		other := newClient(t, x.env)
		other.login("admin", "admin-pass-123")
		if _, loc, _ := other.do("POST", "/account/2fa/factors/"+id+"/rename", url.Values{"name": {"x"}}); !strings.Contains(loc, "err=") {
			t.Errorf("another user renamed it: %s", loc)
		}
	}
	// At most five.
	for i := range 5 {
		s := x.newSecret(t)
		code := x.code(x.app1)
		loc := x.post(t, "/account/2fa/app", url.Values{"name": {fmt.Sprint("p", i)}, "setup": {x.setup}, "new_code": {server.TOTPCodeForTest(s, x.at())}, "password": {x.pw}, "code": {code}})
		if ok := strings.Contains(loc, "msg="); ok != (i < 4) {
			t.Errorf("app %d: %s", i+2, loc)
		}
	}
}

// A right password does not start a new series of guesses at the code.
func TestFactorChangeGuessing(t *testing.T) {
	x := newFactorEnv(t)
	id := x.factors(t)["Authenticator app"]
	blocked := false
	for i := range 30 {
		loc := x.post(t, "/account/2fa/factors/"+id+"/remove", url.Values{"password": {x.pw}, "code": {fmt.Sprintf("%06d", i)}})
		if strings.Contains(loc, "Too many") {
			blocked = true
			break
		}
	}
	if !blocked {
		t.Error("30 guesses with the right password, never slowed down")
	}
}

func TestSecurityKeys(t *testing.T) {
	x := newFactorEnv(t)
	hdr := map[string]string{"Origin": "https://" + keyHost}
	at := func(c *client, path string, v url.Values) (int, string, string) {
		return doHost(t, c, "POST", path, keyHost, hdr, v)
	}
	if code, _, _ := x.ana.do("POST", "/account/2fa/key/start", nil); code == 200 {
		t.Error("a key is offered for an IP address")
	}
	type options struct {
		Challenge string `json:"challenge"`
		RPID      string `json:"rp_id"`
		Allow     []struct {
			ID string `json:"id"`
		} `json:"allow"`
	}
	start := func(c *client, path string) (o options, ch string) {
		t.Helper()
		code, loc, body := at(c, path, url.Values{})
		if code != 200 || json.Unmarshal([]byte(body), &o) != nil || o.RPID != keyHost {
			t.Fatalf("%s: %d %s %s", path, code, loc, body)
		}
		return o, o.Challenge
	}
	key := webauthntest.New(webauthn.AlgES256)
	// Signed in at the name of the console: cookies and keys belong to a host.
	named := newClient(t, x.env)
	at(named, "/login", url.Values{"username": {"ana"}, "password": {x.pw}})
	if _, loc, _ := at(named, "/login/2fa", url.Values{"code": {x.code(x.app1)}}); loc != "/" {
		t.Fatalf("sign in: %s", loc)
	}
	js := func(v any) string { b, _ := json.Marshal(v); return string(b) }
	register := func(k *webauthntest.Key, origin string, v url.Values) string {
		_, ch := start(named, "/account/2fa/key/start")
		v.Set("registration", js(k.Register(keyHost, origin, ch)))
		v.Set("name", "YubiKey")
		_, loc, _ := at(named, "/account/2fa/key", v)
		return loc + " " + unflash(loc)
	}
	if loc := register(key, "https://"+keyHost, url.Values{"password": {x.pw}}); !strings.Contains(loc, "err=") {
		t.Errorf("registered without a code: %s", loc)
	}
	if loc := register(key, "https://evil.example", url.Values{"password": {x.pw}, "code": {x.code(x.app1)}}); !strings.Contains(loc, "err=") {
		t.Errorf("registered from another site: %s", loc)
	}
	x.now.Add(3600)
	if loc := register(key, "https://"+keyHost, url.Values{"password": {x.pw}, "code": {x.code(x.app1)}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("register: %s", loc)
	}
	if loc := register(key, "https://"+keyHost, url.Values{"password": {x.pw}, "code": {x.code(x.app1)}}); !strings.Contains(loc, "already") {
		t.Errorf("registered twice: %s", loc)
	}

	half := func() *client {
		c := newClient(t, x.env)
		if _, loc, _ := at(c, "/login", url.Values{"username": {"ana"}, "password": {x.pw}}); loc != "/login/2fa" {
			t.Fatalf("password step: %s", loc)
		}
		return c
	}
	if code, _, _ := at(newClient(t, x.env), "/login/2fa/key/start", url.Values{}); code != 401 {
		t.Errorf("a challenge without the password: %d", code)
	}
	c := half()
	if _, _, page := doHost(t, c, "GET", "/login/2fa", keyHost, nil, nil); !strings.Contains(page, "data-key-login") {
		t.Error("the sign-in does not offer the key")
	}
	byIP := newClient(t, x.env)
	byIP.do("POST", "/login", url.Values{"username": {"ana"}, "password": {x.pw}})
	if code, _, page := byIP.do("GET", "/login/2fa", nil); code != 200 || strings.Contains(page, "data-key-login") {
		t.Error("the sign-in offers the key at another address")
	}
	o, ch := start(c, "/login/2fa/key/start")
	if len(o.Allow) != 1 {
		t.Fatalf("keys offered: %+v", o)
	}
	answer := js(key.SignIn(keyHost, "https://"+keyHost, ch))
	if _, loc, _ := at(half(), "/login/2fa", url.Values{"assertion": {answer}}); loc == "/" {
		t.Error("an answer works for another sign-in")
	}
	if _, loc, _ := at(c, "/login/2fa", url.Values{"assertion": {answer}}); loc != "/" {
		t.Fatalf("sign-in with the key: %s", loc)
	}
	c = half()
	if _, loc, _ := at(c, "/login/2fa", url.Values{"assertion": {answer}}); loc == "/" {
		t.Error("an old answer signs in again")
	}
	_, ch = start(c, "/login/2fa/key/start")
	if _, loc, _ := at(c, "/login/2fa", url.Values{"assertion": {js(key.SignIn(keyHost, "https://evil.example", ch))}}); loc == "/" {
		t.Error("an answer given to another site signs in")
	}
	_, ch = start(c, "/login/2fa/key/start")
	stranger := webauthntest.New(webauthn.AlgES256)
	stranger.ID = key.ID
	if _, loc, _ := at(c, "/login/2fa", url.Values{"assertion": {js(stranger.SignIn(keyHost, "https://"+keyHost, ch))}}); loc == "/" {
		t.Error("a key with the same ID and another private key signs in")
	}
	// Turning two-factor sign-in off removes everything.
	if err := x.store.DisableTwoFactor(x.ctx, x.uid); err != nil {
		t.Fatal(err)
	}
	if n := len(x.factors(t)); n != 0 {
		t.Errorf("%d factors left after turning it off", n)
	}
}

// The app in use before 0.83 goes on working, and users.totp_secret stays on
// an app that is in use.
func TestFactorColumnFollows(t *testing.T) {
	x := newFactorEnv(t)
	s := x.newSecret(t)
	code := x.code(x.app1)
	x.post(t, "/account/2fa/app", url.Values{"name": {"new"}, "setup": {x.setup}, "new_code": {server.TOTPCodeForTest(s, x.at())}, "password": {x.pw}, "code": {code}})
	have := x.factors(t)
	if loc := x.post(t, "/account/2fa/factors/"+have["Authenticator app"]+"/remove", url.Values{"password": {x.pw}, "code": {x.code(s)}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("remove the first app: %s", loc)
	}
	if got, err := x.store.OldTOTPColumnForTest(x.ctx, x.uid); err != nil || got != s {
		t.Errorf("the old column does not hold the app in use (%v)", err)
	}
}

// A request that was under way when its session ended adds nothing.
func TestFactorNeedsLiveSession(t *testing.T) {
	x := newFactorEnv(t)
	for _, session := range []string{"none", "0123456789abcdef"} {
		if err := x.store.AddAppForTest(x.ctx, x.uid, session); err == nil || !strings.Contains(err.Error(), "session has ended") {
			t.Errorf("added without a session: %v", err)
		}
	}
	if n := len(x.factors(t)); n != 1 {
		t.Errorf("%d apps", n)
	}
}

// A session sees only the keys it asked for, and they work for it alone: a
// thief who opened the page first does not know the app the owner adds (M1).
func TestSetupKeyIsNotShared(t *testing.T) {
	x := newFactorEnv(t)
	first := x.newSecret(t)
	seen := x.setup
	if second := x.newSecret(t); second == first {
		t.Error("the page shows the same key twice")
	}
	thief, ok := x.signIn(t, x.code(x.app1))
	if !ok {
		t.Fatal("sign in")
	}
	x.now.Add(60)
	v := url.Values{"name": {"thief"}, "setup": {seen}, "new_code": {server.TOTPCodeForTest(first, x.at())}, "password": {x.pw}, "code": {server.TOTPCodeForTest(x.app1, x.at())}}
	if _, loc, _ := thief.do("POST", "/account/2fa/app", v); !strings.Contains(unflash(loc), "start again") {
		t.Errorf("the key of one session was accepted in another: %s", unflash(loc))
	}
	x.newSecret(t)
	x.now.Add(16 * 60)
	if loc := x.post(t, "/account/2fa/app", url.Values{"setup": {x.setup}}); !strings.Contains(loc, "start again") {
		t.Errorf("an old key was accepted: %s", loc)
	}
	if n := len(x.factors(t)); n != 1 {
		t.Errorf("%d apps", n)
	}
}

// The right password forgives no wrong codes on any page (M2), and neither
// recovery codes nor turning two-factor sign-in off go with a code alone (M4).
func TestCodeAloneIsNotEnough(t *testing.T) {
	x := newFactorEnv(t)
	for _, p := range []string{"/account/2fa/codes", "/account/2fa/disable"} {
		if loc := x.post(t, p, url.Values{"code": {x.code(x.app1)}}); !strings.Contains(loc, "password is wrong") {
			t.Errorf("%s without the password: %s", p, loc)
		}
	}
	x.now.Add(3600)
	id := x.factors(t)["Authenticator app"]
	for i := range 30 {
		loc := x.post(t, "/account/2fa/factors/"+id+"/remove", url.Values{"password": {x.pw}, "code": {fmt.Sprintf("%06d", i)}})
		if strings.Contains(loc, "Too many") {
			return
		}
		x.post(t, "/account/2fa/enable", url.Values{"password": {x.pw}, "code": {"000000"}})
		x.post(t, "/account/password", url.Values{"current": {x.pw}, "password": {"a-new-pass-1"}, "password2": {"a-new-pass-2"}})
	}
	t.Error("the right password on another page starts the guesses at the code anew")
}

// A console that went back to an older version and forward again: what was
// changed there in the columns of users counts (M3).
func TestFactorsAfterDowngrade(t *testing.T) {
	x := newFactorEnv(t)
	exec := func(sql string, args ...any) {
		t.Helper()
		if err := x.store.ExecForTest(x.ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	again := func() {
		t.Helper()
		if err := x.store.ReconcileFactorsForTest(x.ctx); err != nil {
			t.Fatal(err)
		}
	}
	again()
	if len(x.factors(t)) != 1 {
		t.Fatal("a normal start changed the factors")
	}
	// Another phone was set up there; the lost one must stay out.
	other := "JBSWY3DPEHPK3PXPJBSWY3DPEHPK3PXP"
	exec(`UPDATE users SET totp_secret=$2, totp_last_step=0 WHERE id=$1`, x.uid, x.store.SealTOTPForTest(other))
	again()
	if _, ok := x.signIn(t, x.code(x.app1)); ok {
		t.Error("the lost phone works again")
	}
	if _, ok := x.signIn(t, x.code(other)); !ok {
		t.Error("the phone set up in the older version does not work")
	}
	// Turned off there.
	exec(`UPDATE users SET totp_enabled=false, totp_secret='' WHERE id=$1`, x.uid)
	again()
	var n int
	if err := x.store.CountFactorsForTest(x.ctx, x.uid, &n); err != nil || n != 0 {
		t.Errorf("%d factors left (%v)", n, err)
	}
}
