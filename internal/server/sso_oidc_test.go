package server_test

import (
	"cmp"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"

	"github.com/max-zit/backupzit/internal/server"
)

// fakeOIDC is a minimal OpenID Connect provider in the style of Authelia:
// it offers the "groups" scope and puts the groups only into the userinfo
// response, not into the ID token.
type fakeOIDC struct {
	ts     *httptest.Server
	key    *rsa.PrivateKey
	mu     sync.Mutex
	down   bool // userinfo answers 503
	nonce  string
	groups []string
	sub    string // "" = u-123
	name   string // "" = alice
	email  string // "" = alice@example.com
	authAt any    // auth_time, nil = not sent
	aud    string // "" = console
	// onToken runs while the console waits for the token.
	onToken func()
}

func newFakeOIDC(t *testing.T, groups ...string) *fakeOIDC {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeOIDC{key: key, groups: groups}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		u := f.ts.URL
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer": u, "authorization_endpoint": u + "/authorize", "token_endpoint": u + "/token",
			"userinfo_endpoint": u + "/userinfo", "jwks_uri": u + "/jwks",
			"claims_parameter_supported": true, "scopes_supported": []string{"openid", "profile", "email", "groups", "offline_access"},
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	mux.HandleFunc("GET /jwks", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "k1", Algorithm: "RS256", Use: "sig"}}})
	})
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		nonce, aud, sub, name, email, authAt := f.nonce, cmp.Or(f.aud, "console"), cmp.Or(f.sub, "u-123"), cmp.Or(f.name, "alice"), cmp.Or(f.email, "alice@example.com"), f.authAt
		during := f.onToken
		f.mu.Unlock()
		if during != nil {
			during()
		}
		signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key}, (&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", "k1"))
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		m := map[string]any{"iss": f.ts.URL, "sub": sub, "aud": aud, "exp": time.Now().Add(time.Hour).Unix(),
			"iat": time.Now().Unix(), "nonce": nonce, "preferred_username": name, "email": email}
		if authAt != nil {
			m["auth_time"] = authAt
		}
		claims, _ := json.Marshal(m)
		jws, err := signer.Sign(claims)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		idt, _ := jws.CompactSerialize()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "at-1", "token_type": "Bearer", "expires_in": 3600, "id_token": idt})
	})
	mux.HandleFunc("GET /userinfo", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		down := f.down
		f.mu.Unlock()
		if down {
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		if r.Header.Get("Authorization") != "Bearer at-1" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		f.mu.Lock()
		sub := cmp.Or(f.sub, "u-123")
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"sub": sub, "groups": f.groups})
	})
	f.ts = httptest.NewTLSServer(mux)
	t.Cleanup(f.ts.Close)
	return f
}

func (f *fakeOIDC) caPEM() string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: f.ts.Certificate().Raw}))
}

// TestOIDCGroupsFromUserInfo: the console requests the groups scope the
// provider offers and reads the groups from userinfo when the ID token has
// none (issue #30, Authelia).
func TestOIDCGroupsFromUserInfo(t *testing.T) {
	e := setup(t)
	idp := newFakeOIDC(t, "bz-admins", "staff")
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	_, loc, body := admin.do("POST", "/settings/sso", url.Values{
		"reauth_password": {"admin-pass-123"}, "protocol": {"oidc"}, "issuer": {idp.ts.URL}, "client_id": {"console"}, "client_secret": {"s3cret"},
		"scopes": {"offline_access"}, "ca_cert": {idp.caPEM()}, "admin_group": {"bz-admins"}, "default_role": {""},
	})
	if !strings.HasPrefix(loc, "/settings/sso") {
		t.Fatalf("save SSO settings: %s %.300s", loc, body)
	}

	user := newClient(t, e)
	status, auth, _ := user.do("GET", "/login/sso", nil)
	if status != http.StatusSeeOther {
		t.Fatalf("start: %d", status)
	}
	au, err := url.Parse(auth)
	if err != nil {
		t.Fatal(err)
	}
	q := au.Query()
	scopes := strings.Fields(q.Get("scope"))
	for _, want := range []string{"openid", "profile", "email", "groups", "offline_access"} {
		found := false
		for _, s := range scopes {
			found = found || s == want
		}
		if !found {
			t.Errorf("scope %q not requested: %v", want, scopes)
		}
	}
	idp.mu.Lock()
	idp.nonce = q.Get("nonce")
	idp.mu.Unlock()

	status, loc, body = user.do("GET", "/login/sso/callback?code=c1&state="+url.QueryEscape(q.Get("state")), nil)
	if ssoLanding(t, status, loc, body) != "/" {
		t.Fatalf("callback did not sign in: %q %.400s", loc, body)
	}
	// alice got the administrator role from her userinfo groups.
	if status, _, _ := user.do("GET", "/settings/sso", nil); status != http.StatusOK {
		t.Errorf("alice is not an administrator: settings page %d", status)
	}
}

