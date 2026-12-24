package gws

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
)

// rstGoogle is a domain that takes what a restore adds and keeps it. Every
// request it knows is one of rstAllowed; others fail the test.
type rstGoogle struct {
	t *testing.T

	mu        sync.Mutex
	noScope   map[string]bool
	calls     []string
	labels    map[string]string // ID -> user and name
	mails     []rstMail
	files     map[string]*rstFile // by ID
	sessions  map[string]*rstFile
	calendars map[string]string
	events    map[string][]map[string]any
	ids       int
	location  string // instead of the session address
	// hook may answer a request itself (true).
	hook func(w http.ResponseWriter, r *http.Request) bool
}

type rstMail struct {
	user, raw string
	labels    []string
}

type rstFile struct {
	ID, Name, MimeType, ModifiedTime string
	Parents                          []string
	user                             string
	data                             []byte
	size                             int
}

var rstAllowed = regexp.MustCompile(`^(POST /token|GET /gmail/v1/users/[^/]+/labels|POST /gmail/v1/users/[^/]+/labels|POST /upload/gmail/v1/users/[^/]+/messages|` +
	`GET /drive/v3/files/[^/]+|POST /drive/v3/files|POST /upload/drive/v3/files|PUT /upload/drive/v3/files|POST /calendar/v3/calendars|POST /calendar/v3/calendars/[^/]+/events)$`)

func newRstGoogle(t *testing.T) *rstGoogle {
	g := &rstGoogle{t: t, noScope: map[string]bool{}, labels: map[string]string{"INBOX": "* INBOX", "L1": "ana@x.com Work"},
		files: map[string]*rstFile{}, sessions: map[string]*rstFile{}, calendars: map[string]string{}, events: map[string][]map[string]any{}}
	fakeHosts(t, g)
	old := gmailUnits
	gmailUnits = 1e9
	t.Cleanup(func() { gmailUnits = old })
	return g
}

func (g *rstGoogle) set(f func()) { g.mu.Lock(); f(); g.mu.Unlock() }

func rstRefuse(w http.ResponseWriter, status int, reason string) {
	w.WriteHeader(status)
	fmt.Fprintf(w, `{"error":{"code":%d,"message":"no","errors":[{"reason":%q}]}}`, status, reason)
}

func (g *rstGoogle) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	call := r.Method + " " + r.URL.Path
	g.calls = append(g.calls, call)
	if !rstAllowed.MatchString(call) {
		g.t.Errorf("a request the restore must not make: %s", call)
	}
	if r.URL.Path == "/token" {
		b, _ := base64.RawURLEncoding.DecodeString(strings.Split(r.FormValue("assertion"), ".")[1])
		var c struct{ Sub, Scope string }
		_ = json.Unmarshal(b, &c)
		if g.noScope[c.Scope] {
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprint(w, `{"error":"unauthorized_client","error_description":"Client is unauthorized"}`)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": c.Sub + " " + c.Scope, "expires_in": 3600})
		return
	}
	if g.hook != nil && g.hook(w, r) {
		return
	}
	if r.Method == http.MethodPut {
		g.put(w, r)
		return
	}
	user, scope, _ := strings.Cut(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), " ")
	want := func(s string) {
		if scope != s {
			g.t.Errorf("%s with the scope %q", call, scope)
		}
	}
	body := func() map[string]any {
		var b map[string]any
		if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
			g.t.Errorf("%s: %v", call, err)
		}
		return b
	}
	g.ids++
	switch p := r.URL.Path; {
	case strings.HasSuffix(p, "/labels") && r.Method == http.MethodGet:
		want(ScopeRestoreLabels)
		var ls []map[string]string
		for id, n := range g.labels {
			if u, name, _ := strings.Cut(n, " "); u == user || u == "*" {
				ls = append(ls, map[string]string{"id": id, "name": name})
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"labels": ls})
	case strings.HasSuffix(p, "/labels"):
		want(ScopeRestoreLabels)
		name := user + " " + body()["name"].(string)
		for _, n := range g.labels {
			if strings.EqualFold(n, name) {
				rstRefuse(w, http.StatusConflict, "aborted")
				return
			}
		}
		id := fmt.Sprintf("Label_%d", g.ids)
		g.labels[id] = name
		_ = json.NewEncoder(w).Encode(map[string]string{"id": id})
	case strings.HasPrefix(p, "/upload/gmail/"):
		want(ScopeRestoreGmail)
		if r.URL.Query().Get("internalDateSource") != "dateHeader" {
			g.t.Error("the date of the message is not kept")
		}
		_, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		mr := multipart.NewReader(r.Body, params["boundary"])
		var meta struct{ LabelIds []string }
		part, err := mr.NextRawPart()
		if err == nil {
			err = json.NewDecoder(part).Decode(&meta)
		}
		if err == nil {
			part, err = mr.NextRawPart()
		}
		if err != nil {
			rstRefuse(w, http.StatusBadRequest, "badRequest")
			return
		}
		raw, _ := io.ReadAll(part)
		m := rstMail{user: user, raw: string(raw)}
		for _, id := range meta.LabelIds {
			_, name, _ := strings.Cut(g.labels[id], " ")
			m.labels = append(m.labels, name)
		}
		slices.Sort(m.labels)
		g.mails = append(g.mails, m)
		fmt.Fprint(w, `{"id":"m"}`)
	case p == "/drive/v3/files/generateIds":
		want(ScopeRestoreDrive)
		var ids []string
		for i := range 100 {
			ids = append(ids, fmt.Sprintf("file-%d-%d", g.ids, i))
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ids": ids})
	case r.Method == http.MethodGet:
		f := g.files[strings.TrimPrefix(p, "/drive/v3/files/")]
		if f == nil {
			rstRefuse(w, http.StatusNotFound, "notFound")
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"id": f.ID, "size": strconv.Itoa(len(f.data))})
	case strings.HasSuffix(p, "/drive/v3/files"):
		want(ScopeRestoreDrive)
		f := &rstFile{user: user}
		if err := json.NewDecoder(r.Body).Decode(f); err != nil {
			g.t.Error(err)
		}
		if g.files[f.ID] != nil {
			rstRefuse(w, http.StatusConflict, "fileIdInUse")
			return
		}
		if !strings.HasPrefix(p, "/upload") {
			g.files[f.ID] = f
			fmt.Fprintf(w, `{"id":%q}`, f.ID)
			return
		}
		f.size, _ = strconv.Atoi(r.Header.Get("X-Upload-Content-Length"))
		id := fmt.Sprintf("up%d", g.ids)
		g.sessions[id] = f
		loc := "http://" + r.Host + "/upload/drive/v3/files?uploadType=resumable&upload_id=" + id
		if g.location != "" {
			loc = g.location
		}
		w.Header().Set("Location", loc)
	case p == "/calendar/v3/calendars":
		want(ScopeRestoreCalendar)
		id := fmt.Sprintf("c%d@group.calendar.google.com", g.ids)
		g.calendars[id] = user + " " + body()["summary"].(string)
		fmt.Fprintf(w, `{"id":%q}`, id)
	default:
		want(ScopeRestoreCalendar)
		if r.URL.Query().Get("sendUpdates") != "none" {
			g.t.Error("an event that sends mails")
		}
		id := strings.Split(p, "/")[4]
		ev := body()
		for _, have := range g.events[id] {
			if have["id"] == ev["id"] {
				rstRefuse(w, http.StatusConflict, "duplicate")
				return
			}
		}
		g.events[id] = append(g.events[id], ev)
		fmt.Fprint(w, `{}`)
	}
}

