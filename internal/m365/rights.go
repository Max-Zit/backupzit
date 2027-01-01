package m365

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// A backup only reads. An app that was given more could be used by whoever
// takes over the agent or the console, who hold its secret, to change or
// delete data in the tenant: BackupZit refuses it for new jobs and warns about
// it on existing ones (0.88).

// The APIs an app can have permissions of that reach the data of a backup, as
// the Entra admin center names them. A token lists only those of its own API.
const (
	APIGraph      = "Microsoft Graph"
	APIExchange   = "Office 365 Exchange Online"
	APISharePoint = "SharePoint"
	// DirectoryRole stands in front of a role of the directory the app has.
	DirectoryRole = "Directory role"
)

// rightsTimeout bounds asking the APIs besides Graph, all together.
var rightsTimeout = 8 * time.Second

// Scopes of the other APIs. SharePoint is asked for by the host of the tenant,
// or by its fixed application ID when Graph does not tell the host.
const (
	exchangeScope     = "https://outlook.office365.com/.default"
	sharePointIDScope = "00000003-0000-0ff1-ce00-000000000000/.default"
)

// Rights are what an app may do in the tenant.
type Rights struct {
	Graph []string // its permissions of Microsoft Graph
	// Extra are those of every API that are not known to only read, as
	// "<API>: <permission>", and its directory roles.
	Extra []string
	// Unasked are the APIs that gave no answer: nothing is known about them.
	Unasked []string
}

// Rights asks what the app may do. An error means that the sign-in to Graph
// failed; another API that cannot be asked is only named in Unasked.
func (c *Client) Rights(ctx context.Context) (Rights, error) {
	var r Rights
	tok, err := c.accessToken(ctx)
	if err != nil {
		return r, err
	}
	var mu sync.Mutex
	look := func(api, token string, err error) {
		mu.Lock()
		defer mu.Unlock()
		roles, wids, ok := tokenRights(token)
		if err != nil || !ok {
			r.Unasked = append(r.Unasked, api)
			return
		}
		if api == APIGraph {
			r.Graph = roles
		}
		for _, x := range ExtraRights(roles) {
			r.Extra = append(r.Extra, api+": "+x)
		}
		for _, x := range extraDirectoryRoles(wids) {
			r.Extra = append(r.Extra, DirectoryRole+": "+x)
		}
	}
	look(APIGraph, tok, nil)
	qctx, cancel := context.WithTimeout(ctx, rightsTimeout)
	defer cancel()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		t, _, err := c.requestToken(qctx, exchangeScope)
		look(APIExchange, t, err)
	}()
	go func() {
		defer wg.Done()
		t, _, err := c.requestToken(qctx, c.sharePointScope(qctx))
		look(APISharePoint, t, err)
	}()
	wg.Wait()
	slices.Sort(r.Extra)
	r.Extra = slices.Compact(r.Extra)
	slices.Sort(r.Unasked)
	return r, nil
}

var hostRE = regexp.MustCompile(`^[a-z0-9-]+(\.[a-z0-9-]+)+$`)

func (c *Client) sharePointScope(ctx context.Context) string {
	// Half of the time: the rest is for the token.
	ctx, cancel := context.WithTimeout(ctx, rightsTimeout/2)
	defer cancel()
	var site struct {
		WebURL string `json:"webUrl"`
	}
	if err := c.getJSON(ctx, "/sites/root?$select=webUrl", &site); err == nil {
		if u, err := url.Parse(site.WebURL); err == nil && u.Scheme == "https" && hostRE.MatchString(strings.ToLower(u.Host)) {
			return "https://" + strings.ToLower(u.Host) + "/.default"
		}
	}
	return sharePointIDScope
}

