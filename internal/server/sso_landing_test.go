package server_test

import (
	"html"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
)

var refreshTo = regexp.MustCompile(`<meta http-equiv="refresh" content="0;url=([^"]+)">`)

// ssoLanding is the page a finished single sign-on opens ("" when the
// sign-in failed). It must not be a redirect (#201).
func ssoLanding(t *testing.T, status int, loc, body string) string {
	t.Helper()
	if loc != "" {
		t.Errorf("single sign-on ends with a redirect to %q: browsers leave the session cookie out of it", loc)
	}
	m := refreshTo.FindStringSubmatch(body)
	if status != http.StatusOK || m == nil {
		return ""
	}
	to := html.UnescapeString(m[1])
	// The template escapes unusual characters of an address in its own way.
	if !strings.ContainsAny(to, "\"<>") && !strings.Contains(html.UnescapeString(body), `<a class="btn" href="`+to+`"`) {
		t.Errorf("no link to %q for browsers without refresh", to)
	}
	return to
}

// #201: a browser leaves the SameSite=Strict session cookie out of a
// redirect chain that began at the identity provider. The sign-in therefore
// ends on a page of the console; the cookie stays Strict.
func TestSSOEndsOnConsolePage(t *testing.T) {
	e := setup(t)
	idp := newFakeOIDC(t, "bz-admins")
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	admin.do("POST", "/settings/sso", url.Values{"reauth_password": {"admin-pass-123"}, "protocol": {"oidc"}, "issuer": {idp.ts.URL}, "client_id": {"console"}, "client_secret": {"s3cret"},
		"ca_cert": {idp.caPEM()}, "admin_group": {"bz-admins"}})
	for _, c := range [][2]string{
		{"", "/"},
		{"/runs?status=failed&kind=backup", "/runs?status=failed&kind=backup"},
		{"/jobs?q=\"><script>x</script>", ""}, // wherever it leads, nothing may break out
		{"https://evil.example/", "/"},
		{"//evil.example/", "/"},
	} {
		user := newClient(t, e)
		_, auth, _ := user.do("GET", "/login/sso?"+url.Values{"next": {c[0]}}.Encode(), nil)
		au, err := url.Parse(auth)
		if err != nil {
			t.Fatal(err)
		}
		idp.mu.Lock()
		idp.nonce = au.Query().Get("nonce")
		idp.mu.Unlock()
		req, _ := http.NewRequest("GET", user.url+"/login/sso/callback?code=c1&state="+url.QueryEscape(au.Query().Get("state")), nil)
		resp, err := user.c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b := new(strings.Builder)
		buf := make([]byte, 1<<20)
		for {
			n, err := resp.Body.Read(buf)
			b.Write(buf[:n])
			if err != nil {
				break
			}
		}
		resp.Body.Close()
		to := ssoLanding(t, resp.StatusCode, resp.Header.Get("Location"), b.String())
		if to == "" || !strings.HasPrefix(to, "/") || strings.HasPrefix(to, "//") || c[1] != "" && to != c[1] {
			t.Errorf("next %q opens %q", c[0], to)
		}
		if strings.Contains(b.String(), "<script>x") {
			t.Errorf("next %q breaks out of the page", c[0])
		}
		if resp.Header.Get("Cache-Control") != "no-store" || resp.Header.Get("Referrer-Policy") != "no-referrer" {
			t.Errorf("headers: %v", resp.Header)
		}
		strict := false
		for _, ck := range resp.Cookies() {
			strict = strict || ck.SameSite == http.SameSiteStrictMode && ck.HttpOnly && ck.MaxAge > 0
		}
		if !strict {
			t.Error("the session cookie is not SameSite=Strict")
		}
		if status, _, _ := user.do("GET", "/settings/sso", nil); status != http.StatusOK {
			t.Errorf("not signed in: %d", status)
		}
	}
}

// ssoConfirmed is the page that the end of a confirmation offers ("" when it
// was refused). It must not be a redirect either, and does not open the page
// by itself: the form waits in another tab.
func ssoConfirmed(t *testing.T, status int, loc, body string) string {
	t.Helper()
	m := regexp.MustCompile(`<a class="btn" href="([^"]+)">`).FindStringSubmatch(body)
	if status != http.StatusOK || m == nil || !strings.Contains(body, "You can close this tab") {
		return ""
	}
	if loc != "" || refreshTo.MatchString(body) {
		t.Errorf("the page after a confirmation goes on by itself: %q", loc)
	}
	return html.UnescapeString(m[1])
}