func (g *rstGoogle) put(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "" {
		g.t.Error("the token went to an upload address")
	}
	id := r.URL.Query().Get("upload_id")
	f := g.sessions[id]
	if f == nil {
		rstRefuse(w, http.StatusNotFound, "notFound")
		return
	}
	b, _ := io.ReadAll(r.Body)
	if cr := r.Header.Get("Content-Range"); len(b) > 0 {
		var from, to, size int
		if _, err := fmt.Sscanf(cr, "bytes %d-%d/%d", &from, &to, &size); err != nil || from != len(f.data) || to-from+1 != len(b) || size != f.size ||
			len(b)%rstUploadUnit != 0 && to+1 != size {
			g.t.Errorf("part %q of %d bytes, %d are there", cr, len(b), len(f.data))
			rstRefuse(w, http.StatusBadRequest, "badRequest")
			return
		}
		f.data = append(f.data, b...)
	}
	if len(f.data) == f.size {
		g.files[f.ID] = f
		delete(g.sessions, id)
		fmt.Fprintf(w, `{"id":%q}`, f.ID)
		return
	}
	if len(f.data) > 0 {
		w.Header().Set("Range", fmt.Sprintf("bytes=0-%d", len(f.data)-1))
	}
	w.WriteHeader(http.StatusPermanentRedirect)
}

// path is where a file is in Drive.
func (g *rstGoogle) path(f *rstFile) string {
	if len(f.Parents) == 0 {
		return f.user + ":" + f.Name
	}
	return g.path(g.files[f.Parents[0]]) + "/" + f.Name
}

func (g *rstGoogle) paths() map[string]*rstFile {
	out := map[string]*rstFile{}
	for _, f := range g.files {
		out[g.path(f)] = f
	}
	return out
}

func (g *rstGoogle) count(call string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	n := 0
	for _, c := range g.calls {
		if strings.HasPrefix(c, call) {
			n++
		}
	}
	return n
}

var rstTestTime = time.Date(2026, 12, 24, 10, 30, 0, 0, time.UTC)

const rstTestName = "Restored by BackupZit 2026-12-24 1030"

