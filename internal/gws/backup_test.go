package gws

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
)

type obj = map[string]any

type fakeMessage struct {
	id, mime string
	date     int64
	labels   []string
}

type fakeAccount struct {
	labels    []obj
	messages  []fakeMessage // newest first
	root      string
	files     []obj
	content   map[string]string // of files by ID, exports by "ID mime"
	calendars []obj
	events    map[string][]obj
	groups    []obj
	people    []obj
}

type fakeDrive struct {
	id, name string
	members  []obj
	files    []obj
	readers  []string // accounts that may list it
}

// fakeGoogle is a domain. hook answers a request before the normal answers
// when it returns true.
type fakeGoogle struct {
	mu        sync.Mutex
	users     []obj
	accounts  map[string]*fakeAccount
	drives    []fakeDrive
	noScope   string
	hook      func(w http.ResponseWriter, r *http.Request, user string) bool
	downloads []string // content requested
}

func (g *fakeGoogle) taken() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	d := g.downloads
	g.downloads = nil
	return d
}

func apiError(w http.ResponseWriter, status int, reason, msg string) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(obj{"error": obj{"code": status, "message": msg, "errors": []obj{{"reason": reason}}}})
}

func (g *fakeGoogle) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	if r.URL.Path == "/token" {
		parts := strings.Split(r.FormValue("assertion"), ".")
		b, _ := base64.RawURLEncoding.DecodeString(parts[1])
		var c struct{ Sub, Scope string }
		_ = json.Unmarshal(b, &c)
		if c.Scope == g.noScope {
			w.WriteHeader(http.StatusUnauthorized)
			reply(obj{"error": "unauthorized_client", "error_description": "Client is unauthorized"})
			return
		}
		reply(obj{"access_token": c.Sub + "|" + c.Scope, "expires_in": 3600})
		return
	}
	user, scope, _ := strings.Cut(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), "|")
	if g.hook != nil && g.hook(w, r, user) {
		return
	}
	p, q := r.URL.Path, r.URL.Query()
	// page cuts a list into pages of n.
	page := func(field string, l []obj, n int) {
		from := 0
		_, _ = fmt.Sscan(q.Get("pageToken"), &from)
		to := min(from+n, len(l))
		out := obj{field: l[from:to]}
		if to < len(l) {
			out["nextPageToken"] = fmt.Sprint(to)
		}
		reply(out)
	}
	need := map[string]string{"/admin/": ScopeUsers, "/gmail/": ScopeGmail, "/drive/": ScopeDrive, "/calendar/": ScopeCalendar, "/v1/": ScopeContacts}
	for pre, sc := range need {
		if strings.HasPrefix(p, pre) && sc != scope {
			apiError(w, 403, "insufficientPermissions", "wrong scope for "+p)
			return
		}
	}
	if p == "/admin/directory/v1/users" {
		page("users", g.users, 2)
		return
	}
	if e, ok := strings.CutPrefix(p, "/admin/directory/v1/users/"); ok {
		for _, u := range g.users {
			if u["primaryEmail"] == e {
				reply(u)
				return
			}
		}
		apiError(w, 404, "notFound", "no such user")
		return
	}
	if p == "/drive/v3/drives" {
		var l []obj
		for _, d := range g.drives {
			l = append(l, obj{"id": d.id, "name": d.name})
		}
		page("drives", l, 1)
		return
	}
	for _, d := range g.drives {
		if p == "/drive/v3/files/"+d.id+"/permissions" {
			page("permissions", d.members, 2)
			return
		}
		if p == "/drive/v3/files" && q.Get("driveId") == d.id {
			if !slices.Contains(d.readers, user) {
				apiError(w, 403, "teamDriveMembershipRequired", "not a member")
				return
			}
			page("files", d.files, 2)
			return
		}
	}
	a := g.accounts[user]
	if a == nil {
		apiError(w, 400, "failedPrecondition", "Mail service not enabled")
		return
	}
	switch {
	case p == "/gmail/v1/users/me/labels":
		reply(obj{"labels": a.labels})
	case p == "/gmail/v1/users/me/messages":
		var l []obj
		for _, m := range a.messages {
			hidden := slices.Contains(m.labels, "SPAM") || slices.Contains(m.labels, "TRASH")
			if hidden && q.Get("includeSpamTrash") != "true" || q.Get("labelIds") != "" && !slices.Contains(m.labels, q.Get("labelIds")) {
				continue
			}
			l = append(l, obj{"id": m.id})
		}
		page("messages", l, 2)
	case strings.HasPrefix(p, "/gmail/v1/users/me/messages/"):
		id := strings.TrimPrefix(p, "/gmail/v1/users/me/messages/")
		g.downloads = append(g.downloads, id)
		for _, m := range a.messages {
			if m.id == id {
				reply(obj{"id": id, "labelIds": m.labels, "internalDate": fmt.Sprint(m.date), "raw": base64.URLEncoding.EncodeToString([]byte(m.mime))})
				return
			}
		}
		apiError(w, 404, "notFound", "gone")
	case p == "/drive/v3/files/root":
		reply(obj{"id": a.root})
	case p == "/drive/v3/files":
		page("files", a.files, 3)
	case strings.HasPrefix(p, "/drive/v3/files/"):
		id := strings.TrimPrefix(p, "/drive/v3/files/")
		if x, ok := strings.CutSuffix(id, "/export"); ok {
			id = x + " " + q.Get("mimeType")
		}
		g.downloads = append(g.downloads, id)
		c, ok := a.content[id]
		if !ok {
			apiError(w, 404, "notFound", "gone")
			return
		}
		_, _ = io.WriteString(w, c)
	case p == "/calendar/v3/users/me/calendarList":
		page("items", a.calendars, 1)
	case strings.HasPrefix(p, "/calendar/v3/calendars/"):
		page("items", a.events[strings.Split(p, "/")[4]], 2)
	case p == "/v1/contactGroups":
		page("contactGroups", a.groups, 1)
	case p == "/v1/people/me/connections":
		page("connections", a.people, 1)
	default:
		apiError(w, 404, "notFound", p)
	}
}

