package m365

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
)

// A restore into the tenant only ever adds: a compromised BackupZit must not
// find a way in this code to delete, move, overwrite or send anything. Every
// request of a restore therefore goes through one gate, which knows the few
// calls a restore makes and refuses all others: restoreGate for HTTP (the
// sign-in, Microsoft Graph and the upload addresses Graph hands out) and
// imapVerbs for IMAP. The gate limits this program, not the token: what
// Microsoft lets the token do depends on the restore account.

// errGate is the refusal of the gate.
var errGate = errors.New("refused: not a call a restore into Microsoft 365 makes")

// imapVerbs are the only IMAP commands a restore sends.
var imapVerbs = map[string]bool{
	"CAPABILITY":           true,
	"AUTHENTICATE XOAUTH2": true,
	"LIST":                 true,
	"CREATE":               true,
	"APPEND":               true,
	"LOGOUT":               true,
}

// imapAllowed checks a command before it is sent. Arguments never hold a
// line end: the rest would be a command of its own.
func imapAllowed(verb, args string) error {
	if !imapVerbs[verb] {
		return fmt.Errorf("%w (IMAP %.40q)", errGate, verb)
	}
	if strings.ContainsAny(args, "\r\n\x00") {
		return fmt.Errorf("%w (line end in the arguments of IMAP %s)", errGate, verb)
	}
	return nil
}

// graphRule is an allowed call of Microsoft Graph: its path below GraphURL
// (escaped, one %2F-safe segment per ID) and a check of what it sends.
type graphRule struct {
	method string
	path   *regexp.Regexp
	check  func(q url.Values, body map[string]any) error
}

var graphRules = []graphRule{
	{http.MethodGet, regexp.MustCompile(`^/users/[^/]+/drive$`), nil},
	{http.MethodGet, regexp.MustCompile(`^/sites/[^/:]+(:(/[^/:]+)+:)?/drives$`), nil},
	{http.MethodPost, regexp.MustCompile(`^/drives/[^/]+/items/[^/:]+/children$`), func(_ url.Values, b map[string]any) error {
		if _, ok := b["folder"]; !ok {
			return errors.New("not a folder")
		}
		return addsOnly(b)
	}},
	{http.MethodPost, regexp.MustCompile(`^/drives/[^/]+/items/[^/:]+:/[^/:]+:/createUploadSession$`), func(_ url.Values, b map[string]any) error {
		item, _ := b["item"].(map[string]any)
		return addsOnly(item)
	}},
	{http.MethodPut, regexp.MustCompile(`^/drives/[^/]+/items/[^/:]+:/[^/:]+:/content$`), func(q url.Values, _ map[string]any) error {
		// Without it Graph replaces a file of the same name.
		return addsOnly(map[string]any{conflictKey: q.Get(conflictKey)})
	}},
	{http.MethodPost, regexp.MustCompile(`^/users/[^/]+/calendars$`), nil},
	{http.MethodPost, regexp.MustCompile(`^/users/[^/]+/calendars/[^/]+/events$`), func(_ url.Values, b map[string]any) error {
		// Graph sends an invitation to every attendee of a new event, and
		// creates a meeting for an online one.
		for k := range b {
			switch strings.ToLower(k) {
			case "attendees", "isonlinemeeting", "onlinemeeting", "onlinemeetingprovider":
				return fmt.Errorf("an event with %s", k)
			}
		}
		return nil
	}},
	{http.MethodPost, regexp.MustCompile(`^/users/[^/]+/contactFolders$`), nil},
	{http.MethodPost, regexp.MustCompile(`^/users/[^/]+/contactFolders/[^/]+/childFolders$`), nil},
	{http.MethodPost, regexp.MustCompile(`^/users/[^/]+/contactFolders/[^/]+/contacts$`), nil},
}

const conflictKey = "@microsoft.graph.conflictBehavior"

// addsOnly wants the conflict behavior named, and never "replace" (which is
// also what Graph does for some calls when it is missing).
func addsOnly(b map[string]any) error {
	if v, _ := b[conflictKey].(string); v == "rename" || v == "fail" {
		return nil
	}
	return errors.New("the conflict behavior is not rename or fail")
}