// rstBackup is a repository with one snapshot of these files; a path that
// ends with "/" is an empty folder.
func rstBackup(t *testing.T, files map[string]string) (*repo.Repository, *repo.Snapshot) {
	t.Helper()
	ctx := context.Background()
	be, err := backend.OpenLocal(filepath.Join(t.TempDir(), "repo"))
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Init(ctx, be)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	var tree func(at string) repo.ID
	tree = func(at string) repo.ID {
		var tr repo.Tree
		dirs := map[string]bool{}
		for p, data := range files {
			rest, ok := strings.CutPrefix(p, at)
			if !ok || rest == "" {
				continue
			}
			name, _, dir := strings.Cut(rest, "/")
			if dir {
				if !dirs[name] {
					dirs[name] = true
					id := tree(at + name + "/")
					tr.Nodes = append(tr.Nodes, repo.Node{Name: name, Type: repo.NodeDir, Subtree: &id})
				}
				continue
			}
			n := repo.Node{Name: name, Type: repo.NodeFile, Size: uint64(len(data)), ModTime: time.Date(2025, 3, 4, 5, 6, 7, 0, time.UTC)}
			for b := []byte(data); len(b) > 0; {
				part := b[:min(len(b), 300<<10)]
				id, _, err := r.SaveBlob(ctx, repo.DataBlob, part)
				if err != nil {
					t.Fatal(err)
				}
				n.Content, b = append(n.Content, id), b[len(part):]
			}
			tr.Nodes = append(tr.Nodes, n)
		}
		tr.Sort()
		id, err := r.SaveTree(ctx, &tr)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	sn := &repo.Snapshot{Time: rstTestTime, Hostname: "gws-x.com", Tree: tree(""), Tags: []string{"gws"}}
	if err := r.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	return r, sn
}

func rstClient(t *testing.T) *Client {
	k, err := ParseKey(testKey(t))
	if err != nil {
		t.Fatal(err)
	}
	return NewClient(k)
}

func rstRunTest(t *testing.T, files map[string]string, dest string, paths ...string) (*RestoreResult, error) {
	t.Helper()
	r, sn := rstBackup(t, files)
	return Restore(context.Background(), r, sn, rstClient(t), RestoreOptions{Paths: paths, Destination: dest, Now: rstTestTime})
}

func rstClean(t *testing.T, res *RestoreResult, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Errors) > 0 || res.Done != res.Total || res.Total == 0 {
		t.Fatalf("%d of %d, errors %q", res.Done, res.Total, res.Errors)
	}
}

const rstEML = "Date: Tue, 04 Mar 2025 05:06:07 +0000\r\nSubject: hello\r\n\r\nbody\r\n"

func TestRestoreGmail(t *testing.T) {
	g := newRstGoogle(t)
	g.labels["old"] = "ana@x.com " + rstTestName // a restore in the same minute
	big := rstEML + strings.Repeat("0123456789abcde\n", (rstSmallMessage+1000)/16)
	name := "2025-03-04 0506 hello [ab12cd].eml"
	res, err := rstRunTest(t, map[string]string{
		"ana@x.com/Gmail/Inbox/" + name:                        rstEML,
		"ana@x.com/Gmail/Work/Clients/" + name:                 rstEML,
		"ana@x.com/Gmail/Sent/" + name:                         rstEML, // not chosen
		"ana@x.com/Gmail/Inbox/2025-03-04 0507 big [ff].eml":   big,
		"ana@x.com/Gmail/Inbox/2025-03-04 0508 bad [ee].eml":   "",
		"ana@x.com/Gmail/Work/Clients/2025 other [ab12ce].eml": rstEML + "2",
	}, "", "ana@x.com/Gmail/Inbox", "ana@x.com/Gmail/Work")
	if err != nil {
		t.Fatal(err)
	}
	if res.Total != 4 || res.Done != 3 || len(res.Errors) != 1 || !strings.Contains(res.Errors[0], "bad [ee].eml: the message is empty") {
		t.Fatalf("%+v", res)
	}
	root := rstTestName + " (2)"
	if len(g.mails) != 3 {
		t.Fatalf("%d messages", len(g.mails))
	}
	for _, m := range g.mails {
		want := []string{root, root + "/Inbox"}
		switch m.raw {
		case rstEML:
			want = append(want, root+"/Work/Clients")
		case rstEML + "2":
			want = []string{root, root + "/Work/Clients"}
		case big:
		default:
			t.Errorf("a message of %d bytes was changed", len(m.raw))
		}
		if m.user != "ana@x.com" || !slices.Equal(m.labels, want) {
			t.Errorf("labels %q, want %q", m.labels, want)
		}
	}
	if len(res.Places) != 1 || !strings.Contains(res.Places[0], root) {
		t.Errorf("places %q", res.Places)
	}
}

func TestRestoreGmailWithoutLabels(t *testing.T) {
	g := newRstGoogle(t)
	g.noScope[ScopeRestoreLabels] = true
	res, err := rstRunTest(t, map[string]string{"ana@x.com/Gmail/Inbox/a [1].eml": rstEML, "bob@x.com/Gmail/Inbox/b [2].eml": rstEML}, "",
		"ana@x.com", "bob@x.com")
	if err != nil || res.Done != 2 || len(res.Errors) != 1 || !strings.Contains(res.Errors[0], ScopeRestoreLabels) {
		t.Fatalf("%+v %v", res, err)
	}
	for _, m := range g.mails {
		if len(m.labels) > 0 {
			t.Errorf("labels %q", m.labels)
		}
	}
}