// tokenRights reads the application permissions and the directory roles of a
// token; ok is false when it cannot be read. One without any is readable.
func tokenRights(tok string) (roles, wids []string, ok bool) {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return nil, nil, false
	}
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return nil, nil, false
	}
	var claims struct {
		Roles []string `json:"roles"`
		Wids  []string `json:"wids"`
	}
	if json.Unmarshal(b, &claims) != nil {
		return nil, nil, false
	}
	return claims.Roles, claims.Wids, true
}

// ExtraRights are the granted application permissions that are not known to
// only read, sorted. Microsoft names a permission <what>.<operation>[.<which>]
// (Mail.Read, Files.Read.All, Mail.ReadBasic.All): only the operations Read and
// ReadBasic count as reading. Everything else is named, also one that is not
// known here (Sites.Selected, which can hold the right to write to a site).
func ExtraRights(roles []string) []string {
	var out []string
	for _, r := range roles {
		if p := strings.Split(r, "."); len(p) < 2 || len(p) > 3 || p[1] != "Read" && p[1] != "ReadBasic" {
			out = append(out, r)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// harmlessWids are entries of the wids claim that give no right to write: the
// two that Microsoft puts into tokens without any role, and the reader roles.
var harmlessWids = map[string]bool{
	"0997a1d0-0d1d-4acb-b408-d5ca73121e90": true, // in tokens of apps
	"b79fbf4d-3ef9-4689-8143-76b194e85509": true, // in tokens of members
	"88d8e3e3-8f55-4a1e-953a-9b9898b8876b": true, // Directory Readers
	"f2ef992c-3afb-46b9-b7cf-a126ee74c451": true, // Global Reader
	"5d6b6bb7-de71-4623-b4af-96380a352509": true, // Security Reader
	"4a5d8f65-41da-4de4-8968-e035b65339cf": true, // Reports Reader
	"790c1fb9-7f7d-4f88-86a1-ef1f95c05c1b": true, // Message Center Reader
	"ac16e43d-7b2d-40e0-ac05-243ff356ab5b": true, // Message Center Privacy Reader
	"75934031-6c7e-415a-99d7-48dbd49e875e": true, // Usage Summary Reports Reader
}

// directoryRoles are the names of roles by their template ID.
var directoryRoles = map[string]string{
	"62e90394-69f5-4237-9190-012177145e10": "Global Administrator",
	"29232cdf-9323-42fd-ade2-1d097af3e4de": "Exchange Administrator",
	"31392ffb-586c-42d1-9346-e59415a2cc4e": "Exchange Recipient Administrator",
	"f28a1f50-f6e7-4571-818b-6a12f2af6b6c": "SharePoint Administrator",
	"69091246-20e8-4a56-aa4d-066075b2a7a8": "Teams Administrator",
	"fe930be7-5e62-47db-91af-98c3a49a38b1": "User Administrator",
	"fdd7a751-b60b-444a-984c-02652fe8fa1c": "Groups Administrator",
	"e8611ab8-c189-46e8-94e1-60213ab1f814": "Privileged Role Administrator",
	"7be44c8a-adaf-4e2a-84d6-ab2649e08a13": "Privileged Authentication Administrator",
	"9b895d92-2cd3-44c7-9d02-a6ac2d5ea5c3": "Application Administrator",
	"158c047a-c907-4556-b7ef-446551a6b5f7": "Cloud Application Administrator",
	"194ae4cb-b126-40b2-bd5b-6091b380977d": "Security Administrator",
	"17315797-102d-40b4-93e0-432062caca18": "Compliance Administrator",
	"9360feb5-f418-4baa-8175-e2a00bac4301": "Directory Writers",
}

// extraDirectoryRoles names the roles of a wids claim that do more than read,
// one that is not known by its ID.
func extraDirectoryRoles(wids []string) []string {
	var out []string
	for _, id := range wids {
		id = strings.ToLower(id)
		if harmlessWids[id] {
			continue
		}
		if n := directoryRoles[id]; n != "" {
			id = n
		}
		out = append(out, id)
	}
	return out
}
