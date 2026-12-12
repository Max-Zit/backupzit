package server_test

import (
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/server"
)

const testIdPMetadata = `<EntityDescriptor xmlns="urn:oasis:names:tc:SAML:2.0:metadata" entityID="https://idp.example.com/saml">
 <IDPSSODescriptor protocolSupportEnumeration="urn:oasis:names:tc:SAML:2.0:protocol">
  <SingleSignOnService Binding="urn:oasis:names:tc:SAML:2.0:bindings:HTTP-Redirect" Location="https://idp.example.com/sso"/>
 </IDPSSODescriptor>
</EntityDescriptor>`

// S28: the SAML entity ID and reply address come from the console address
// stored with the settings, not from the Host header of each request. A
// set-up from before keeps working: the first accepted sign-in stores its
// address.
func TestSAMLAddressNotFromHostHeader(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	noRedirect := *e.ts.Client()
	noRedirect.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	get := func(p, host string) (int, string, string) {
		req, _ := http.NewRequest("GET", e.ts.URL+p, nil)
		req.Host = host
		resp, err := noRedirect.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, resp.Header.Get("Location"), string(b)
	}
	here := strings.TrimSuffix(e.ts.URL, "/")
	u, _ := url.Parse(here)

	// An existing set-up (no stored address) behaves as before ...
	if err := e.store.SetSetting(ctx, "sso", server.SSOSettings{Protocol: "saml", MetadataXML: testIdPMetadata, DefaultRole: "viewer"}); err != nil {
		t.Fatal(err)
	}
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	// Saving it again (e.g. another group) with the address left empty
	// keeps it unset, so an address the identity provider does not know
	// is never stored.
	if _, loc, _ := admin.do("POST", "/settings/sso", url.Values{"reauth_password": {"admin-pass-123"}, "protocol": {"saml"},
		"metadata_xml": {testIdPMetadata}, "default_role": {"viewer"}, "admin_group": {"bz-admins"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("save: %s", loc)
	}
	var c server.SSOSettings
	_ = e.store.GetSetting(ctx, "sso", &c)
	if c.SPBaseURL != "" || c.AdminGroup != "bz-admins" || c.SPCert == "" {
		t.Fatalf("existing set-up after a save: %q %q", c.SPBaseURL, c.AdminGroup)
	}
	if _, _, body := get("/login/sso/metadata", u.Host); !strings.Contains(body, here+"/login/sso/acs") {
		t.Fatalf("metadata of an existing set-up: %s", body)
	}
	// An accepted sign-in under an address the console does not know as
	// its own (a forged Host header) stores nothing (0.75 review S6) ...
	e.srv.LearnSAMLBase(ctx, "https://evil.example")
	_ = e.store.GetSetting(ctx, "sso", &c)
	if c.SPBaseURL != "" {
		t.Fatalf("an unknown address was learned: %q", c.SPBaseURL)
	}
	// ... the first one under the console's own address (here the one the
	// administrator opened it with) stores it, once.
	admin.do("GET", "/", nil)
	e.srv.LearnSAMLBase(ctx, here)
	e.srv.LearnSAMLBase(ctx, "https://evil.example")
	_ = e.store.GetSetting(ctx, "sso", &c)
	if c.SPBaseURL != here {
		t.Fatalf("learned address %q, want %q", c.SPBaseURL, here)
	}

	// From now on another Host header changes nothing.
	if _, _, body := get("/login/sso/metadata", "evil.example"); strings.Contains(body, "evil.example") || !strings.Contains(body, here+"/login/sso/acs") {
		t.Errorf("metadata follows the Host header: %s", body)
	}
	if _, _, body := admin.do("GET", "/settings/sso", nil); !strings.Contains(body, here+"/login/sso/acs") || !strings.Contains(body, `value="`+here+`"`) {
		t.Error("settings page does not show the stored address")
	}
	// A sign-in started under another name continues under the stored one.
	if code, loc, _ := get("/login/sso", "other-name.example"); code != http.StatusSeeOther || loc != here+"/login/sso" {
		t.Errorf("start under another name: %d %q", code, loc)
	}

	// The address entered on the settings page is stored; a bad one refused.
	if _, loc, _ := admin.do("POST", "/settings/sso", url.Values{"reauth_password": {"admin-pass-123"}, "protocol": {"saml"},
		"metadata_xml": {testIdPMetadata}, "default_role": {"viewer"}, "sp_base_url": {"https://backup.example.com:8443/"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("save with address: %s", loc)
	}
	_ = e.store.GetSetting(ctx, "sso", &c)
	if c.SPBaseURL != "https://backup.example.com:8443" {
		t.Errorf("stored address %q", c.SPBaseURL)
	}
	if _, loc, _ := admin.do("POST", "/settings/sso", url.Values{"reauth_password": {"admin-pass-123"}, "protocol": {"saml"},
		"metadata_xml": {testIdPMetadata}, "default_role": {"viewer"}, "sp_base_url": {"https://backup.example.com/x?y"}}); !strings.Contains(loc, "err=") {
		t.Errorf("address with a path accepted: %s", loc)
	}

	// A new SAML set-up stores the address of the settings page.
	if err := e.store.SetSetting(ctx, "sso", server.SSOSettings{}); err != nil {
		t.Fatal(err)
	}
	if _, loc, _ := admin.do("POST", "/settings/sso", url.Values{"reauth_password": {"admin-pass-123"}, "protocol": {"saml"},
		"metadata_xml": {testIdPMetadata}, "default_role": {"viewer"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("new set-up: %s", loc)
	}
	_ = e.store.GetSetting(ctx, "sso", &c)
	if c.SPBaseURL != here {
		t.Errorf("new set-up stored %q, want %q", c.SPBaseURL, here)
	}
}