// Without a matching group and without a default role, sign-in is refused.
func TestOIDCNoGroupRefused(t *testing.T) {
	e := setup(t)
	idp := newFakeOIDC(t, "other")
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	admin.do("POST", "/settings/sso", url.Values{
		"reauth_password": {"admin-pass-123"}, "protocol": {"oidc"}, "issuer": {idp.ts.URL}, "client_id": {"console"}, "client_secret": {"s3cret"},
		"ca_cert": {idp.caPEM()}, "admin_group": {"bz-admins"},
	})
	user := newClient(t, e)
	_, auth, _ := user.do("GET", "/login/sso", nil)
	au, _ := url.Parse(auth)
	idp.mu.Lock()
	idp.nonce = au.Query().Get("nonce")
	idp.mu.Unlock()
	status, loc, body := user.do("GET", "/login/sso/callback?code=c1&state="+url.QueryEscape(au.Query().Get("state")), nil)
	if status != http.StatusUnauthorized || loc == "/" || !strings.Contains(body, "not in any BackupZit group") {
		t.Fatalf("sign-in without a group: %d %q %.300s", status, loc, body)
	}
}

// A provider that does not answer for a moment takes nobody's role away: the
// sign-in fails, and the user stays what they were.
func TestOIDCUserInfoDown(t *testing.T) {
	e := setup(t)
	idp := newFakeOIDC(t, "bz-admins")
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	admin.do("POST", "/settings/sso", url.Values{
		"reauth_password": {"admin-pass-123"}, "protocol": {"oidc"}, "issuer": {idp.ts.URL}, "client_id": {"console"}, "client_secret": {"s3cret"},
		"ca_cert": {idp.caPEM()}, "admin_group": {"bz-admins"}, "default_role": {"viewer"},
	})
	signIn := func(code string) (int, string) {
		user := newClient(t, e)
		_, auth, _ := user.do("GET", "/login/sso", nil)
		au, _ := url.Parse(auth)
		idp.mu.Lock()
		idp.nonce = au.Query().Get("nonce")
		idp.mu.Unlock()
		status, _, body := user.do("GET", "/login/sso/callback?code="+code+"&state="+url.QueryEscape(au.Query().Get("state")), nil)
		return status, body
	}
	role := func() (r string) {
		if err := e.pool.QueryRow(e.ctx, `SELECT role FROM users WHERE username='alice'`).Scan(&r); err != nil {
			t.Fatal(err)
		}
		return r
	}
	if s, body := signIn("c1"); s == http.StatusUnauthorized || role() != "admin" {
		t.Fatalf("first sign-in: %d %.300s", s, body)
	}
	idp.mu.Lock()
	idp.down = true
	idp.mu.Unlock()
	if s, body := signIn("c2"); s != http.StatusUnauthorized || !strings.Contains(body, "did not answer") || role() != "admin" {
		t.Errorf("provider down: %d, role %s: %.300s", s, role(), body)
	}
}

// A provider that is exchanged or turned off while it answers signs nobody in.
func TestOIDCProviderChangedDuringSignIn(t *testing.T) {
	e := setup(t)
	idp := newFakeOIDC(t, "bz-admins")
	set := server.SSOSettings{Protocol: "oidc", Issuer: idp.ts.URL, ClientID: "console", ClientSecret: "s3cret", CACert: idp.caPEM(), AdminGroup: "bz-admins"}
	save := func(c server.SSOSettings) {
		if err := e.store.SaveSSO(e.ctx, c); err != nil {
			t.Error(err)
		}
	}
	other := set
	other.Issuer = "https://other.example"
	for name, to := range map[string]server.SSOSettings{"another": other, "off": {}} {
		save(set)
		idp.mu.Lock()
		idp.onToken = func() { save(to) }
		idp.mu.Unlock()
		c := newClient(t, e)
		if _, status, _, body := idp.visit(t, c, "/login/sso"); status != http.StatusUnauthorized || !strings.Contains(body, "changed during the sign-in") {
			t.Errorf("%s: %d %.300s", name, status, body)
		}
		if n := e.count(t, `SELECT count(*) FROM sessions s JOIN users u ON u.id=s.user_id WHERE u.source='sso'`); n != 0 {
			t.Errorf("%s: %d sessions", name, n)
		}
	}
	save(set)
	idp.mu.Lock()
	idp.onToken = nil
	idp.mu.Unlock()
	if _, status, loc, body := idp.visit(t, newClient(t, e), "/login/sso"); ssoLanding(t, status, loc, body) != "/" {
		t.Errorf("unchanged: %d %.300s", status, body)
	}
}

// visit starts a sign-in at start ("/login/sso..." or "/account/confirm...")
// and brings the provider's answer back. It returns the address the console
// sent the browser to and the answer to the callback.
func (f *fakeOIDC) visit(t *testing.T, c *client, start string) (auth *url.URL, status int, loc, body string) {
	t.Helper()
	_, to, _ := c.do("GET", start, nil)
	auth, err := url.Parse(to)
	if err != nil || !strings.HasPrefix(to, f.ts.URL+"/authorize") {
		t.Fatalf("%s does not go to the provider: %q %v", start, to, err)
	}
	f.mu.Lock()
	f.nonce = auth.Query().Get("nonce")
	f.mu.Unlock()
	status, loc, body = c.do("GET", "/login/sso/callback?code=c1&state="+url.QueryEscape(auth.Query().Get("state")), nil)
	return auth, status, loc, body
}
