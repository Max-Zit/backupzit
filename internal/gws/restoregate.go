package gws

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
)

// A restore into the domain only ever adds: a compromised BackupZit must
// not find a way in this code to delete, move, overwrite, share or send
// anything. Every request of a restore goes through one gate, which knows
// the few calls a restore makes and refuses all others. It also remembers
// what this restore made: labels, folders and calendars that were there
// before are never written to. The gate limits this program; the scopes of
// the restore's service account limit the token in the same way.

// errRestoreGate is the refusal of the gate.
var errRestoreGate = errors.New("refused: not a call a restore into Google Workspace makes")

// restoreGate is the only way a restore reaches the network.
type restoreGate struct {
	next http.RoundTripper

	mu   sync.Mutex
	made map[string]bool // "label <user> <id>", "folder <id>", "calendar <id>", "file <id>"
	// uploads are the addresses of the upload sessions in progress.
	uploads map[string]bool
}

func newRestoreGate(next http.RoundTripper) *restoreGate {
	if next == nil {
		next = http.DefaultTransport
	}
	return &restoreGate{next: next, made: map[string]bool{}, uploads: map[string]bool{}}
}

func (g *restoreGate) add(kind, id string) {
	g.mu.Lock()
	g.made[kind+" "+id] = true
	g.mu.Unlock()
}

func (g *restoreGate) has(kind, id string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.made[kind+" "+id]
}

// restoreRule is an allowed call: its escaped path below a base address,
// exactly these query parameters, and a check of what it sends. seg are the
// groups of the path, unescaped.
type restoreRule struct {
	method string
	base   *string
	path   *regexp.Regexp
	query  map[string]string
	check  func(g *restoreGate, seg []string, req *http.Request) error
}

const (
	restoreUserSeg = `([^/]+)`
	restoreIDSeg   = `([A-Za-z0-9_-]+)`
)

var restoreRules = []restoreRule{
	{http.MethodGet, &GmailURL, regexp.MustCompile(`^/gmail/v1/users/` + restoreUserSeg + `/labels$`), nil, nil},
	{http.MethodPost, &GmailURL, regexp.MustCompile(`^/gmail/v1/users/` + restoreUserSeg + `/labels$`), nil,
		func(_ *restoreGate, _ []string, req *http.Request) error {
			b, err := restoreJSON(req, "name", "labelListVisibility", "messageListVisibility")
			if err != nil {
				return err
			}
			if n, _ := b["name"].(string); !strings.HasPrefix(n, RestorePrefix) {
				return errors.New("a label outside the restore's own")
			}
			return nil
		}},
	{http.MethodPost, &GmailURL, regexp.MustCompile(`^/upload/gmail/v1/users/` + restoreUserSeg + `/messages$`),
		map[string]string{"uploadType": "multipart", "internalDateSource": "dateHeader"}, restoreCheckMessage},
	{http.MethodGet, &DriveURL, regexp.MustCompile(`^/drive/v3/files/generateIds$`), map[string]string{"count": "100", "space": "drive", "type": "files"}, nil},
	{http.MethodGet, &DriveURL, regexp.MustCompile(`^/drive/v3/files/` + restoreIDSeg + `$`), map[string]string{"fields": "id,size"},
		func(g *restoreGate, seg []string, _ *http.Request) error {
			if !g.has("file", seg[0]) {
				return errors.New("a file the restore did not make")
			}
			return nil
		}},
	{http.MethodPost, &DriveURL, regexp.MustCompile(`^/drive/v3/files$`), map[string]string{"fields": "id", "ignoreDefaultVisibility": "true"},
		func(g *restoreGate, _ []string, req *http.Request) error {
			b, err := restoreJSON(req, "id", "name", "mimeType", "parents")
			if err != nil {
				return err
			}
			if b["mimeType"] != restoreFolderType {
				return errors.New("not a folder")
			}
			if _, ok := b["parents"]; !ok {
				// A folder in the root of My Drive: only the restore's own.
				if n, _ := b["name"].(string); !strings.HasPrefix(n, RestorePrefix) {
					return errors.New("a folder outside the restore's own")
				}
				return nil
			}
			return g.inOwnFolder(b)
		}},
	{http.MethodPost, &DriveURL, regexp.MustCompile(`^/upload/drive/v3/files$`),
		map[string]string{"uploadType": "resumable", "fields": "id", "ignoreDefaultVisibility": "true"},
		func(g *restoreGate, _ []string, req *http.Request) error {
			b, err := restoreJSON(req, "id", "name", "mimeType", "parents", "modifiedTime")
			if err != nil {
				return err
			}
			return g.inOwnFolder(b)
		}},
	{http.MethodPost, &CalendarURL, regexp.MustCompile(`^/calendars$`), nil,
		func(_ *restoreGate, _ []string, req *http.Request) error {
			_, err := restoreJSON(req, "summary")
			return err
		}},
	{http.MethodPost, &CalendarURL, regexp.MustCompile(`^/calendars/([^/]+)/events$`), map[string]string{"sendUpdates": "none"},
		func(g *restoreGate, seg []string, req *http.Request) error {
			if !g.has("calendar", seg[0]) {
				return errors.New("a calendar the restore did not make")
			}
			// Without attendees, conference and attachments nobody can get a
			// mail, whatever sendUpdates does.
			_, err := restoreJSON(req, "id", "summary", "description", "location", "start", "end", "recurrence",
				"status", "transparency", "visibility", "reminders")
			return err
		}},
}

// inOwnFolder wants exactly one parent, a folder this restore made.
func (g *restoreGate) inOwnFolder(b map[string]any) error {
	ps, _ := b["parents"].([]any)
	if len(ps) == 1 {
		if id, _ := ps[0].(string); id != "" && g.has("folder", id) {
			return nil
		}
	}
	return errors.New("a folder the restore did not make")
}