func newRepo(t *testing.T) *repo.Repository {
	t.Helper()
	be, err := backend.OpenLocal(filepath.Join(t.TempDir(), "repo"))
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Init(context.Background(), be)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return r
}

// listFiles is every file of a snapshot with its content; folders end in "/".
func listFiles(t *testing.T, r *repo.Repository, sn *repo.Snapshot) map[string]string {
	t.Helper()
	ctx := context.Background()
	out := map[string]string{}
	var walk func(id repo.ID, at string)
	walk = func(id repo.ID, at string) {
		tree, err := r.LoadTree(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		last := ""
		for _, n := range tree.Nodes {
			if n.Name <= last || strings.ContainsAny(n.Name, `/\`) || n.Name == ".." {
				t.Errorf("bad or repeated name %q in %q", n.Name, at)
			}
			last = n.Name
			if n.Type == repo.NodeDir {
				out[at+n.Name+"/"] = ""
				walk(*n.Subtree, at+n.Name+"/")
				continue
			}
			var buf bytes.Buffer
			for _, id := range n.Content {
				b, err := r.LoadBlob(ctx, repo.DataBlob, id)
				if err != nil {
					t.Fatal(err)
				}
				buf.Write(b)
			}
			if uint64(buf.Len()) != n.Size {
				t.Errorf("%s%s: size %d, content %d", at, n.Name, n.Size, buf.Len())
			}
			out[at+n.Name] = buf.String()
		}
	}
	walk(sn.Tree, "")
	return out
}

func want(t *testing.T, files map[string]string, path, content string) {
	t.Helper()
	got, ok := files[path]
	if !ok {
		var l []string
		for k := range files {
			l = append(l, k)
		}
		slices.Sort(l)
		t.Fatalf("%s missing in\n%s", path, strings.Join(l, "\n"))
	}
	if content != "" && got != content {
		t.Errorf("%s: %.200q, want %.200q", path, got, content)
	}
}

func setup(t *testing.T, g *fakeGoogle) (*repo.Repository, *Client) {
	t.Helper()
	old := gmailUnits
	gmailUnits = 1e9
	t.Cleanup(func() { gmailUnits = old })
	fakeHosts(t, g)
	k, err := ParseKey(testKey(t))
	if err != nil {
		t.Fatal(err)
	}
	return newRepo(t), NewClient(k)
}

const day = int64(1766534400000) // 2025-12-24 00:00 UTC

func domainUser(email string) obj { return obj{"id": email, "primaryEmail": email} }

func gmailLabel(id, name string) obj {
	typ := "user"
	if id == strings.ToUpper(id) {
		typ = "system"
	}
	return obj{"id": id, "name": name, "type": typ}
}

func file(id, name, mime, parent string, more ...any) obj {
	f := obj{"id": id, "name": name, "mimeType": mime, "modifiedTime": "2026-01-02T03:04:05.678Z"}
	if parent != "" {
		f["parents"] = []string{parent}
	}
	for i := 0; i+1 < len(more); i += 2 {
		f[more[i].(string)] = more[i+1]
	}
	return f
}

func anaDomain() *fakeGoogle {
	big := "Subject: Big\r\n\r\n" + strings.Repeat("0123456789abcdef", 200000)
	return &fakeGoogle{
		users: []obj{domainUser("ana@x.com"), domainUser("bo@x.com"), domainUser("room@x.com")},
		accounts: map[string]*fakeAccount{
			"ana@x.com": {
				labels: []obj{gmailLabel("INBOX", "INBOX"), gmailLabel("UNREAD", "UNREAD"), gmailLabel("CATEGORY_SOCIAL", "CATEGORY_SOCIAL"), gmailLabel("TRASH", "TRASH"),
					gmailLabel("CHAT", "CHAT"), gmailLabel("Label_1", "Work/2026"), gmailLabel("Label_2", "Work"), gmailLabel("Label_3", "Archived")},
				messages: []fakeMessage{
					{"m6", big, day + 5000, []string{"Label_3"}},
					{"m5", "Subject: chat\r\n\r\nhi", day + 4000, []string{"CHAT"}},
					{"m4", "Subject: Old\r\n\r\ntrash", day + 3000, []string{"TRASH", "Label_2"}},
					{"m3", "subject: =?ISO-8859-2?Q?Va=BEno?=\r\n =?UTF-8?B?OiBhL2I=?=\r\n\r\nx", day + 2000, []string{"UNREAD"}},
					{"m2", "From: a\r\n\r\nSubject: body", day + 1000, []string{"INBOX", "Label_1", "Label_2"}},
					{"m1", "Subject: Hello\r\n\r\nfirst", day, []string{"INBOX"}},
				},
				root: "root1",
				files: []obj{file("d1", "Docs", folderType, "root1"), file("f1", "a.txt", "text/plain", "d1", "size", "5"),
					file("f2", "same.txt", "text/plain", "root1", "size", "3"), file("f3", "Same.txt", "text/plain", "root1", "size", "3"),
					file("g1", "Plan", googleTypes+"document", "d1"), file("g2", "Form", googleTypes+"form", "d1"),
					file("s1", "Link", shortcutType, "d1"), file("f4", "lost.bin", "application/octet-stream", "foreign", "size", "4"),
					file("f5", "gone.txt", "text/plain", "root1", "size", "4"),
					file("f6", "locked.txt", "text/plain", "root1", "size", "4", "capabilities", obj{"canDownload": false})},
				content: map[string]string{"f1": "hello", "f2": "two", "f3": "THR", "f4": "lost", "g1 " + exports[googleTypes+"document"].mime: "docx"},
			},
			"bo@x.com": {labels: []obj{gmailLabel("INBOX", "INBOX")}, root: "root2",
				messages: []fakeMessage{{"b1", "Subject: Bo\r\n\r\nx", day, []string{"INBOX"}}}},
		},
	}
}

func TestBackupMailAndDrive(t *testing.T) {
	g := anaDomain()
	ctx := context.Background()
	r, c := setup(t, g)
	o := Options{Admin: "ana@x.com", Gmail: true, Drive: true, Hostname: "gws-x.com", SpamTrash: true}
	res, err := Backup(ctx, r, c, o)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(res.Accounts, res.Skipped) != "[ana@x.com bo@x.com] [room@x.com]" || res.NotExported != 1 {
		t.Errorf("accounts %v skipped %v not exported %d", res.Accounts, res.Skipped, res.NotExported)
	}
	locked := "ana@x.com/Drive/locked.txt"
	if len(res.Snapshot.Stats.Errors) != 1 || !slices.Equal(res.ItemErrors, []string{locked}) {
		t.Errorf("errors %v items %v", res.Snapshot.Stats.Errors, res.ItemErrors)
	}
	fs := listFiles(t, r, res.Snapshot)
	m := func(id, subj string) string { return "2025-12-24 0000 " + subj + " [" + idHash(id) + "].eml" }
	mail := "ana@x.com/Gmail/"
	want(t, fs, mail+"Inbox/"+m("m1", "Hello"), "Subject: Hello\r\n\r\nfirst")
	for _, d := range []string{"Inbox/", "Work/", "Work/2026/"} {
		want(t, fs, mail+d+m("m2", "(no subject)"), "From: a\r\n\r\nSubject: body")
	}
	want(t, fs, mail+"Archived/"+m("m3", "Važno_ a_b"), "")
	want(t, fs, mail+"Trash/"+m("m4", "Old"), "")
	want(t, fs, mail+"Archived (2)/"+m("m6", "Big"), g.accounts["ana@x.com"].messages[0].mime)
	if _, ok := fs[mail+"Work/"+m("m4", "Old")]; ok {
		t.Error("a trashed message is in its label's folder")
	}
	for k := range fs {
		if strings.Contains(k, idHash("m5")) || strings.Contains(k, "gone") || strings.Contains(k, "Form") {
			t.Errorf("%s was backed up", k)
		}
	}
	d := "ana@x.com/Drive/"
	want(t, fs, d+"Docs/a.txt", "hello")
	want(t, fs, d+"Docs/Plan.docx", "docx")
	want(t, fs, d+"same ["+idHash("f2")+"].txt", "two")
	want(t, fs, d+"Same ["+idHash("f3")+"].txt", "THR")
	want(t, fs, d+"Other files/lost.bin", "lost")
	want(t, fs, "bo@x.com/Gmail/Inbox/"+m("b1", "Bo"), "")
	if n := len(g.taken()); n != 12 { // 6 messages (each once), 5 files, 1 already gone
		t.Errorf("%d downloads", n)
	}

	// Nothing changed but the labels: no content is requested again.
	g.mu.Lock()
	ana := g.accounts["ana@x.com"]
	ana.messages[5].labels = []string{"Label_1"}
	ana.files = slices.DeleteFunc(ana.files, func(f obj) bool { return f["id"] == "f5" })
	g.mu.Unlock()
	o.Parent = res.Snapshot
	o.Ignore = []string{strings.ToUpper(locked)}
	res2, err := Backup(ctx, r, c, o)
	if err != nil {
		t.Fatal(err)
	}
	if d := g.taken(); len(d) != 0 {
		t.Errorf("requested again: %v", d)
	}
	if res2.Ignored != 1 || len(res2.Snapshot.Stats.Errors) != 0 || res2.Snapshot.Stats.FilesNew != 0 || res2.Snapshot.Stats.Files != res.Snapshot.Stats.Files {
		t.Errorf("ignored %d stats %+v / %+v", res2.Ignored, res2.Snapshot.Stats, res.Snapshot.Stats)
	}
	fs = listFiles(t, r, res2.Snapshot)
	want(t, fs, mail+"Work/2026/"+m("m1", "Hello"), "Subject: Hello\r\n\r\nfirst")
	if _, ok := fs[mail+"Inbox/"+m("m1", "Hello")]; ok {
		t.Error("still in the inbox")
	}

	// Without time for new messages the known ones stay.
	g.mu.Lock()
	ana.messages = append([]fakeMessage{{"m7", "Subject: New\r\n\r\n", day + 9000, []string{"INBOX"}}}, ana.messages...)
	g.mu.Unlock()
	o.Parent, o.MailBudget = res2.Snapshot, 1
	res3, err := Backup(ctx, r, c, o)
	if err != nil {
		t.Fatal(err)
	}
	if res3.MailLeft != 1 || !slices.Equal(res3.Snapshot.Stats.Errors, []string{"ana@x.com/Gmail: 1 message is left for the next run (Gmail allows about 100 messages a minute per account)"}) || res3.Snapshot.Stats.Files != res2.Snapshot.Stats.Files {
		t.Errorf("left %d, %+v", res3.MailLeft, res3.Snapshot.Stats)
	}
	o.Parent, o.MailBudget = res3.Snapshot, 0
	if _, err = Backup(ctx, r, c, o); err != nil {
		t.Fatal(err)
	}
	if d := g.taken(); !slices.Equal(d, []string{"m7"}) {
		t.Errorf("the next run requested %v", d)
	}
}

func TestKeptAndFailed(t *testing.T) {
	g := anaDomain()
	ctx := context.Background()
	r, c := setup(t, g)
	o := Options{Admin: "ana@x.com", Gmail: true}
	res, err := Backup(ctx, r, c, o)
	if err != nil {
		t.Fatal(err)
	}
	before := listFiles(t, r, res.Snapshot)
	same := func(fs map[string]string, prefix string) {
		t.Helper()
		for k, v := range before {
			if strings.HasPrefix(k, prefix) {
				want(t, fs, k, v)
			}
		}
	}

	// bo is suspended, a label of ana fails.
	g.mu.Lock()
	g.users[1]["suspended"] = true
	g.hook = func(w http.ResponseWriter, r *http.Request, user string) bool {
		if r.URL.Query().Get("labelIds") == "Label_2" {
			apiError(w, 400, "badRequest", "broken label")
			return true
		}
		return false
	}
	g.mu.Unlock()
	o.Parent = res.Snapshot
	res2, err := Backup(ctx, r, c, o)
	if err != nil {
		t.Fatal(err)
	}
	fs := listFiles(t, r, res2.Snapshot)
	same(fs, "")
	if len(fs) != len(before) {
		t.Errorf("%d entries, want %d", len(fs), len(before))
	}
	if fmt.Sprint(res2.Accounts) != "[ana@x.com]" || !strings.Contains(fmt.Sprint(res2.Skipped), "bo@x.com (suspended; what the previous backup had is kept)") {
		t.Errorf("accounts %v skipped %v", res2.Accounts, res2.Skipped)
	}
	if e := res2.Snapshot.Stats.Errors; len(e) != 1 || !strings.Contains(e[0], "broken label") {
		t.Errorf("errors %v", e)
	}

	// ana's mail fails, bo is back.
	g.mu.Lock()
	g.users[1]["suspended"] = false
	g.hook = func(w http.ResponseWriter, r *http.Request, user string) bool {
		if user == "ana@x.com" && strings.HasPrefix(r.URL.Path, "/gmail/") {
			apiError(w, 403, "domainPolicy", "not allowed")
			return true
		}
		return false
	}
	g.mu.Unlock()
	res3, err := Backup(ctx, r, c, o)
	if err != nil {
		t.Fatal(err)
	}
	same(listFiles(t, r, res3.Snapshot), "ana@x.com/")
	if fmt.Sprint(res3.Accounts) != "[bo@x.com]" || len(res3.Snapshot.Stats.Errors) != 1 {
		t.Errorf("accounts %v errors %v", res3.Accounts, res3.Snapshot.Stats.Errors)
	}

	// Nothing can be read: no snapshot.
	g.mu.Lock()
	g.hook = func(w http.ResponseWriter, r *http.Request, user string) bool {
		if strings.HasPrefix(r.URL.Path, "/gmail/") {
			apiError(w, 403, "domainPolicy", "not allowed")
			return true
		}
		return false
	}
	g.mu.Unlock()
	if _, err := Backup(ctx, r, c, o); err == nil || !strings.Contains(err.Error(), "nothing could be read") {
		t.Errorf("err %v", err)
	}
	// An API that is not enabled ends the backup.
	g.mu.Lock()
	g.hook = func(w http.ResponseWriter, r *http.Request, user string) bool {
		if strings.HasPrefix(r.URL.Path, "/gmail/") {
			apiError(w, 403, "accessNotConfigured", "Gmail API has not been used in project 1")
			return true
		}
		return false
	}
	g.mu.Unlock()
	if _, err := Backup(ctx, r, c, o); err == nil || !strings.Contains(err.Error(), "not enabled in the Google Cloud project") {
		t.Errorf("err %v", err)
	}
	g.mu.Lock()
	g.hook, g.noScope = nil, ScopeGmail
	g.mu.Unlock()
	if _, err := Backup(ctx, r, NewClient(c.key), o); err == nil || !strings.Contains(err.Error(), ScopeGmail) || !strings.Contains(err.Error(), "Domain-wide delegation") {
		t.Errorf("err %v", err)
	}
}

func TestNamedAccounts(t *testing.T) {
	g := anaDomain()
	r, c := setup(t, g)
	g.users[1]["suspended"] = true
	res, err := Backup(context.Background(), r, c, Options{Admin: "ana@x.com", Gmail: true, Users: []string{"ana@x.com", "ANA@x.com ", "bo@x.com", "room@x.com", "nobody@x.com"}})
	if err != nil {
		t.Fatal(err)
	}
	e := strings.Join(res.Snapshot.Stats.Errors, "\n")
	for _, s := range []string{"nobody@x.com: no such account", "bo@x.com: the account is suspended", "room@x.com/Gmail: the account does not have this service"} {
		if !strings.Contains(e, s) {
			t.Errorf("%q missing in %s", s, e)
		}
	}
	if fmt.Sprint(res.Accounts) != "[ana@x.com]" {
		t.Errorf("accounts %v", res.Accounts)
	}
}

func TestExportLink(t *testing.T) {
	g := anaDomain()
	r, c := setup(t, g)
	oldHost, oldNext := exportHost, exportRedirect
	t.Cleanup(func() { exportHost, exportRedirect = oldHost, oldNext })
	base, _ := url.Parse(DriveURL)
	exportHost = func(u *url.URL) bool { return u.Host == base.Host }
	exportRedirect = exportHost
	var target string
	tries := 0
	g.hook = func(w http.ResponseWriter, r *http.Request, user string) bool {
		switch {
		case strings.HasSuffix(r.URL.Path, "/export"):
			apiError(w, 403, "exportSizeLimitExceeded", "too large")
		case r.URL.Query().Get("fields") == "exportLinks":
			_ = json.NewEncoder(w).Encode(obj{"exportLinks": obj{exports[googleTypes+"document"].mime: DriveURL + "/link"}})
		case r.URL.Path == "/link":
			if tries++; tries == 1 {
				w.WriteHeader(http.StatusTooManyRequests)
				break
			}
			if user != "ana@x.com" {
				t.Error("no token for the link")
			}
			http.Redirect(w, r, target, http.StatusFound)
		case r.URL.Path == "/data":
			if r.Header.Get("Authorization") != "" {
				t.Error("the token went to the redirect")
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = io.WriteString(w, "large document")
		case r.URL.Path == "/login":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = io.WriteString(w, "<html>")
		default:
			return false
		}
		return true
	}
	target = "/data"
	o := Options{Admin: "ana@x.com", Drive: true, Users: []string{"ana@x.com"}}
	res, err := Backup(context.Background(), r, c, o)
	if err != nil {
		t.Fatal(err)
	}
	want(t, listFiles(t, r, res.Snapshot), "ana@x.com/Drive/Docs/Plan.docx", "large document")

	for next, msg := range map[string]string{"/login": "web page", "https://evil.example/?secret=1": "not Google's"} {
		g.mu.Lock()
		target = next
		g.mu.Unlock()
		res, err = Backup(context.Background(), r, c, o)
		if err != nil {
			t.Fatal(err)
		}
		if e := strings.Join(res.Snapshot.Stats.Errors, "\n"); !strings.Contains(e, msg) || strings.Contains(e, "secret") {
			t.Errorf("%s: %s", next, e)
		}
	}
	for s, ok := range map[string]bool{"https://docs.google.com/x": true, "http://docs.google.com/x": false, "https://docs.google.com.evil.example/": false,
		"https://docs.google.com:444/": false, "https://a@docs.google.com/": false} {
		if u, _ := url.Parse(s); oldHost(u) != ok {
			t.Errorf("link %s", s)
		}
	}
	for s, ok := range map[string]bool{"https://doc-0.googleusercontent.com/x": true, "https://evilgoogle.com/": false, "http://a.google.com/": false} {
		if u, _ := url.Parse(s); oldNext(u) != ok {
			t.Errorf("redirect %s", s)
		}
	}
}

func TestSharedDrives(t *testing.T) {
	g := anaDomain()
	g.users[1]["suspended"] = true
	person := func(mail, role string) obj { return obj{"type": "user", "role": role, "emailAddress": mail} }
	ana := g.accounts["ana@x.com"]
	ana.content["t1"] = "team"
	g.drives = []fakeDrive{
		{id: "D1", name: "Team", readers: []string{"ana@x.com"}, files: []obj{file("td", "Dir", folderType, "D1"), file("t1", "t.txt", "text/plain", "td", "size", "4")},
			members: []obj{person("out@y.com", "organizer"), person("bo@x.com", "organizer"), {"type": "group", "role": "organizer", "emailAddress": "g@x.com"}, person("ana@x.com", "reader")}},
		{id: "D2", name: "team", readers: []string{"ana@x.com"}},
		{id: "D3", name: "Closed"},
	}
	r, c := setup(t, g)
	o := Options{Admin: "room@x.com", SharedDrives: true}
	res, err := Backup(context.Background(), r, c, o)
	if err != nil {
		t.Fatal(err)
	}
	// D2 has no member the console could use, and room is not one.
	team := "Team [" + idHash("D1") + "]"
	fs := listFiles(t, r, res.Snapshot)
	want(t, fs, "Shared drives/"+team+"/Dir/t.txt", "team")
	if !slices.Equal(res.Drives, []string{team}) || len(res.Snapshot.Stats.Errors) != 2 || !strings.Contains(res.Snapshot.Stats.Errors[0], "add one as a member") {
		t.Errorf("drives %v errors %v", res.Drives, res.Snapshot.Stats.Errors)
	}
	// D1 cannot be read any more: its last state stays; D2 can.
	g.mu.Lock()
	g.drives[0].readers, g.drives[1].readers = nil, []string{"room@x.com"}
	g.mu.Unlock()
	o.Parent, o.SharedDriveIDs = res.Snapshot, []string{"D1", "D2", "D9"}
	res, err = Backup(context.Background(), r, c, o)
	if err != nil {
		t.Fatal(err)
	}
	want(t, listFiles(t, r, res.Snapshot), "Shared drives/"+team+"/Dir/t.txt", "team")
	if e := strings.Join(res.Snapshot.Stats.Errors, "\n"); !strings.Contains(e, "D9: no such shared drive") || strings.Contains(e, "Closed") {
		t.Errorf("errors %s", e)
	}
}

func TestCalendarAndContacts(t *testing.T) {
	g := anaDomain()
	at := func(s string) obj { return obj{"dateTime": s, "timeZone": "Europe/Belgrade"} }
	ana := g.accounts["ana@x.com"]
	ana.calendars = []obj{
		{"id": "c1", "summary": "Ana", "accessRole": "owner", "defaultReminders": []obj{{"method": "popup", "minutes": 10}}},
		{"id": "c2", "summary": "Others", "accessRole": "reader"},
	}
	ana.events = map[string][]obj{"c1": {
		{"id": "e1", "iCalUID": "u1@google.com", "status": "confirmed", "updated": "2026-01-01T00:00:00Z", "summary": "Weekly", "start": at("2026-03-02T09:00:00+01:00"), "end": at("2026-03-02T10:00:00+01:00"),
			"recurrence": []string{"RRULE:FREQ=WEEKLY;BYDAY=MO", "X-EVIL:1", "RDATE:1\r\nX-EVIL:2"}, "reminders": obj{"useDefault": true},
			"organizer": obj{"email": "ana@x.com\r\nX-EVIL:3"}, "hangoutLink": "https://meet.google.com/abc",
			"attendees": []obj{{"email": "bo@x.com", "displayName": "Bo; B", "responseStatus": "accepted", "optional": true}}},
		{"id": "e1_1", "status": "cancelled", "recurringEventId": "e1", "originalStartTime": at("2026-04-06T09:00:00+02:00"), "updated": "2026-01-02T00:00:00Z"},
		{"id": "e1_2", "iCalUID": "u1@google.com", "status": "confirmed", "recurringEventId": "e1", "originalStartTime": at("2026-04-13T09:00:00+02:00"), "updated": "2026-01-03T00:00:00Z",
			"summary": "Weekly moved", "start": at("2026-04-13T11:00:00+02:00"), "end": at("2026-04-13T12:00:00+02:00")},
		{"id": "e2", "status": "tentative", "updated": "2026-01-01T00:00:00Z", "summary": "Holiday, all", "start": obj{"date": "2026-05-01"}, "end": obj{"date": "2026-05-02"}},
		{"id": "e3", "status": "cancelled"},
		{"id": "e4", "status": "confirmed", "summary": "Bad", "start": obj{"dateTime": "99999-01-01"}, "end": obj{}},
	}}
	ana.groups = []obj{{"resourceName": "contactGroups/7", "name": "Friends, old", "groupType": "USER_CONTACT_GROUP"}, {"resourceName": "contactGroups/myContacts", "name": "myContacts", "groupType": "SYSTEM_CONTACT_GROUP"}}
	member := func(id string) obj { return obj{"contactGroupMembership": obj{"contactGroupResourceName": id}} }
	ana.people = []obj{{"resourceName": "people/1", "metadata": obj{"sources": []obj{{"type": "CONTACT", "updateTime": "2026-01-01T00:00:00.123456Z"}}},
		"names": []obj{{"displayName": "Žika Žikić", "familyName": "Žikić", "givenName": "Žika"}}, "emailAddresses": []obj{{"value": "z@y.com", "type": "work"}},
		"phoneNumbers": []obj{{"value": "+381 11", "type": "mobile"}}, "birthdays": []obj{{"date": obj{"month": 5, "day": 1}}},
		"memberships": []obj{member("contactGroups/7"), member("contactGroups/myContacts")}}, {"resourceName": "people/2", "birthdays": []obj{{"date": obj{"year": 1e30, "month": 99999999999, "day": 1}}}}}
	r, c := setup(t, g)
	o := Options{Admin: "ana@x.com", Calendar: true, Users: []string{"ana@x.com"}}
	res, err := Backup(context.Background(), r, c, o)
	if err != nil {
		t.Fatal(err)
	}
	if e := res.Snapshot.Stats.Errors; len(e) != 1 || !strings.Contains(e[0], "time that cannot be read") {
		t.Errorf("errors %v", e)
	}
	fs := listFiles(t, r, res.Snapshot)
	weekly := "ana@x.com/Calendar/Ana/2026-03-02 0800 Weekly [" + idHash("e1") + "].ics"
	want(t, fs, weekly, "")
	ics := strings.ReplaceAll(fs[weekly], "\r\n ", "")
	for _, l := range []string{"UID:u1@google.com", "DTSTART;TZID=Europe/Belgrade:20260302T090000", "RRULE:FREQ=WEEKLY;BYDAY=MO", "EXDATE;TZID=Europe/Belgrade:20260406T090000",
		"RECURRENCE-ID;TZID=Europe/Belgrade:20260413T090000", "DTSTART;TZID=Europe/Belgrade:20260413T110000", icsZone + ":Europe/Belgrade", icsLocalStart + ":20260302T090000",
		"TRIGGER:-PT10M", `DESCRIPTION:Conference:\nhttps://meet.google.com/abc`, `ATTENDEE;CN="Bo; B";ROLE=OPT-PARTICIPANT;PARTSTAT=ACCEPTED:mailto:bo@x.com`} {
		if !strings.Contains(ics, "\r\n"+l+"\r\n") {
			t.Errorf("%s missing in\n%s", l, ics)
		}
	}
	if strings.Contains(ics, "\nX-EVIL") || strings.Count(ics, "UID:u1@") != 2 {
		t.Errorf("lines from outside:\n%s", ics)
	}
	hol := fs["ana@x.com/Calendar/Ana/2026-05-01 Holiday, all ["+idHash("e2")+"].ics"]
	if !strings.Contains(hol, "DTSTART;VALUE=DATE:20260501\r\n") || !strings.Contains(hol, `SUMMARY:Holiday\, all`) {
		t.Errorf("all-day event %q", hol)
	}
	card := fs["ana@x.com/Contacts/Žika Žikić ["+idHash("people/1")+"].vcf"]
	for _, l := range []string{"N:Žikić;Žika;;;", "EMAIL;TYPE=INTERNET,WORK,PREF:z@y.com", "TEL;TYPE=CELL:+381 11", "BDAY:--05-01", `CATEGORIES:Friends\, old`} {
		if !strings.Contains(card, "\r\n"+l+"\r\n") {
			t.Errorf("%s missing in\n%s", l, card)
		}
	}
	want(t, fs, "ana@x.com/Contacts/(no name) ["+idHash("people/2")+"].vcf", "")
	if _, ok := fs["ana@x.com/Calendar/Others/"]; ok {
		t.Error("a calendar of somebody else")
	}

	// A changed occurrence changes the file of its series, nothing else.
	g.mu.Lock()
	ana.events["c1"][2]["updated"] = "2026-02-01T00:00:00Z"
	g.mu.Unlock()
	o.Parent = res.Snapshot
	res, err = Backup(context.Background(), r, c, o)
	if err != nil {
		t.Fatal(err)
	}
	if s := res.Snapshot.Stats; s.FilesChanged != 1 || s.FilesNew != 0 {
		t.Errorf("stats %+v", s)
	}
}

func TestThrottledAndPageLoop(t *testing.T) {
	g := anaDomain()
	r, c := setup(t, g)
	n := 0
	g.hook = func(w http.ResponseWriter, r *http.Request, user string) bool {
		if n++; n%3 == 0 {
			apiError(w, []int{403, 429}[n%2], "rateLimitExceeded", "slow down")
			return true
		}
		return false
	}
	o := Options{Admin: "ana@x.com", Gmail: true}
	res, err := Backup(context.Background(), r, c, o)
	if err != nil || len(res.Snapshot.Stats.Errors) != 0 {
		t.Fatalf("%v %+v", err, res)
	}
	if n, _ := c.Throttled(); n == 0 {
		t.Error("not throttled")
	}
	old := maxPages
	maxPages = 20
	t.Cleanup(func() { maxPages = old })
	k := 0
	g.mu.Lock()
	g.hook = func(w http.ResponseWriter, r *http.Request, user string) bool {
		if user == "ana@x.com" && r.URL.Path == "/gmail/v1/users/me/messages" {
			k++
			_ = json.NewEncoder(w).Encode(obj{"messages": []obj{{"id": "m1"}}, "nextPageToken": fmt.Sprint(k % 2)})
			return true
		}
		return false
	}
	g.mu.Unlock()
	o.Parent = res.Snapshot
	res, err = Backup(context.Background(), r, c, o)
	if err != nil {
		t.Fatal(err)
	}
	if e := res.Snapshot.Stats.Errors; len(e) != 1 || !strings.Contains(e[0], "more than 20 pages") {
		t.Errorf("errors %v", e)
	}
	if res.Snapshot.Stats.Files != 7 { // everything kept
		t.Errorf("stats %+v", res.Snapshot.Stats)
	}
}

func TestManyAccounts(t *testing.T) {
	g := &fakeGoogle{accounts: map[string]*fakeAccount{}}
	for i := range 20 {
		mail := fmt.Sprintf("u%02d@x.com", i)
		g.users = append(g.users, domainUser(mail))
		a := &fakeAccount{labels: []obj{gmailLabel("INBOX", "INBOX")}, root: "r", content: map[string]string{}}
		for k := range 10 {
			id := fmt.Sprintf("%d-%d", i, k)
			a.messages = append(a.messages, fakeMessage{id, "Subject: " + id + "\r\n\r\n" + strings.Repeat(id, 1000), day, []string{"INBOX"}})
			a.files = append(a.files, file("f"+id, id+".txt", "text/plain", "r"))
			a.content["f"+id] = "file " + id
		}
		g.accounts[mail] = a
	}
	r, c := setup(t, g)
	res, err := Backup(context.Background(), r, c, Options{Admin: "u00@x.com", Gmail: true, Drive: true})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.IsSorted(res.Accounts) || len(res.Accounts) != 20 || res.Snapshot.Stats.Files != 400 || len(res.Snapshot.Stats.Errors) != 0 {
		t.Errorf("accounts %v stats %+v", res.Accounts, res.Snapshot.Stats)
	}
	fs := listFiles(t, r, res.Snapshot)
	want(t, fs, "u07@x.com/Drive/7-3.txt", "file 7-3")
	want(t, fs, "u19@x.com/Gmail/Inbox/2025-12-24 0000 19-9 ["+idHash("19-9")+"].eml", "Subject: 19-9\r\n\r\n"+strings.Repeat("19-9", 1000))
}

func TestHostileAnswers(t *testing.T) {
	g := anaDomain()
	ana := g.accounts["ana@x.com"]
	ana.labels = []obj{gmailLabel("INBOX", "INBOX"), gmailLabel("Label_1", "../.."), gmailLabel("Label_2", "CON/"+strings.Repeat("x/", 10000)), gmailLabel("Label_3", "work"), gmailLabel("Label_4", "Work"), gmailLabel("Label_5", "\x00Inbox")}
	ana.messages = []fakeMessage{{"../../x", "Subject: ..\r\n\r\nx", 1 << 62, []string{"INBOX", "Label_1", "Label_2", "Label_3", "Label_4", "Label_5"}}}
	ana.files = []obj{file("a", "..", folderType, "b", "modifiedTime", "9999-12-31T23:59:59-10:00"), file("b", "CON", folderType, "a"), file("self", "self", folderType, "self"),
		file("h", "huge", "text/plain", "a", "size", "99999999999999999999"), file("n", "neg", "text/plain", "root1", "size", "-1"), file("root1", "root", folderType, "a")}
	ana.content["h"], ana.content["n"] = "h", "n"
	parent := "root1"
	for i := range 10000 {
		id := fmt.Sprintf("deep%05d", i)
		ana.files = append(ana.files, file(id, "d", folderType, parent))
		parent = id
	}
	ana.files = append(ana.files, file("leaf", "leaf.txt", "text/plain", parent, "size", "4"))
	ana.content["leaf"] = "leaf"
	ana.calendars = []obj{{"id": "../../c", "summary": "..", "accessRole": "owner"}}
	r, c := setup(t, g)
	g.hook = func(w http.ResponseWriter, r *http.Request, user string) bool {
		if user == "ana@x.com" && r.URL.Path == "/drive/v3/files" {
			_ = json.NewEncoder(w).Encode(obj{"files": ana.files})
			return true
		}
		return false
	}
	res, err := Backup(context.Background(), r, c, Options{Admin: "ana@x.com", Users: []string{"ana@x.com"}, Gmail: true, Drive: true, Calendar: true})
	if err != nil {
		t.Fatal(err)
	}
	leaf, folders := 0, 0
	for p, v := range listFiles(t, r, res.Snapshot) {
		if strings.HasSuffix(p, "/leaf.txt") && v == "leaf" {
			leaf++
		}
		if strings.Contains(p, "/Drive/") && strings.HasSuffix(p, "/") {
			folders++
		}
	}
	if leaf != 1 || folders < 10000 {
		t.Errorf("leaf %d folders %d", leaf, folders)
	}
	if len(res.Snapshot.Stats.Errors) != 0 {
		t.Errorf("errors %v", res.Snapshot.Stats.Errors)
	}
}

func TestRawMessage(t *testing.T) {
	read := func(s string) (string, *rawMessage, error) {
		m := newRawMessage(strings.NewReader(s))
		b, err := io.ReadAll(m)
		return string(b), m, err
	}
	for in, want := range map[string]string{
		`{"raw":"aGk","internalDate":"1766534400000"}`:                                                 "hi",
		`{"internalDate":"1766534400000", "raw" : "aGk="}`:                                             "hi",
		`{"x":{"raw":["}\"",1]},"n":-1.5e3,"t":true,"internalDate":"1766534400000","raw":"aGk\u003d"}`: "hi",
		`{"internalDate":"1766534400000","raw":"-_-_\/w","z":[]}`:                                      "\xfb\xff\xbf\xff",
	} {
		got, m, err := read(in)
		if err != nil || got != want || m.date.UnixMilli() != day {
			t.Errorf("%s: %q %v %v", in, got, m.date, err)
		}
	}
	for _, in := range []string{"", "[]", "{}", `{"raw":""}`, `{"raw":"aGk`, `{"raw":"aGk"`, `{"raw":"a"}`, `{"raw":"a=b="}`, `{"raw":"a b"}`, `{"raw":1}`,
		`{"raw":"aGk","raw":"aGk"}`, `{"` + strings.Repeat("k", 1000) + `":1}`, `{"x":` + strings.Repeat("[", 100000)} {
		if got, _, err := read(in); err == nil {
			t.Errorf("%.40s accepted: %q", in, got)
		}
	}
	old := maxMessage
	maxMessage = 100
	defer func() { maxMessage = old }()
	if _, _, err := read(`{"raw":"` + strings.Repeat("aGkh", 100) + `"}`); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Errorf("size: %v", err)
	}
	for in, want := range map[string]string{
		"Subject: =?utf-8?q?broken\r\n\r\n":                    "=?utf-8?q?broken",
		"Subject: =?x-none?q?a?=\r\n":                          "=?x-none?q?a?=",
		"X: 1\r\n Subject: no\r\nSUBJECT:a\r\n\tb\r\nY: 2\r\n": "a b",
		"":              "",
		"Subject: \xff": " ",
	} {
		if got := headerSubject([]byte(in)); got != want {
			t.Errorf("subject of %q: %q", in, got)
		}
	}
}

// A download that is cut off fails its item instead of asking for more data
// without end.
func TestCutOffDownload(t *testing.T) {
	g := anaDomain()
	r, c := setup(t, g)
	g.hook = func(w http.ResponseWriter, r *http.Request, user string) bool {
		if r.URL.Path == "/drive/v3/files/f1" {
			w.Header().Set("Content-Length", "500")
			_, _ = io.WriteString(w, "part")
			return true
		}
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	res, err := Backup(ctx, r, c, Options{Admin: "ana@x.com", Users: []string{"ana@x.com"}, Drive: true})
	if err != nil {
		t.Fatal(err)
	}
	if e := strings.Join(res.Snapshot.Stats.Errors, "\n"); !strings.Contains(e, "a.txt: "+errCutOff.Error()) {
		t.Errorf("errors %s", e)
	}
}

func TestCancelled(t *testing.T) {
	g := anaDomain()
	r, c := setup(t, g)
	ctx, cancel := context.WithCancel(context.Background())
	g.hook = func(w http.ResponseWriter, r *http.Request, user string) bool {
		if strings.HasPrefix(r.URL.Path, "/gmail/v1/users/me/messages/") {
			cancel()
		}
		return false
	}
	if _, err := Backup(ctx, r, c, Options{Admin: "ana@x.com", Gmail: true}); !errors.Is(err, context.Canceled) {
		t.Errorf("err %v", err)
	}
}
