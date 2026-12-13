package server_test

import (
	"net/url"
	"regexp"
	"strings"
	"testing"
)

// TestSettingsShowOnlyChosen (#176): single sign-on, certificate and LDAP
// mark the fields of each option, so the page shows only the chosen one;
// the hidden fields are not disabled and still sent, so saving with
// single sign-on off keeps the OpenID Connect settings.
func TestSettingsShowOnlyChosen(t *testing.T) {
	e := setup(t)
	idp := newFakeOIDC(t, "bz-admins")
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")

	marks := map[string][]string{
		"/settings/sso":         {`data-showfor="protocol=oidc"`, `data-showfor="protocol=saml"`, `data-showfor="protocol=oidc saml"`},
		"/settings/certificate": {`data-showfor="mode=upload"`, `data-showfor="mode=acme"`, `data-showfor="mode=upload acme"`, `data-showfor="challenge=cloudflare"`},
		"/settings/ldap":        {`data-showfor="enabled=on"`},
	}
	disabled := regexp.MustCompile(`<(input|select|textarea)[^>]*\sdisabled[\s>]`)
	for page, want := range marks {
		_, _, body := admin.do("GET", page, nil)
		for _, w := range want {
			if !strings.Contains(body, w) {
				t.Errorf("%s: %s missing", page, w)
			}
		}
		if m := disabled.FindString(body); m != "" {
			t.Errorf("%s: a field is disabled and would not be sent: %s", page, m)
		}
	}

	oidc := url.Values{
		"reauth_password": {"admin-pass-123"}, "protocol": {"oidc"}, "issuer": {idp.ts.URL}, "client_id": {"console"}, "client_secret": {"s3cret"},
		"scopes": {"offline_access"}, "ca_cert": {idp.caPEM()}, "admin_group": {"bz-admins"}, "label": {"Company sign-in"},
	}
	if _, loc, body := admin.do("POST", "/settings/sso", oidc); !strings.Contains(loc, "/settings/sso") || strings.Contains(unflash(loc), "rror") {
		t.Fatalf("save OIDC: %s %.300s", loc, body)
	}
	// The browser sends the hidden fields as they are; the secret field
	// is empty as always.
	off := url.Values{}
	for k, v := range oidc {
		off[k] = v
	}
	off.Set("protocol", "")
	off.Set("client_secret", "")
	if _, loc, _ := admin.do("POST", "/settings/sso", off); !strings.Contains(unflash(loc), "Single sign-on settings saved") {
		t.Fatalf("save with single sign-on off: %s", unflash(loc))
	}
	_, _, body := admin.do("GET", "/settings/sso", nil)
	for _, want := range []string{`name="protocol" value="" checked`, `value="` + idp.ts.URL + `"`, `value="console"`, `value="Company sign-in"`, `value="bz-admins"`, "stored — leave empty to keep it"} {
		if !strings.Contains(body, want) {
			t.Errorf("after saving with single sign-on off, %q is gone", want)
		}
	}
	// Back on without typing the secret again: it was kept.
	on := url.Values{}
	for k, v := range off {
		on[k] = v
	}
	on.Set("protocol", "oidc")
	if _, loc, _ := admin.do("POST", "/settings/sso", on); !strings.Contains(unflash(loc), "Single sign-on settings saved") {
		t.Errorf("switching back on lost the stored settings: %s", unflash(loc))
	}
}