// A lost answer: the message is sent again, twice rather than not at all.
func TestRestoreGmailLostAnswer(t *testing.T) {
	g := newRstGoogle(t)
	lost := false
	g.hook = func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasPrefix(r.URL.Path, "/upload/gmail") && !lost {
			lost = true
			panic(http.ErrAbortHandler)
		}
		return false
	}
	res, err := rstRunTest(t, map[string]string{"ana@x.com/Gmail/Inbox/a [1].eml": rstEML}, "", "ana@x.com")
	rstClean(t, res, err)
	if !lost || len(g.mails) != 1 {
		t.Errorf("%d messages", len(g.mails))
	}
}

func rstBig(n int) string {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i * i >> 7)
	}
	return string(b)
}

func rstSmallParts(t *testing.T) {
	old := rstPartSize
	rstPartSize = 2 * rstUploadUnit
	t.Cleanup(func() { rstPartSize = old })
}

func TestRestoreDrive(t *testing.T) {
	rstSmallParts(t)
	g := newRstGoogle(t)
	g.files["other"] = &rstFile{ID: "other", user: "ana@x.com", Name: rstTestName} // stays as it is
	big := rstBig(5*rstUploadUnit + 77)
	drops := 0
	g.hook = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPut || r.ContentLength <= 0 || r.Header.Get("Content-Range") == "" {
			return false
		}
		switch drops++; drops {
		case 2: // the connection breaks after half of the part arrived
			for _, f := range g.sessions {
				if f.Name == "big.bin" {
					b := make([]byte, rstUploadUnit)
					_, _ = io.ReadFull(r.Body, b)
					f.data = append(f.data, b...)
				}
			}
			panic(http.ErrAbortHandler)
		case 4:
			rstRefuse(w, http.StatusServiceUnavailable, "backendError")
			return true
		}
		return false
	}
	res, err := rstRunTest(t, map[string]string{"ana@x.com/Drive/A/B/big.bin": big, "ana@x.com/Drive/A/not chosen": "x"}, "", "ana@x.com/Drive/A/B")
	rstClean(t, res, err)
	if drops < 5 {
		t.Errorf("only %d parts", drops)
	}
	f := g.paths()["ana@x.com:"+rstTestName+"/A/B/big.bin"]
	if f == nil || string(f.data) != big || f.ModifiedTime != "2025-03-04T05:06:07.000Z" {
		t.Fatalf("big.bin is not as it was: %v", g.paths())
	}
	if res.Bytes != uint64(len(big)) {
		t.Errorf("%d bytes counted", res.Bytes)
	}

	g.hook = nil
	res, err = rstRunTest(t, map[string]string{"ana@x.com/Drive/empty/": "", "ana@x.com/Drive/zero": "", "ana@x.com/Drive/a.docx": "doc", "ana@x.com/Drive/x.txt": "x"}, "", "ana@x.com/Drive")
	rstClean(t, res, err)
	for _, want := range []string{"/empty", "/zero", "/a.docx", "/x.txt"} {
		if g.paths()["ana@x.com:"+rstTestName+want] == nil {
			t.Errorf("%s is missing", want)
		}
	}
	if f := g.paths()["ana@x.com:"+rstTestName+"/a.docx"]; f != nil && f.MimeType != rstOfficeTypes[".docx"] {
		t.Errorf("type %q", f.MimeType)
	}
}

func TestRestoreDriveSessionLost(t *testing.T) {
	rstSmallParts(t)
	for name, c := range map[string]struct {
		at       int // the part
		finished bool
	}{"in the middle": {2, false}, "after the last answer was lost": {3, true}} {
		t.Run(name, func(t *testing.T) {
			g := newRstGoogle(t)
			parts, lost := 0, false
			g.hook = func(w http.ResponseWriter, r *http.Request) bool {
				if r.Method != http.MethodPut || lost {
					return false
				}
				if parts++; parts == c.at {
					lost = true
					for id, f := range g.sessions {
						if c.finished {
							b, _ := io.ReadAll(r.Body)
							f.data = append(f.data, b...)
							g.files[f.ID] = f
						}
						delete(g.sessions, id)
					}
					panic(http.ErrAbortHandler)
				}
				return false
			}
			data := rstBig(5 * rstUploadUnit)
			res, err := rstRunTest(t, map[string]string{"ana@x.com/Drive/f": data}, "", "ana@x.com/Drive/f")
			rstClean(t, res, err)
			n := 0
			for _, f := range g.files {
				if f.Name == "f" {
					if n++; string(f.data) != data {
						t.Error("the file is not as it was")
					}
				}
			}
			if !lost || n != 1 || res.Bytes != uint64(len(data)) {
				t.Errorf("%d files, %d bytes", n, res.Bytes)
			}
		})
	}
}