// restoreJSON reads the JSON a request sends; it may hold only the fields
// named.
func restoreJSON(req *http.Request, fields ...string) (map[string]any, error) {
	unknown := errors.New("unknown content")
	if req.GetBody == nil {
		return nil, unknown
	}
	rc, err := req.GetBody()
	if err != nil {
		return nil, unknown
	}
	defer rc.Close()
	return restoreFields(rc, fields...)
}

func restoreFields(r io.Reader, fields ...string) (map[string]any, error) {
	var b map[string]any
	dec := json.NewDecoder(io.LimitReader(r, 64<<20))
	if dec.Decode(&b) != nil || b == nil || dec.More() {
		return nil, errors.New("unknown content")
	}
next:
	for k := range b {
		for _, f := range fields {
			if k == f {
				continue next
			}
		}
		return nil, fmt.Errorf("the field %.40q", k)
	}
	return b, nil
}

// restoreCheckMessage reads the first part of a message upload: it may
// name only labels this restore made in the same mailbox. That keeps the
// messages out of the inbox, spam and trash, and read.
func restoreCheckMessage(g *restoreGate, seg []string, req *http.Request) error {
	unknown := errors.New("unknown content")
	mt, params, err := mime.ParseMediaType(req.Header.Get("Content-Type"))
	if err != nil || mt != "multipart/related" || req.GetBody == nil {
		return unknown
	}
	rc, err := req.GetBody()
	if err != nil {
		return unknown
	}
	defer rc.Close()
	p, err := multipart.NewReader(rc, params["boundary"]).NextRawPart()
	if err != nil {
		return unknown
	}
	b, err := restoreFields(p, "labelIds")
	if err != nil {
		return err
	}
	ids, ok := b["labelIds"].([]any)
	if _, there := b["labelIds"]; there && !ok {
		return unknown
	}
	for _, v := range ids {
		if id, _ := v.(string); !g.has("label", seg[0]+" "+id) {
			return errors.New("a label the restore did not make")
		}
	}
	return nil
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

// upload checks the address of an upload session Google sent and lets it
// through until done is called.
func (g *restoreGate) upload(raw string) (addr string, done func(), err error) {
	u, err := url.Parse(raw)
	base, berr := url.Parse(DriveURL)
	// The errors leave the address out: it holds the right to write the file.
	bad := errors.New("Google sent an upload address that is not Google Drive's; not used")
	if err != nil || berr != nil || u.Scheme != base.Scheme || !strings.EqualFold(u.Host, base.Host) || u.User != nil || u.Opaque != "" || u.Fragment != "" ||
		u.EscapedPath() != strings.TrimRight(base.EscapedPath(), "/")+"/upload/drive/v3/files" {
		return "", nil, bad
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil || len(q["upload_id"]) != 1 || q.Get("upload_id") == "" {
		return "", nil, bad
	}
	addr = u.String()
	g.mu.Lock()
	g.uploads[addr] = true
	g.mu.Unlock()
	return addr, func() {
		g.mu.Lock()
		delete(g.uploads, addr)
		g.mu.Unlock()
	}, nil
}

func (g *restoreGate) check(req *http.Request) error {
	refuse := func(why string) error {
		return fmt.Errorf("%w (%s %.80q%s)", errRestoreGate, req.Method, req.URL.Host, why)
	}
	for k := range req.Header {
		if strings.HasPrefix(strings.ToLower(k), "x-http-method") {
			return refuse(": method override")
		}
	}
	if req.URL.User != nil || req.URL.Opaque != "" || req.Host != "" && req.Host != req.URL.Host {
		return refuse("")
	}
	if req.Method == http.MethodPost && req.URL.String() == TokenURL {
		return nil
	}
	if req.Method == http.MethodPut {
		g.mu.Lock()
		up := g.uploads[req.URL.String()]
		g.mu.Unlock()
		if !up {
			return refuse("")
		}
		return nil
	}
	p := req.URL.EscapedPath()
	for s := range strings.SplitSeq(p, "/") {
		if s, err := url.PathUnescape(s); err != nil || s == "." || s == ".." {
			return refuse("")
		}
	}
	q, err := url.ParseQuery(req.URL.RawQuery)
	if err != nil {
		return refuse(": query")
	}
	for _, r := range restoreRules {
		if r.method != req.Method {
			continue
		}
		rest, ok := restoreBelow(*r.base, req.URL, p)
		if !ok {
			continue
		}
		m := r.path.FindStringSubmatch(rest)
		if m == nil {
			continue
		}
		if len(q) != len(r.query) {
			return refuse(": query")
		}
		for k, v := range r.query {
			if len(q[k]) != 1 || q[k][0] != v {
				return refuse(": query")
			}
		}
		if r.check == nil {
			return nil
		}
		seg := m[1:]
		for i := range seg {
			seg[i], _ = url.PathUnescape(seg[i]) // checked above
		}
		if err := r.check(g, seg, req); err != nil {
			return refuse(": " + err.Error())
		}
		return nil
	}
	return refuse("")
}

// restoreBelow returns the part of the escaped path p of u below base.
func restoreBelow(base string, u *url.URL, p string) (string, bool) {
	b, err := url.Parse(base)
	if err != nil || u.Scheme != b.Scheme || !strings.EqualFold(u.Host, b.Host) {
		return "", false
	}
	rest, ok := strings.CutPrefix(p, strings.TrimRight(b.EscapedPath(), "/"))
	return rest, ok && strings.HasPrefix(rest, "/")
}
