package m365

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestExtraRights(t *testing.T) {
	// What the guide (doc_m365.html) tells people to grant.
	guide := []string{"User.Read.All", "Mail.Read", "Files.Read.All", "Calendars.Read", "Contacts.Read", "Sites.Read.All"}
	if x := ExtraRights(append(slices.Clone(guide), "Mail.ReadBasic.All", "Directory.Read.All", "Calendars.ReadBasic.All", "MailboxSettings.Read")); len(x) != 0 {
		t.Errorf("reading permissions named: %v", x)
	}
	bad := []string{"Calendars.ReadWrite", "Contacts.ReadWrite", "Directory.ReadWrite.All", "Files.ReadWrite.All", "Mail.ReadWrite", "Mail.Send",
		"RoleManagement.ReadWrite.Directory", "Sites.FullControl.All", "Sites.Manage.All", "Sites.Selected", "User.DeleteRestore.All", "full_access_as_app"}
	if x := ExtraRights(append(append(slices.Clone(guide), bad...), "Mail.Send")); !slices.Equal(x, bad) {
		t.Errorf("got %v", x)
	}
}

// fakeLogin gives tokens with claims by scope ("-": refuses, "hang": no answer).
func fakeLogin(t *testing.T, claims map[string]string, root string) *Client {
	t.Helper()
	stop := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/sites/root") {
			if root == "" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"webUrl": root})
			return
		}
		_ = r.ParseForm()
		c, ok := claims[r.Form.Get("scope")]
		switch {
		case !ok: // no permission there: a token without any
			c = `{}`
		case c == "hang":
			<-stop
			return
		case c == "-":
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_resource", "error_description": "AADSTS500011"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "e30." + base64.RawURLEncoding.EncodeToString([]byte(c)) + ".sig", "expires_in": 3600})
	}))
	l, g, d := LoginURL, GraphURL, rightsTimeout
	LoginURL, GraphURL, rightsTimeout = srv.URL, srv.URL+"/v1.0", 400*time.Millisecond
	t.Cleanup(func() { close(stop); srv.Close(); LoginURL, GraphURL, rightsTimeout = l, g, d })
	return NewClient(Credentials{Tenant: "t", Client: "c", Secret: "s"})
}

func TestRightsOfEveryAPI(t *testing.T) {
	const graph, host = "https://graph.microsoft.com/.default", "https://contoso.sharepoint.com"
	const plain = `{"roles":["Mail.Read","User.Read.All"],"wids":["0997a1d0-0d1d-4acb-b408-d5ca73121e90"]}`
	for what, c := range map[string]struct {
		claims         map[string]string
		root           string
		extra, unasked string
	}{
		"nothing granted elsewhere": {map[string]string{graph: plain}, host, "", ""},
		"read only elsewhere":       {map[string]string{graph: plain, exchangeScope: `{"roles":["ReportingWebService.Read.All"]}`, host + "/.default": `{"roles":["Sites.Read.All"]}`}, host, "", ""},
		"refused":                   {map[string]string{graph: plain, exchangeScope: "-", host + "/.default": "-"}, host, "", "Office 365 Exchange Online,SharePoint"},
		"no answer":                 {map[string]string{graph: plain, exchangeScope: "hang"}, host, "", "Office 365 Exchange Online"},
		"Exchange": {map[string]string{graph: plain, exchangeScope: `{"roles":["full_access_as_app","IMAP.AccessAsApp","Exchange.ManageAsApp"]}`}, host,
			"Office 365 Exchange Online: Exchange.ManageAsApp,Office 365 Exchange Online: IMAP.AccessAsApp,Office 365 Exchange Online: full_access_as_app", ""},
		"SharePoint":                  {map[string]string{graph: plain, host + "/.default": `{"roles":["Sites.FullControl.All"]}`}, host, "SharePoint: Sites.FullControl.All", ""},
		"SharePoint, host not told":   {map[string]string{graph: plain, sharePointIDScope: `{"roles":["Sites.ReadWrite.All"]}`}, "", "SharePoint: Sites.ReadWrite.All", ""},
		"a host that is no host":      {map[string]string{graph: plain, sharePointIDScope: `{"roles":["Sites.Manage.All"]}`}, "https://a b/x", "SharePoint: Sites.Manage.All", ""},
		"directory roles":             {map[string]string{graph: `{"roles":["Mail.Read"],"wids":["29232CDF-9323-42fd-ade2-1d097af3e4de","f2ef992c-3afb-46b9-b7cf-a126ee74c451","11111111-2222-3333-4444-555555555555"]}`}, host, "Directory role: 11111111-2222-3333-4444-555555555555,Directory role: Exchange Administrator", ""},
		"a Graph token without roles": {map[string]string{graph: `{}`, exchangeScope: `{"roles":["Mail.Send"]}`}, host, "Office 365 Exchange Online: Mail.Send", ""},
	} {
		t.Run(what, func(t *testing.T) {
			start := time.Now()
			r, err := fakeLogin(t, c.claims, c.root).Rights(context.Background())
			if err != nil || strings.Join(r.Extra, ",") != c.extra || strings.Join(r.Unasked, ",") != c.unasked {
				t.Errorf("%v\nextra   %v\nunasked %v", err, r.Extra, r.Unasked)
			}
			if d := time.Since(start); d > 5*time.Second {
				t.Errorf("took %v", d)
			}
		})
	}
	if _, err := fakeLogin(t, map[string]string{graph: "-"}, host).Rights(context.Background()); err == nil {
		t.Error("no sign-in and no error")
	}
}