func TestRestoreHostileSessionAddress(t *testing.T) {
	g := newRstGoogle(t)
	host := strings.TrimPrefix(DriveURL, "http://")
	for _, loc := range []string{"https://evil.example/upload/drive/v3/files?upload_id=1", "http://evil.example/upload/drive/v3/files?upload_id=1",
		"http://" + host + "/drive/v3/files/victim?upload_id=1", "http://" + host + "/upload/drive/v3/files/victim?upload_id=1", "http://" + host + "/upload/drive/v3/files",
		"http://" + host + "/upload/drive/v3/files/../../../../drive/v3/files/victim?upload_id=1", "http://u:p@" + host + "/upload/drive/v3/files?upload_id=1", "/upload/drive/v3/files?upload_id=1", "::"} {
		g.set(func() { g.location = loc })
		res, err := rstRunTest(t, map[string]string{"ana@x.com/Drive/f": "x"}, "", "ana@x.com/Drive")
		if err != nil || res.Done != 0 || len(res.Errors) != 1 || !strings.Contains(res.Errors[0], "upload address") || strings.Contains(res.Errors[0], "evil") {
			t.Errorf("%s: %+v %v", loc, res, err)
		}
	}
	if n := g.count("PUT"); n != 0 {
		t.Errorf("%d parts sent", n)
	}
}

func TestRestoreLimitsEndThePart(t *testing.T) {
	for reason, want := range map[string]string{"storageQuotaExceeded": "storage of the account is full", "userRateLimitExceeded": "daily upload limit", "accessNotConfigured": "not enabled"} {
		g := newRstGoogle(t)
		g.hook = func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path == "/upload/drive/v3/files" {
				rstRefuse(w, http.StatusForbidden, reason)
				return true
			}
			return false
		}
		files := map[string]string{"ana@x.com/Gmail/Inbox/a [1].eml": rstEML}
		for i := range 50 {
			files[fmt.Sprintf("ana@x.com/Drive/%d", i)] = "x"
		}
		res, err := rstRunTest(t, files, "", "ana@x.com")
		if err != nil || res.Done != 1 || len(res.Errors) != 1 || !strings.Contains(res.Errors[0], want) {
			t.Errorf("%s: %+v %v", reason, res, err)
		}
	}
}

const rstSeries = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nX-WR-TIMEZONE:Europe/Belgrade\r\nBEGIN:VTIMEZONE\r\nTZID:Europe/Belgrade\r\nBEGIN:STANDARD\r\nDTSTART:19701025T030000\r\nEND:STANDARD\r\nEND:VTIMEZONE\r\n" +
	"BEGIN:VEVENT\r\nUID:u1\r\nDTSTART;TZID=Europe/Belgrade:20260105T090000\r\nDTEND;TZID=Europe/Belgrade:20260105T100000\r\nRRULE:FREQ=WEEKLY;BYDAY=MO;UNTIL=20261231T225959Z\r\n" +
	"EXDATE;TZID=Europe/Belgrade:20260112T090000\r\nSUMMARY:Weekly\\, team\r\nDESCRIPTION:Line 1\\nline\r\n  2\r\nLOCATION:Room; 1\r\nSTATUS:CONFIRMED\r\nCLASS:PRIVATE\r\nTRANSP:TRANSPARENT\r\n" +
	"ORGANIZER;CN=Ana:mailto:ana@x.com\r\nATTENDEE;CN=\"Bob: <b>\";PARTSTAT=ACCEPTED:mailto:bob@x.com\r\n" +
	"BEGIN:VALARM\r\nACTION:DISPLAY\r\nDESCRIPTION:Reminder\r\nTRIGGER:-PT1H30M\r\nEND:VALARM\r\nEND:VEVENT\r\n" +
	"BEGIN:VEVENT\r\nUID:u1\r\nRECURRENCE-ID:20260706T070000Z\r\nDTSTART:20260706T120000Z\r\nDTEND:20260706T130000Z\r\nSUMMARY:Moved\r\nEND:VEVENT\r\n" +
	"BEGIN:VEVENT\r\nUID:u1\r\nRECURRENCE-ID;TZID=Europe/Belgrade:20260202T090000\r\nDTSTART;TZID=Europe/Belgrade:20260202T090000\r\nSTATUS:CANCELLED\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