var loginPosts = regexp.MustCompile(`^/[^/]+/oauth2/v2\.0/(devicecode|token)$`)
var loginGets = regexp.MustCompile(`^/[^/]+/v2\.0/\.well-known/openid-configuration$`)

// restoreGate is the only way a restore reaches the network over HTTP.
type restoreGate struct {
	next http.RoundTripper

	mu sync.Mutex
	// uploads are the addresses of the upload sessions in progress.
	uploads map[string]bool
}

func (g *restoreGate) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := g.check(req); err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	return g.next.RoundTrip(req)
}

// upload lets an upload session's address through (on) or no longer (off).
func (g *restoreGate) upload(raw string, on bool) error {
	if !on {
		g.mu.Lock()
		delete(g.uploads, raw)
		g.mu.Unlock()
		return nil
	}
	u, err := url.Parse(raw)
	graph, gerr := url.Parse(GraphURL)
	if err != nil || gerr != nil || u.Scheme != graph.Scheme || u.User != nil || !(strings.EqualFold(u.Host, graph.Host) || uploadHost(u.Hostname())) {
		// Without the address: it holds the right to write the file.
		return errors.New("Microsoft Graph sent an upload address outside Microsoft 365; not used")
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.uploads == nil {
		g.uploads = map[string]bool{}
	}
	g.uploads[u.String()] = true
	g.uploads[raw] = true
	return nil
}

// uploadHost reports the hosts OneDrive and SharePoint take uploads on.
func uploadHost(h string) bool {
	h = strings.ToLower(h)
	for _, s := range []string{".sharepoint.com", ".1drv.com", ".svc.ms", ".microsoft.com"} {
		if strings.HasSuffix(h, s) {
			return true
		}
	}
	return false
}

func (g *restoreGate) check(req *http.Request) error {
	refuse := func(why string) error {
		return fmt.Errorf("%w (%s %.80q%s)", errGate, req.Method, req.URL.Host, why)
	}
	for k := range req.Header {
		if strings.HasPrefix(strings.ToLower(k), "x-http-method") {
			return refuse(": method override")
		}
	}
	if req.URL.User != nil {
		return refuse("")
	}
	g.mu.Lock()
	up := g.uploads[req.URL.String()]
	g.mu.Unlock()
	if up {
		if req.Method != http.MethodPut && req.Method != http.MethodGet {
			return refuse(": upload address")
		}
		if req.Header.Get("Authorization") != "" {
			return refuse(": token to an upload address")
		}
		return nil
	}
	p := req.URL.EscapedPath()
	for _, s := range strings.Split(p, "/") {
		if s == "." || s == ".." {
			return refuse("")
		}
	}
	if rest, ok := below(LoginURL, req.URL, p); ok {
		if req.Method == http.MethodPost && loginPosts.MatchString(rest) || req.Method == http.MethodGet && loginGets.MatchString(rest) {
			return nil
		}
		// Tests serve the sign-in and Graph on one address: go on.
	}
	rest, ok := below(GraphURL, req.URL, p)
	if !ok {
		return refuse("")
	}
	for _, r := range graphRules {
		if r.method != req.Method || !r.path.MatchString(rest) {
			continue
		}
		if r.check == nil {
			return nil
		}
		var body map[string]any
		if req.Method == http.MethodPost {
			if req.GetBody == nil {
				return refuse(": unknown content")
			}
			rc, err := req.GetBody()
			if err != nil {
				return err
			}
			err = json.NewDecoder(io.LimitReader(rc, maxItemJSON)).Decode(&body)
			_ = rc.Close()
			if err != nil {
				return refuse(": unknown content")
			}
		}
		if err := r.check(req.URL.Query(), body); err != nil {
			return refuse(": " + err.Error())
		}
		return nil
	}
	return refuse("")
}

// below returns the part of the escaped path p of u below base.
func below(base string, u *url.URL, p string) (string, bool) {
	b, err := url.Parse(base)
	if err != nil || u.Scheme != b.Scheme || !strings.EqualFold(u.Host, b.Host) {
		return "", false
	}
	rest, ok := strings.CutPrefix(p, strings.TrimRight(b.EscapedPath(), "/"))
	return rest, ok && strings.HasPrefix(rest, "/")
}