func TestRestoreCalendar(t *testing.T) {
	g := newRstGoogle(t)
	lost := false
	g.hook = func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/events") && !lost {
			lost = true
			var ev map[string]any
			_ = json.NewDecoder(r.Body).Decode(&ev)
			id := strings.Split(r.URL.Path, "/")[4]
			g.events[id] = append(g.events[id], ev)
			panic(http.ErrAbortHandler)
		}
		return false
	}
	day := "BEGIN:VCALENDAR\nBEGIN:VEVENT\nUID:d\nSUMMARY:Day\nDTSTART;VALUE=DATE:20260501\nEND:VEVENT\nEND:VCALENDAR\n"
	res, err := rstRunTest(t, map[string]string{"ana@x.com/Calendar/Team/1.ics": rstSeries, "ana@x.com/Calendar/Home/2.ics": day}, "", "ana@x.com/Calendar")
	rstClean(t, res, err)
	byName := map[string][]map[string]any{}
	for id, n := range g.calendars {
		byName[n] = g.events[id]
	}
	team := byName["ana@x.com Team (restored by BackupZit 2026-12-24 1030)"]
	home := byName["ana@x.com Home (restored by BackupZit 2026-12-24 1030)"]
	if len(g.calendars) != 2 || len(team) != 2 || len(home) != 1 {
		t.Fatalf("%v %v", g.calendars, g.events)
	}
	series, moved := team[0], team[1]
	want := map[string]any{
		"summary": "Weekly, team", "location": "Room; 1", "visibility": "private", "transparency": "transparent",
		"description": "Line 1\nline 2\n\n---\nOrganizer: Ana (ana@x.com)\nAttendees (not invited again): Bob: b (bob@x.com) - accepted",
		"start":       map[string]any{"dateTime": "2026-01-05T09:00:00", "timeZone": "Europe/Belgrade"},
		"end":         map[string]any{"dateTime": "2026-01-05T10:00:00", "timeZone": "Europe/Belgrade"},
		"reminders":   map[string]any{"useDefault": false, "overrides": []any{map[string]any{"method": "popup", "minutes": 90.0}}},
		// The changed and the cancelled occurrence are left out; the first
		// is in summer time.
		"recurrence": []any{"RRULE:FREQ=WEEKLY;BYDAY=MO;UNTIL=20261231T225959Z", "EXDATE;TZID=Europe/Belgrade:20260112T090000",
			"EXDATE;TZID=Europe/Belgrade:20260706T090000", "EXDATE;TZID=Europe/Belgrade:20260202T090000"},
	}
	if id, _ := series["id"].(string); !regexp.MustCompile(`^[a-v0-9]{32}$`).MatchString(id) {
		t.Errorf("ID %q", id)
	}
	delete(series, "id")
	got, _ := json.Marshal(series)
	exp, _ := json.Marshal(want)
	if !bytes.Equal(got, exp) {
		t.Errorf("series\n got %s\nwant %s", got, exp)
	}
	if moved["summary"] != "Moved" || moved["recurrence"] != nil {
		t.Errorf("moved occurrence %v", moved)
	}
	if d, _ := json.Marshal([]any{home[0]["start"], home[0]["end"]}); string(d) != `[{"date":"2026-05-01"},{"date":"2026-05-02"}]` {
		t.Errorf("all-day %s", d)
	}
}

func TestRestoreICSErrors(t *testing.T) {
	ev := func(s string) string { return "BEGIN:VEVENT\n" + s + "\nEND:VEVENT\n" }
	for name, s := range map[string]string{
		"empty": "", "no event": "BEGIN:VCALENDAR\nEND:VCALENDAR", "cut off": "BEGIN:VEVENT\nDTSTART:20260101T000000Z", "no start": ev("SUMMARY:x"),
		"bad time": ev("DTSTART:yesterday"), "bad zone": ev("DTSTART;TZID=\"a b\nc\":20260101T000000"), "bad rule": ev("DTSTART:20260101T000000Z\nRRULE:FREQ=DAILY;X=1"),
		"no frequency": ev("DTSTART:20260101T000000Z\nRRULE:COUNT=2"), "mixed": ev("DTSTART:20260101T000000Z\nDTEND:20260102"), "not text": "\xff\xfe",
	} {
		if evs, err := rstEvents([]byte(s)); err == nil {
			t.Errorf("%s: %v", name, evs)
		}
	}
}

func FuzzRestoreICS(f *testing.F) {
	f.Add([]byte(rstSeries))
	f.Fuzz(func(t *testing.T, b []byte) {
		evs, err := rstEvents(b)
		if err != nil {
			return
		}
		for _, ev := range evs {
			for _, r := range asStrings(ev["recurrence"]) {
				if strings.ContainsAny(r, "\r\n") {
					t.Errorf("%q", r)
				}
			}
		}
	})
}

func asStrings(v any) []string { s, _ := v.([]string); return s }

func TestRestoreRefusals(t *testing.T) {
	g := newRstGoogle(t)
	files := map[string]string{"ana@x.com/Contacts/Bob [1].vcf": "BEGIN:VCARD", "ana@x.com/Drive/f": "x", "Shared drives/Sales/f": "x", "not an account/Drive/f": "x"}
	for want, c := range map[string][]string{
		"only adds contacts":           {"", "ana@x.com/Contacts/Bob [1].vcf"},
		"choose what":                  {""},
		"is not in the backup":         {"", "ana@x.com/Drive/g"},
		"not a path":                   {"", "ana@x.com/../f"},
		"choose the account that gets": {"", "Shared drives/Sales"},
		"is not an account address":    {"nobody", "ana@x.com/Drive"},
		"\"not an account\"":           {"", "not an account"},
	} {
		res, err := rstRunTest(t, files, c[0], c[1:]...)
		if err == nil || res != nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %+v %v", want, res, err)
		}
	}
	if len(g.calls) > 0 {
		t.Errorf("sent before the choice was checked: %q", g.calls)
	}
	// With a whole account the contacts are only left out.
	res, err := rstRunTest(t, files, "", "ana@x.com")
	if err != nil || res.Done != 1 || res.Total != 1 || len(res.Errors) != 1 || !strings.Contains(res.Errors[0], "Google Contacts") {
		t.Errorf("%+v %v", res, err)
	}
}

func TestRestoreDestination(t *testing.T) {
	g := newRstGoogle(t)
	res, err := rstRunTest(t, map[string]string{"ana@x.com/Drive/f": "a", "bob@x.com/Drive/f": "b", "Shared drives/Sales/Q1/f": "s",
		"ana@x.com/Gmail/Inbox/a [1].eml": rstEML, "ana@x.com/Calendar/Team/1.ics": rstSeries}, "eva@x.com", "ana@x.com", "bob@x.com", "Shared drives")
	rstClean(t, res, err)
	for p, data := range map[string]string{"/ana@x.com/f": "a", "/bob@x.com/f": "b", "/Sales/Q1/f": "s"} {
		if f := g.paths()["eva@x.com:"+rstTestName+p]; f == nil || string(f.data) != data {
			t.Errorf("%s is missing", p)
		}
	}
	if len(g.mails) != 1 || g.mails[0].user != "eva@x.com" || !slices.Contains(g.mails[0].labels, rstTestName+"/ana@x.com/Inbox") {
		t.Errorf("%+v", g.mails)
	}
	for _, n := range g.calendars {
		if n != "eva@x.com Team of ana@x.com (restored by BackupZit 2026-12-24 1030)" {
			t.Errorf("calendar %q", n)
		}
	}
}

func TestRestoreScopeNotDelegated(t *testing.T) {
	g := newRstGoogle(t)
	g.noScope[ScopeRestoreDrive] = true
	res, err := rstRunTest(t, map[string]string{"ana@x.com/Drive/f": "a", "ana@x.com/Gmail/Inbox/a [1].eml": rstEML}, "", "ana@x.com")
	if err != nil || res.Done != 1 || len(res.Errors) != 1 || !strings.Contains(res.Errors[0], ScopeRestoreDrive+" is not delegated") {
		t.Errorf("%+v %v", res, err)
	}
}

func TestRestoreCancel(t *testing.T) {
	g := newRstGoogle(t)
	files := map[string]string{}
	for i := range 100 {
		files[fmt.Sprintf("ana@x.com/Drive/%d", i)] = "x"
	}
	r, sn := rstBackup(t, files)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	old := retryWait
	retryWait = func(int, string) time.Duration { return time.Hour }
	defer func() { retryWait = old }()
	g.hook = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPut {
			rstRefuse(w, http.StatusServiceUnavailable, "")
			time.AfterFunc(50*time.Millisecond, cancel)
			return true
		}
		return false
	}
	start := time.Now()
	res, err := Restore(ctx, r, sn, rstClient(t), RestoreOptions{Paths: []string{"ana@x.com"}})
	if !errors.Is(err, context.Canceled) || res == nil || res.Done != 0 || len(res.Errors) > 0 || time.Since(start) > 20*time.Second {
		t.Errorf("%+v %v after %s", res, err, time.Since(start))
	}
}

type rstNoNetwork struct{ t *testing.T }

func (r rstNoNetwork) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("passed the gate")
}

func TestRestoreGate(t *testing.T) {
	g := newRestoreGate(rstNoNetwork{t})
	g.add("folder", "own")
	g.add("file", "own")
	g.add("calendar", "own@group.calendar.google.com")
	g.add("label", "a@x.com Label_1")
	addr, done, err := g.upload(DriveURL + "/upload/drive/v3/files?uploadType=resumable&upload_id=1")
	if err != nil {
		t.Fatal(err)
	}
	mail := func(meta string) string {
		return "--b\r\nContent-Type: application/json\r\n\r\n" + meta + "\r\n--b\r\nContent-Type: message/rfc822\r\n\r\nx\r\n--b--\r\n"
	}
	const (
		drv    = "https://www.googleapis.com/drive/v3/files"
		newF   = drv + "?fields=id&ignoreDefaultVisibility=true"
		up     = "https://www.googleapis.com/upload/drive/v3/files?uploadType=resumable&fields=id&ignoreDefaultVisibility=true"
		cal    = "https://www.googleapis.com/calendar/v3/calendars"
		own    = cal + "/own@group.calendar.google.com/events"
		gm     = "https://gmail.googleapis.com/gmail/v1/users/a@x.com"
		insert = "https://gmail.googleapis.com/upload/gmail/v1/users/a@x.com/messages?uploadType=multipart&internalDateSource=dateHeader"
	)
	type call struct{ method, url, body string }
	try := func(c call, head ...string) error {
		req, err := http.NewRequest(c.method, c.url, strings.NewReader(c.body))
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(c.body, "--b") {
			req.Header.Set("Content-Type", "multipart/related; boundary=b")
		}
		if len(head) > 0 {
			req.Header.Set(head[0], head[1])
		}
		_, err = g.RoundTrip(req)
		return err
	}
	for _, c := range []call{
		{"POST", TokenURL, "x"},
		{"GET", gm + "/labels", ""},
		{"POST", gm + "/labels", `{"name":"` + RestorePrefix + ` x"}`},
		{"POST", insert, mail(`{"labelIds":["Label_1"]}`)},
		{"POST", insert, mail(`{}`)},
		{"GET", drv + "/generateIds?count=100&space=drive&type=files", ""},
		{"GET", drv + "/own?fields=id,size", ""},
		{"POST", newF, `{"id":"x","name":"` + RestorePrefix + `","mimeType":"` + restoreFolderType + `"}`},
		{"POST", newF, `{"id":"x","name":"n","mimeType":"` + restoreFolderType + `","parents":["own"]}`},
		{"POST", up, `{"id":"x","name":"n","parents":["own"]}`},
		{"PUT", addr, "x"},
		{"POST", cal, `{"summary":"n"}`},
		{"POST", own + "?sendUpdates=none", `{"summary":"n"}`},
	} {
		if err := try(c); err == nil || err.Error() != "passed the gate" {
			t.Errorf("%s %s: %v", c.method, c.url, err)
		}
		if err := try(c, "X-HTTP-Method-Override", "DELETE"); !errors.Is(err, errRestoreGate) {
			t.Errorf("%s %s with a method override: %v", c.method, c.url, err)
		}
		// Nothing else works at any address the gate knows.
		for _, m := range []string{"DELETE", "PATCH", "PUT", "HEAD", "OPTIONS", "delete"} {
			if m == c.method {
				continue
			}
			if err := try(call{m, c.url, c.body}); !errors.Is(err, errRestoreGate) {
				t.Errorf("%s %s: %v", m, c.url, err)
			}
		}
		// Nor at another host, scheme or with more parameters.
		u, _ := url.Parse(c.url)
		u.Host = "evil.example"
		if err := try(call{c.method, u.String(), c.body}); !errors.Is(err, errRestoreGate) {
			t.Errorf("%s: %v", u, err)
		}
		u, _ = url.Parse(c.url)
		u.Scheme = "http"
		if err := try(call{c.method, u.String(), c.body}); !errors.Is(err, errRestoreGate) {
			t.Errorf("%s: %v", u, err)
		}
		u, _ = url.Parse(c.url)
		u.RawQuery = strings.TrimPrefix(u.RawQuery+"&deleted=true", "&")
		if err := try(call{c.method, u.String(), c.body}); !errors.Is(err, errRestoreGate) {
			t.Errorf("%s: %v", u, err)
		}
	}
	for _, c := range []call{
		{"POST", gm + "/labels", `{"name":"Work"}`},
		{"POST", gm + "/labels", `{"name":"` + RestorePrefix + `","color":{}}`},
		{"POST", insert, mail(`{"labelIds":["INBOX"]}`)},
		{"POST", insert, mail(`{"labelIds":["Label_1","UNREAD"]}`)},
		{"POST", insert, mail(`{"labelIds":"TRASH"}`)},
		{"POST", insert, mail(`{"threadId":"1"}`)},
		{"POST", strings.Replace(insert, "a@x.com", "b@x.com", 1), mail(`{"labelIds":["Label_1"]}`)},
		{"POST", insert, `{"labelIds":["INBOX"]}`},
		{"POST", "https://gmail.googleapis.com/upload/gmail/v1/users/a@x.com/messages/send?uploadType=multipart", mail(`{}`)},
		{"POST", gm + "/messages/send", `{}`},
		{"POST", gm + "/messages/batchDelete", `{"ids":["1"]}`},
		{"POST", gm + "/messages/1/trash", ""},
		{"POST", gm + "/messages/1/modify", `{}`},
		{"GET", gm + "/messages", ""},
		{"POST", newF, `{"id":"x","name":"n","mimeType":"` + restoreFolderType + `"}`},
		{"POST", newF, `{"id":"x","name":"n","mimeType":"` + restoreFolderType + `","parents":["other"]}`},
		{"POST", newF, `{"id":"x","name":"n","mimeType":"application/vnd.google-apps.shortcut","parents":["own"]}`},
		{"POST", up, `{"id":"x","name":"n"}`},
		{"POST", up, `{"id":"x","name":"n","parents":["own","other"]}`},
		{"POST", up, `{"id":"x","name":"n","parents":["own"],"trashed":true}`},
		{"POST", drv + "/own/copy", `{}`},
		{"POST", drv + "/own/permissions", `{}`},
		{"POST", drv + "/%2e%2e/files", `{}`},
		{"GET", drv + "/other?fields=id,size", ""},
		{"GET", drv + "/own?alt=media", ""},
		{"DELETE", drv + "/own", ""},
		{"DELETE", drv + "/trash", ""},
		{"POST", cal, `{"summary":"n","id":"primary"}`},
		{"POST", own, `{"summary":"n"}`},
		{"POST", own + "?sendUpdates=all", `{"summary":"n"}`},
		{"POST", own + "?sendUpdates=none", `{"summary":"n","attendees":[{"email":"b@x.com"}]}`},
		{"POST", own + "?sendUpdates=none", `{"summary":"n","conferenceData":{}}`},
		{"POST", cal + "/primary/events?sendUpdates=none", `{"summary":"n"}`},
		{"POST", cal + "/primary/clear", ""},
		{"POST", cal + "/own@group.calendar.google.com/acl", `{}`},
		{"PUT", DriveURL + "/upload/drive/v3/files?uploadType=resumable&upload_id=2", "x"},
		{"PUT", DriveURL + "/upload/drive/v3/files/other?uploadType=resumable&upload_id=1", "x"},
	} {
		if err := try(c); !errors.Is(err, errRestoreGate) {
			t.Errorf("%s %s %s: %v", c.method, c.url, c.body, err)
		}
	}
	done()
	if err := try(call{"PUT", addr, "x"}); !errors.Is(err, errRestoreGate) {
		t.Errorf("a finished upload session: %v", err)
	}
}
