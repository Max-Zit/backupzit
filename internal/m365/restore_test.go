package m365

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/repo"
)

const (
	restoreTenant = "0244a840-1973-4553-901c-ead0f5823b22"
	restoreApp    = "5a26b8da-fd5d-46d6-a1d5-295818eea537"
)

// liveTenant is newFakeGraph's tenant plus what a restore needs: the device
// code sign-in, the calls that add things, and an IMAP server. It keeps what
// it gets.
type liveTenant struct {
	t   *testing.T
	srv *httptest.Server
	big []byte

	mu sync.Mutex
	// sign-in
	polls   []string // answers of the token endpoint before success
	tid     string
	issued  int
	valid   map[string]string // access token -> resource
	refresh string
	scopes  []string
	// Graph
	calls    []string
	folders  map[string]string // item ID -> path
	files    map[string][]byte
	times    map[string]string
	sessions map[string]*fakeUpload
	made     map[string]string           // calendar or contact folder ID -> name
	items    map[string][]map[string]any // by the same ID
	putFail  []int                       // status of the next parts: 0 lost before, 1 lost after
	// IMAP
	boxes    map[string][]fakeMail
	commands []string
	denied   bool
	dropNext int  // messages whose connection breaks before the answer
	expel    bool // the next sign-in is refused once
	limit    int
}

type fakeMail struct {
	flags, date string
	body        string
}

type fakeUpload struct {
	path, mtime, conflict string
	data                  []byte
	gone                  bool
}

// set changes what the fake servers do; they read it on goroutines of their own.
func (l *liveTenant) set(f func()) {
	l.mu.Lock()
	defer l.mu.Unlock()
	f()
}

func newLiveTenant(t *testing.T) *liveTenant {
	t.Helper()
	srv := newFakeGraph(t)
	l := &liveTenant{t: t, srv: srv, tid: restoreTenant, valid: map[string]string{}, folders: map[string]string{}, files: map[string][]byte{},
		times: map[string]string{}, sessions: map[string]*fakeUpload{}, made: map[string]string{}, items: map[string][]map[string]any{}, boxes: map[string][]fakeMail{}}
	l.big = make([]byte, 1<<20+77)
	rand.New(rand.NewSource(1)).Read(l.big)
	old := srv.Config.Handler
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !l.serve(w, r) {
			old.ServeHTTP(w, r)
		}
	})
	l.serveIMAP()
	oldUnit, oldPart := pollUnit, uploadPartSize
	pollUnit, uploadPartSize = time.Millisecond, uploadUnit
	t.Cleanup(func() { pollUnit, uploadPartSize = oldUnit, oldPart })
	return l
}

func (l *liveTenant) newToken(resource string) string {
	l.issued++
	tok := fmt.Sprintf("SECRET-access-%d-%s", l.issued, resource)
	l.valid[tok] = resource
	return tok
}

func (l *liveTenant) serve(w http.ResponseWriter, r *http.Request) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	answer := func(code int, v any) bool {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
		return true
	}
	graphErr := func(status int, code string) bool {
		return answer(status, map[string]any{"error": map[string]string{"code": code, "message": code}})
	}
	p := r.URL.Path
	switch {
	case strings.HasSuffix(p, "/v2.0/.well-known/openid-configuration"):
		return answer(200, map[string]string{"issuer": "https://login.example/" + restoreTenant + "/v2.0"})
	case strings.HasSuffix(p, "/oauth2/v2.0/devicecode"):
		_ = r.ParseForm()
		l.scopes = append(l.scopes, r.Form.Get("scope"))
		return answer(200, map[string]any{"device_code": "SECRET-device", "user_code": "ABCD-EFGH", "verification_uri": "https://microsoft.com/devicelogin", "expires_in": 2000, "interval": 1})
	case strings.HasSuffix(p, "/oauth2/v2.0/token"):
		_ = r.ParseForm()
		grant := r.Form.Get("grant_type")
		if grant == "client_credentials" {
			return false
		}
		if r.Form.Get("client_secret") != "" || r.Form.Get("client_id") != restoreApp {
			return answer(400, map[string]string{"error": "invalid_client"})
		}
		scope := r.Form.Get("scope")
		if grant == "refresh_token" {
			if r.Form.Get("refresh_token") != l.refresh {
				return answer(400, map[string]string{"error": "invalid_grant", "error_description": "AADSTS700082: expired"})
			}
			l.scopes = append(l.scopes, scope)
		} else {
			if r.Form.Get("device_code") != "SECRET-device" {
				return answer(400, map[string]string{"error": "bad_verification_code"})
			}
			if len(l.polls) > 0 {
				e := l.polls[0]
				if len(l.polls) > 1 || e != "authorization_pending" {
					l.polls = l.polls[1:]
				}
				if e != "" {
					return answer(400, map[string]string{"error": e, "error_description": "AADSTS70016: " + e})
				}
			}
			scope = l.scopes[len(l.scopes)-1]
		}
		res := "graph"
		if strings.Contains(scope, "outlook.office.com") {
			res = "imap"
			if strings.Contains(scope, "graph.microsoft.com") {
				return answer(400, map[string]string{"error": "invalid_scope", "error_description": "AADSTS28000: more than one resource"})
			}
		}
		l.refresh = fmt.Sprintf("SECRET-refresh-%d", l.issued)
		id := "e30." + b64(fmt.Sprintf(`{"aud":%q,"tid":%q,"oid":"o1","preferred_username":"restore@contoso.test"}`, restoreApp, l.tid)) + ".sig"
		return answer(200, map[string]any{"access_token": l.newToken(res), "refresh_token": l.refresh, "id_token": id, "expires_in": 3600})
	}
	if u := l.sessions[r.URL.String()]; u != nil {
		if r.Header.Get("Authorization") != "" {
			l.t.Error("token sent to an upload address")
		}
		if u.gone {
			return graphErr(404, "itemNotFound")
		}
		if r.Method == "GET" {
			return answer(200, map[string]any{"nextExpectedRanges": []string{fmt.Sprintf("%d-", len(u.data))}})
		}
		body, _ := io.ReadAll(r.Body)
		fail := -1
		if len(l.putFail) > 0 {
			fail, l.putFail = l.putFail[0], l.putFail[1:]
		}
		if fail == 0 {
			panic(http.ErrAbortHandler)
		}
		if fail == 404 {
			u.gone = true
		}
		if fail > 1 {
			return graphErr(fail, "broken")
		}
		var from, to, size int
		if _, err := fmt.Sscanf(r.Header.Get("Content-Range"), "bytes %d-%d/%d", &from, &to, &size); err != nil || to-from+1 != len(body) {
			l.t.Errorf("Content-Range %q for %d bytes", r.Header.Get("Content-Range"), len(body))
		}
		if from != len(u.data) {
			return graphErr(416, "invalidRange")
		}
		if to+1 < size && len(body)%(320<<10) != 0 {
			l.t.Errorf("part of %d bytes", len(body))
		}
		u.data = append(u.data, body...)
		if to+1 == size {
			if _, taken := l.files[u.path]; taken {
				u.path += " 1"
			}
			l.files[u.path], l.times[u.path], u.gone = u.data, u.mtime, true
		}
		if fail == 1 {
			panic(http.ErrAbortHandler)
		}
		if to+1 == size {
			return answer(201, map[string]string{"id": "f"})
		}
		return answer(202, map[string]any{"nextExpectedRanges": []string{fmt.Sprintf("%d-", to+1)}})
	}
	day := time.Date(2026, 9, 30, 7, 15, 0, 0, time.UTC)
	p = strings.TrimPrefix(p, "/v1.0")
	auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if r.Method == "GET" {
		switch p {
		case "/drives/d1/items/i-docs/children":
			return answer(200, map[string]any{"value": []map[string]any{
				{"id": "i-offer", "name": "offer.docx", "size": 9, "file": map[string]any{}, "lastModifiedDateTime": day},
				{"id": "i-big", "name": "big #1 100%.bin", "size": len(l.big), "file": map[string]any{}, "lastModifiedDateTime": day},
				{"id": "i-empty", "name": "empty.txt", "size": 0, "file": map[string]any{}, "lastModifiedDateTime": day}}})
		case "/drives/d1/items/i-big/content":
			_, _ = w.Write(l.big)
			return true
		case "/drives/d1/items/i-empty/content":
			return true
		case "/users/u-ana/calendars/c1/events":
			return answer(200, map[string]any{"value": []map[string]any{
				{"id": "e1", "subject": "Weekly sync, team", "body": map[string]string{"content": "Agenda:\nstatus; all"}, "originalStartTimeZone": "Central Europe Standard Time",
					"start": map[string]string{"dateTime": "2026-10-05T08:00:00.0000000", "timeZone": "UTC"}, "end": map[string]string{"dateTime": "2026-10-05T08:30:00.0000000", "timeZone": "UTC"},
					"lastModifiedDateTime": day, "location": map[string]string{"displayName": "Room 1"}, "isReminderOn": true, "reminderMinutesBeforeStart": 15,
					"organizer": map[string]any{"emailAddress": map[string]string{"name": "Ana", "address": "ana@contoso.test"}},
					"attendees": []map[string]any{{"type": "required", "emailAddress": map[string]string{"name": "Marko; M", "address": "marko@contoso.test"}, "status": map[string]string{"response": "accepted"}}},
					"recurrence": map[string]any{"pattern": map[string]any{"type": "weekly", "interval": 2, "daysOfWeek": []string{"monday"}, "firstDayOfWeek": "monday"},
						"range": map[string]any{"type": "endDate", "endDate": "2027-03-01"}}},
				{"id": "e2", "subject": "Holiday", "isAllDay": true, "lastModifiedDateTime": day,
					"start": map[string]string{"dateTime": "2026-12-25T00:00:00.0000000", "timeZone": "UTC"}, "end": map[string]string{"dateTime": "2026-12-26T00:00:00.0000000", "timeZone": "UTC"}},
			}})
		case "/users/u-ana/events/e1":
			if r.Header.Get("Prefer") != `outlook.timezone="Central Europe Standard Time"` {
				return graphErr(400, "badZone")
			}
			z := "Central Europe Standard Time"
			return answer(200, map[string]any{"id": "e1", "start": map[string]string{"dateTime": "2026-10-05T10:00:00.0000000", "timeZone": z}, "end": map[string]string{"dateTime": "2026-10-05T10:30:00.0000000", "timeZone": z}})
		}
		if !strings.HasPrefix(auth, "SECRET-") {
			return false // the backup's calls
		}
	}
	// The restore's calls.
	l.calls = append(l.calls, r.Method+" "+p)
	if l.valid[auth] != "graph" {
		return graphErr(401, "InvalidAuthenticationToken")
	}
	var b map[string]any
	if r.Method == "POST" {
		_ = json.NewDecoder(r.Body).Decode(&b)
	}
	newID := func(prefix string) string { return prefix + strconv.Itoa(len(l.folders)+len(l.made)+1) }
	switch {
	case p == "/users/u-ana/drive" || p == "/users/bob@contoso.test/drive":
		return answer(200, map[string]string{"id": "live"})
	case p == "/users/ana@contoso.test/drive": // of whoever has the address now
		return answer(200, map[string]string{"id": "byaddress"})
	case p == "/sites/contoso.sharepoint.com:/sites/sales:/drives":
		return answer(200, map[string]any{"value": []map[string]string{{"id": "libbyaddress", "name": "Documents"}}})
	case p == "/sites/s1/drives":
		return answer(200, map[string]any{"value": []map[string]string{{"id": "other", "name": "Archive"}, {"id": "livelib", "name": "Documents"}}})
	case strings.HasSuffix(p, "/children"):
		seg := strings.Split(p, "/")
		path := l.folders[seg[4]]
		if seg[4] == "root" {
			path = seg[2] + ":"
		}
		id := newID("i")
		l.folders[id] = path + "/" + b["name"].(string)
		return answer(201, map[string]any{"id": id, "name": b["name"]})
	case strings.HasSuffix(p, ":/createUploadSession") || strings.HasSuffix(p, ":/content"):
		m := regexp.MustCompile(`^/drives/[^/]+/items/([^/:]+):/(.+):/`).FindStringSubmatch(p)
		path := l.folders[m[1]] + "/" + m[2]
		if strings.HasSuffix(p, "/content") {
			l.files[path] = []byte{}
			return answer(201, map[string]string{"id": "f"})
		}
		item := b["item"].(map[string]any)
		u := &fakeUpload{path: path, conflict: item[conflictKey].(string)}
		if _, taken := l.files[path]; taken && u.conflict == "fail" {
			return graphErr(409, "nameAlreadyExists")
		}
		if fi, ok := item["fileSystemInfo"].(map[string]any); ok {
			u.mtime = fi["lastModifiedDateTime"].(string)
		}
		at := fmt.Sprintf("/up/%d?tempauth=SECRET-upload", len(l.sessions)+1)
		l.sessions[at] = u
		return answer(200, map[string]string{"uploadUrl": l.srv.URL + at})
	case strings.HasSuffix(p, "/calendars"):
		id := newID("c")
		l.made[id] = b["name"].(string)
		return answer(201, map[string]string{"id": id})
	case strings.HasSuffix(p, "/contactFolders"), strings.HasSuffix(p, "/childFolders"):
		id := newID("k")
		l.made[id] = b["displayName"].(string)
		return answer(201, map[string]string{"id": id})
	case strings.HasSuffix(p, "/events"), strings.HasSuffix(p, "/contacts"):
		seg := strings.Split(p, "/")
		k := seg[5] + " " + l.made[seg[4]]
		l.items[k] = append(l.items[k], b)
		return answer(201, map[string]string{"id": "x"})
	}
	l.t.Errorf("unexpected call %s %s", r.Method, p)
	return graphErr(400, "unexpected")
}

func (l *liveTenant) serveIMAP() {
	ts := httptest.NewUnstartedServer(nil)
	ts.StartTLS()
	cert, pool := ts.TLS.Certificates[0], x509.NewCertPool()
	pool.AddCert(ts.Certificate())
	ts.Close()
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}})
	if err != nil {
		l.t.Fatal(err)
	}
	oldA, oldT := IMAPAddr, imapTLS
	SetIMAP(ln.Addr().String(), &tls.Config{RootCAs: pool})
	l.t.Cleanup(func() { ln.Close(); SetIMAP(oldA, oldT) })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go l.imapConn(c)
		}
	}()
}

func (l *liveTenant) imapConn(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	say := func(f string, a ...any) { fmt.Fprintf(c, f+"\r\n", a...) }
	say("* OK ready")
	user := ""
	unq := func(s string) string { return strings.ReplaceAll(strings.Trim(s, `"`), `\"`, `"`) }
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		f := strings.SplitN(strings.TrimRight(line, "\r\n"), " ", 3)
		if len(f) < 2 {
			l.t.Errorf("IMAP line %q", line)
			return
		}
		tag, verb, args := f[0], f[1], ""
		if len(f) > 2 {
			args = f[2]
		}
		l.mu.Lock()
		if verb == "AUTHENTICATE" {
			l.commands = append(l.commands, verb)
		} else {
			l.commands = append(l.commands, verb+" "+args)
		}
		drop, denied, limit := false, l.denied, l.limit
		if verb == "AUTHENTICATE" && l.expel {
			denied, l.expel = true, false
		}
		l.mu.Unlock()
		switch {
		case verb == "AUTHENTICATE":
			b, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(args, "XOAUTH2 "))
			parts := strings.Split(string(b), "\x01")
			tok := strings.TrimPrefix(parts[1], "auth=Bearer ")
			l.mu.Lock()
			ok := l.valid[tok] == "imap" && !denied
			l.mu.Unlock()
			if !ok {
				say("+ eyJzdGF0dXMiOiI0MDEifQ==")
				_, _ = r.ReadString('\n')
				say("%s NO AUTHENTICATE failed for %s", tag, tok) // an unkind server
				continue
			}
			user = strings.TrimPrefix(parts[0], "user=")
			say("%s OK done", tag)
		case user == "":
			say("%s BAD sign in first", tag)
		case verb == "CAPABILITY":
			if limit > 0 {
				say("* CAPABILITY IMAP4rev1 APPENDLIMIT=%d", limit)
			}
			say("%s OK done", tag)
		case verb == "LIST":
			name := unq(strings.TrimPrefix(args, `"" `))
			if name == "" {
				say(`* LIST (\Noselect) "/" ""`)
			}
			l.mu.Lock()
			_, ok := l.boxes[user+":"+name]
			l.mu.Unlock()
			if ok {
				say(`* LIST () "/" {%d}`+"\r\n%s", len(name), name)
			}
			say("%s OK done", tag)
		case verb == "CREATE":
			l.mu.Lock()
			key := user + ":" + unq(args)
			_, ok := l.boxes[key]
			if !ok {
				l.boxes[key] = []fakeMail{}
			}
			l.mu.Unlock()
			if ok {
				say("%s NO mailbox already exists", tag)
				continue
			}
			say("%s OK done", tag)
		case verb == "APPEND":
			m := regexp.MustCompile(`^("(?:[^"\\]|\\.)*") \(([^)]*)\) "([^"]*)" \{(\d+)\}$`).FindStringSubmatch(args)
			if m == nil {
				l.t.Errorf("APPEND %s", args)
				return
			}
			say("+ go on")
			n, _ := strconv.Atoi(m[4])
			body := make([]byte, n)
			if _, err := io.ReadFull(r, body); err != nil {
				return
			}
			if end, _ := r.ReadString('\n'); end != "\r\n" {
				l.t.Errorf("after the message: %q", end)
			}
			l.mu.Lock()
			if l.dropNext > 0 {
				l.dropNext--
				drop = true
			}
			key := user + ":" + unq(m[1])
			full := bytes.Contains(body, []byte("no room"))
			if !drop && !full {
				l.boxes[key] = append(l.boxes[key], fakeMail{m[2], m[3], string(body)})
			}
			l.mu.Unlock()
			if drop {
				return
			}
			if full {
				say("%s NO [OVERQUOTA] mailbox full", tag)
				continue
			}
			say("%s OK done", tag)
		case verb == "LOGOUT":
			return
		default:
			l.t.Errorf("IMAP command %s", line)
			say("%s BAD", tag)
		}
	}
}

func liveBackup(t *testing.T) (*repo.Repository, *repo.Snapshot) {
	t.Helper()
	r := newRepo(t)
	c := NewClient(Credentials{Tenant: restoreTenant, Client: "app", Secret: "s3cret"})
	res, err := Backup(context.Background(), r, c, Options{Mail: true, OneDrive: true, Calendar: true, SharePoint: true, Hostname: "m365-" + restoreTenant})
	if err != nil || len(res.Snapshot.Stats.Errors) > 0 {
		t.Fatalf("backup: %v %v", err, res)
	}
	return r, res.Snapshot
}

func runRestore(t *testing.T, r *repo.Repository, sn *repo.Snapshot, o RestoreOptions) (*RestoreResult, error) {
	t.Helper()
	if o.Tenant == "" {
		o.Tenant = restoreTenant
	}
	o.Client, o.Sites, o.IDs = restoreApp, sn.M365Sites, sn.M365IDs
	if o.Holders == nil {
		o.Holders = map[string]string{"ana@contoso.test": "u-ana"}
	}
	if o.SignIn == nil {
		o.SignIn = func(SignIn) {}
	}
	p, err := PlanRestore(context.Background(), r, sn, o)
	if err != nil {
		return nil, err
	}
	s, err := p.SignInRestore(context.Background())
	if err != nil {
		return nil, err
	}
	defer s.Close()
	return s.Run(context.Background(), r)
}

func (l *liveTenant) find(t *testing.T, end string) string {
	t.Helper()
	var all []string
	for k := range l.files {
		if strings.HasSuffix(k, end) {
			return k
		}
		all = append(all, k)
	}
	t.Fatalf("no file %s in %q", end, all)
	return ""
}

func (l *liveTenant) box(t *testing.T, end string) []fakeMail {
	t.Helper()
	for k, v := range l.boxes {
		if strings.HasSuffix(k, end) {
			return v
		}
	}
	t.Fatalf("no mail folder %s in %v", end, l.boxes)
	return nil
}

// Everything a backup took from the tenant goes back into new places, as it
// was, and nothing secret leaves the restore.
func TestRestoreRoundTrip(t *testing.T) {
	l := newLiveTenant(t)
	r, sn := liveBackup(t)
	if sn.M365Sites["Sales"] != "https://contoso.sharepoint.com/sites/sales" {
		t.Fatalf("sites %v", sn.M365Sites)
	}
	l.set(func() { l.polls = []string{"authorization_pending", "slow_down", "authorization_pending", ""} })
	var shown SignIn
	var bytesDone, items uint64
	var mu sync.Mutex
	res, err := runRestore(t, r, sn, RestoreOptions{Tenant: "contoso.onmicrosoft.com", Paths: []string{"ana@contoso.test", "SharePoint"},
		SignIn: func(s SignIn) { shown = s },
		// Every token ends early once: it is renewed.
		SignedIn: func(string) { l.mu.Lock(); clear(l.valid); l.mu.Unlock() },
		Progress: func(b, _, i uint64) { mu.Lock(); bytesDone, items = max(bytesDone, b), max(items, i); mu.Unlock() }})
	if err != nil || len(res.Errors) > 0 {
		t.Fatalf("restore: %v %+v", err, res)
	}
	if shown.Code != "ABCD-EFGH" || shown.URL != "https://microsoft.com/devicelogin" || shown.Until.IsZero() {
		t.Errorf("shown %+v", shown)
	}
	if res.Account != "restore@contoso.test" || res.TenantID != restoreTenant || res.Items != sn.Stats.Files || res.Items != res.Total || items != res.Items || bytesDone != sn.Stats.Bytes || res.Bytes != sn.Stats.Bytes {
		t.Errorf("result %+v, progress %d %d, backup %+v", res, bytesDone, items, sn.Stats)
	}
	// Mail: bytes, folder, date and flag.
	g := fakes[l.srv.URL]
	inbox := l.box(t, "/Inbox")
	if len(inbox) != 2 {
		t.Fatalf("inbox %v", inbox)
	}
	for _, m := range inbox {
		want, date := g.mime["m1"], "30-Sep-2026 07:15:00 +0000"
		if m.body != want {
			want, date = g.mime["m2"], "30-Sep-2026 08:15:00 +0000"
		}
		if m.body != want || m.flags != `\Seen` || m.date != date {
			t.Errorf("message %.60q %s %s", m.body, m.flags, m.date)
		}
	}
	if m := l.box(t, "/Inbox/Projects_ 2026"); len(m) != 1 || m[0].body != g.mime["m3"] {
		t.Errorf("projects %v", m)
	}
	l.box(t, "/Sent Items") // empty, but there
	for k := range l.boxes {
		if !strings.HasPrefix(k, "ana@contoso.test:"+RestorePrefix+" ") {
			t.Errorf("mail folder %s", k)
		}
	}
	// Files.
	for end, want := range map[string]string{"/notes.txt": "notes", "/Documents/offer.docx": "offer doc", "/Documents/big #1 100%.bin": string(l.big), "/Documents/empty.txt": "", "/policy.pdf": "policy"} {
		k := l.find(t, end)
		if string(l.files[k]) != want || !strings.Contains(k, ":/"+RestorePrefix+" ") {
			t.Errorf("%s: %d bytes", k, len(l.files[k]))
		}
		if want != "" && l.times[k] != "2026-09-30T07:15:00Z" {
			t.Errorf("%s: time %s", k, l.times[k])
		}
	}
	if k := l.find(t, "/policy.pdf"); !strings.HasPrefix(k, "livelib:") {
		t.Errorf("library file in %s", k)
	}
	// Events and contacts.
	var evs, contacts, suppliers []map[string]any
	for name, v := range l.items {
		switch {
		case name == "contacts Suppliers":
			suppliers = v
		case strings.HasPrefix(name, "events "+RestorePrefix):
			evs = v
		default:
			contacts = v
		}
	}
	if len(evs) != 2 || len(contacts) != 1 || len(suppliers) != 1 {
		t.Fatalf("items %v", l.items)
	}
	if evs[0]["subject"] == "Holiday" {
		evs[0], evs[1] = evs[1], evs[0]
	}
	delete(evs[0], "transactionId")
	got, _ := json.Marshal(evs[0])
	want := `{"body":{"content":"Agenda:\nstatus; all\n\n---\nOrganizer: Ana \u003cana@contoso.test\u003e\nAttendees (not invited again): Marko; M \u003cmarko@contoso.test\u003e (accepted)","contentType":"text"},` +
		`"end":{"dateTime":"2026-10-05T10:30:00","timeZone":"Central Europe Standard Time"},"isAllDay":false,"isReminderOn":false,"location":{"displayName":"Room 1"},` +
		`"recurrence":{"pattern":{"daysOfWeek":["monday"],"firstDayOfWeek":"monday","interval":2,"type":"weekly"},"range":{"endDate":"2027-03-01","startDate":"2026-10-05","type":"endDate"}},` +
		`"start":{"dateTime":"2026-10-05T10:00:00","timeZone":"Central Europe Standard Time"},"subject":"Weekly sync, team"}`
	if string(got) != want {
		t.Errorf("event\n%s\nwant\n%s", got, want)
	}
	if evs[1]["isAllDay"] != true || fmt.Sprint(evs[1]["start"]) != "map[dateTime:2026-12-25T00:00:00 timeZone:UTC]" {
		t.Errorf("all-day event %v", evs[1])
	}
	if res.ZonelessSeries != 0 {
		t.Errorf("%d series without zone", res.ZonelessSeries)
	}
	if k := contacts[0]; k["surname"] != "Marković" || k["mobilePhone"] != "+381 64 123" || !strings.Contains(fmt.Sprint(k["emailAddresses"]), "marko@contoso.test") {
		t.Errorf("contact %v", k)
	}
	// Only calls that add, and nothing secret in what leaves the restore.
	for _, c := range l.calls {
		if !regexp.MustCompile(`^(GET|POST|PUT) `).MatchString(c) {
			t.Errorf("call %s", c)
		}
	}
	if out := fmt.Sprintf("%+v", res); strings.Contains(out, "SECRET") {
		t.Errorf("secret in the result: %s", out)
	}
	for _, s := range l.scopes {
		if !strings.Contains(s, "offline_access") {
			t.Errorf("scope %s", s)
		}
	}
	if !strings.Contains(l.scopes[0], "https://graph.microsoft.com/Files.ReadWrite.All") || strings.Contains(strings.Join(l.scopes, " "), "Mail.") {
		t.Errorf("scopes %q", l.scopes)
	}
}

// The address of an account was given to somebody else: files, events and
// contacts go to the account of the backup, mail nowhere, unless the address is
// chosen as the other account.
func TestRestoreAddressOfSomebodyElse(t *testing.T) {
	const ana = "ana@contoso.test"
	l := newLiveTenant(t)
	r, sn := liveBackup(t)
	for now, want := range map[string]string{"u-new": "belongs to another account now", "": "no account has the address"} {
		res, err := runRestore(t, r, sn, RestoreOptions{Paths: []string{ana, "SharePoint"}, Holders: map[string]string{ana: now}})
		if err != nil || len(res.Errors) != 1 || !strings.HasPrefix(res.Errors[0], ana+"/Mail: ") || !strings.Contains(res.Errors[0], want) || len(res.ByAddress) != 0 {
			t.Fatalf("now %q: %v %+v", now, err, res)
		}
	}
	if len(l.boxes) != 0 {
		t.Errorf("mail in %v", l.boxes)
	}
	for k := range l.files {
		if !strings.HasPrefix(k, "live:") && !strings.HasPrefix(k, "livelib:") {
			t.Errorf("file by address: %s", k)
		}
	}
	for _, c := range l.calls {
		if strings.Contains(c, "/users/"+ana) || strings.Contains(c, "contoso.sharepoint.com") {
			t.Errorf("call by address: %s", c)
		}
	}
	res, err := runRestore(t, r, sn, RestoreOptions{Paths: []string{ana + "/Mail"}, Destination: ana, Holders: map[string]string{ana: "u-new"}})
	if err != nil || len(res.Errors) > 0 || res.Items != 3 || len(res.ByAddress) != 0 {
		t.Errorf("chosen: %v %+v", err, res)
	}
	// Not looked up, or a backup without IDs: by address as before, and told.
	res, err = runRestore(t, r, sn, RestoreOptions{Paths: []string{ana + "/Mail"}, Holders: map[string]string{}})
	if err != nil || len(res.Errors) > 0 || res.Items != 3 || !slices.Equal(res.ByAddress, []string{ana}) {
		t.Errorf("not looked up: %v %+v", err, res)
	}
	old := *sn
	old.M365IDs = nil
	res, err = runRestore(t, r, &old, RestoreOptions{Paths: []string{ana, "SharePoint"}})
	if err != nil || len(res.Errors) > 0 || res.Items != sn.Stats.Files || !slices.Equal(res.ByAddress, []string{"https://contoso.sharepoint.com/sites/sales", ana}) {
		t.Errorf("without IDs: %v %+v", err, res)
	}
}

// An unchanged series stored before 0.80 gets its time zone with the next
// backup, once.
func TestSeriesZoneAddedOnce(t *testing.T) {
	l := newLiveTenant(t)
	r := newRepo(t)
	c := NewClient(Credentials{Tenant: restoreTenant, Client: "app", Secret: "s3cret"})
	o := Options{Calendar: true}
	first, err := Backup(context.Background(), r, c, o)
	if err != nil {
		t.Fatal(err)
	}
	const cal = "ana@contoso.test/Calendar/Calendar/"
	name := "2026-10-05 0800 Weekly sync, team [" + idHash("e1") + "].ics"
	body, n := readFile(t, r, first.Snapshot, cal+name)
	if !strings.Contains(body, "X-BACKUPZIT-TIMEZONE:Central Europe Standard Time\r\nX-BACKUPZIT-LOCAL-START:20261005T100000\r\n") {
		t.Fatalf("series %s", body)
	}
	if n.Size != uint64(len(body)) {
		t.Fatal("size")
	}
	o.Parent = first.Snapshot
	second, err := Backup(context.Background(), r, c, o)
	if err != nil || second.Snapshot.Stats.FilesChanged != 0 {
		t.Fatalf("unchanged series stored again: %v %+v", err, second.Snapshot.Stats)
	}
	// As an older agent stored it.
	b := &backup{r: r, start: time.Now()}
	ctx := context.Background()
	bw, _ := repo.NewBlobWriter(ctx, r, 0)
	i := strings.Index(body, icsZone)
	j := strings.Index(body[i:], "SUMMARY") + i
	ids, size, err := b.storeOnce(ctx, bw, item{open: func(context.Context) (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader(body[:i] + body[j:])), nil
	}}, make([]byte, 8<<20))
	if err != nil || bw.Close() != nil {
		t.Fatal(err)
	}
	old := *n
	old.Content, old.Size = ids, size
	node := func(name string, nodes ...repo.Node) repo.Node {
		d, err := b.dirNode(ctx, name, &repo.Tree{Nodes: nodes})
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	root := node("", node("ana@contoso.test", node("Calendar", node("Calendar", old))))
	parent := *first.Snapshot
	parent.Tree = *root.Subtree
	o.Parent = &parent
	third, err := Backup(ctx, r, c, o)
	if err != nil {
		t.Fatal(err)
	}
	if again, _ := readFile(t, r, third.Snapshot, cal+name); again != body {
		t.Errorf("the old file was kept: %s", again)
	}
	_ = l
}

func TestRestoreSignInRefused(t *testing.T) {
	l := newLiveTenant(t)
	r, sn := liveBackup(t)
	for _, c := range []struct{ poll, tid, want string }{
		{"authorization_declined", restoreTenant, "declined"},
		{"expired_token", restoreTenant, "in time"},
		{"authorization_pending", restoreTenant, "in time"}, // for ever
		{"", "11111111-2222-3333-4444-555555555555", "another tenant"},
		{"invalid_grant", restoreTenant, "invalid_grant"},
	} {
		l.mu.Lock()
		l.polls, l.tid = []string{c.poll}, c.tid
		l.mu.Unlock()
		_, err := runRestore(t, r, sn, RestoreOptions{Paths: []string{"ana@contoso.test/OneDrive"}})
		if err == nil || !strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), "SECRET") {
			t.Errorf("%s: %v", c.poll, err)
		}
	}
	if len(l.calls) != 0 {
		t.Errorf("calls without a valid sign-in: %v", l.calls)
	}
}

func TestRestoreCancelWhileWaiting(t *testing.T) {
	l := newLiveTenant(t)
	r, sn := liveBackup(t)
	l.set(func() { l.polls = []string{"authorization_pending"} })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p, err := PlanRestore(ctx, r, sn, RestoreOptions{Tenant: restoreTenant, Client: restoreApp, Paths: []string{"ana@contoso.test/Mail"}, SignIn: func(SignIn) { cancel() }})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.SignInRestore(ctx); err != context.Canceled {
		t.Errorf("cancelled: %v", err)
	}
}

// A lost connection, a busy server and a session that ends do not damage or
// double a file.
func TestRestoreUploadGoesOn(t *testing.T) {
	const big = "ana@contoso.test/OneDrive/Documents/big #1 100%.bin"
	for name, fails := range map[string][]int{
		"lost before":        {-1, 0},
		"lost after":         {-1, 1},
		"busy":               {429, 503, -1, 500},
		"session gone":       {-1, 404},
		"last answer lost":   {-1, -1, -1, 1},
		"last part lost":     {-1, -1, -1, 0},
		"part known already": {1, 1, 1},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLiveTenant(t)
			r, sn := liveBackup(t)
			l.set(func() { l.putFail = fails })
			res, err := runRestore(t, r, sn, RestoreOptions{Paths: []string{big}})
			if err != nil || len(res.Errors) > 0 || res.Items != 1 || res.Bytes != uint64(len(l.big)) {
				t.Fatalf("%v %+v", err, res)
			}
			if len(l.files) != 1 || !bytes.Equal(l.files[l.find(t, "/Documents/big #1 100%.bin")], l.big) {
				t.Errorf("%d files", len(l.files))
			}
		})
	}
}

// A file Microsoft refuses is an item error with its path; the others are
// restored. A full drive ends its part at once.
func TestRestoreItemErrors(t *testing.T) {
	l := newLiveTenant(t)
	r, sn := liveBackup(t)
	l.set(func() { l.putFail = []int{400} })
	res, err := runRestore(t, r, sn, RestoreOptions{Paths: []string{"ana@contoso.test/OneDrive"}})
	if err != nil || len(res.Errors) != 1 || res.Items != 3 || !strings.HasPrefix(res.Errors[0], "ana@contoso.test/OneDrive/") || strings.Contains(res.Errors[0], "SECRET") {
		t.Errorf("%v %+v", err, res)
	}
	l.set(func() { l.putFail = []int{507} })
	if res, err = runRestore(t, r, sn, RestoreOptions{Paths: []string{"ana@contoso.test/OneDrive/notes.txt", "ana@contoso.test/Contacts"}}); err != nil || len(res.Errors) != 1 || !strings.Contains(res.Errors[0], "no space left") || res.Items != 2 {
		t.Errorf("%v %+v", err, res)
	}
}

func TestRestoreMailTroubles(t *testing.T) {
	l := newLiveTenant(t)
	r, sn := liveBackup(t)
	inbox := RestoreOptions{Paths: []string{"ana@contoso.test/Mail/Inbox"}, Destination: "bob@contoso.test"}
	// Broken connections and a token that ended: again, with a new one.
	l.set(func() { l.dropNext, l.expel = 2, true })
	res, err := runRestore(t, r, sn, inbox)
	if err != nil || len(res.Errors) > 0 || res.Items != 3 {
		t.Fatalf("%v %+v", err, res)
	}
	if len(l.box(t, "/Inbox")) != 2 {
		t.Error("messages missing or doubled")
	}
	for k := range l.boxes {
		if !strings.HasPrefix(k, "bob@contoso.test:") {
			t.Errorf("mail for bob in %s", k)
		}
	}
	// A second restore in the same minute has a folder of its own.
	before := len(l.boxes)
	if res, err = runRestore(t, r, sn, inbox); err != nil || len(res.Errors) > 0 || len(l.boxes) != 2*before {
		t.Errorf("second restore: %v %+v, %d folders", err, res, len(l.boxes))
	}
	// A message over the limit is left out.
	l.set(func() { l.limit = 1000 })
	if res, err = runRestore(t, r, sn, inbox); err != nil || len(res.Errors) != 1 || res.Items != 2 || !strings.Contains(res.Errors[0], "Q3_Q4_") {
		t.Errorf("limit: %v %+v", err, res)
	}
	l.set(func() { l.limit = 0 })
	// No access: this mailbox fails, the other part goes on. The server
	// here echoes the token, the result must not.
	l.set(func() { l.denied = true })
	res, err = runRestore(t, r, sn, RestoreOptions{Paths: []string{"ana@contoso.test/Mail", "ana@contoso.test/Contacts"}})
	if err != nil || len(res.Errors) != 1 || !strings.Contains(res.Errors[0], "cannot open the mailbox ana@contoso.test") || res.Items != 2 || strings.Contains(res.Errors[0], "SECRET") {
		t.Errorf("denied: %v %+v", err, res)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, c := range l.commands {
		if v, _, _ := strings.Cut(c, " "); !slices.Contains([]string{"AUTHENTICATE", "CAPABILITY", "LIST", "CREATE", "APPEND", "LOGOUT"}, v) {
			t.Errorf("IMAP command %s", c)
		}
	}
}

// A worker's connection serves the next folder too, though each folder has
// a context of its own.
func TestRestoreKeepsConnections(t *testing.T) {
	l := newLiveTenant(t)
	r, sn := liveBackup(t)
	p, err := PlanRestore(context.Background(), r, sn, RestoreOptions{Tenant: restoreTenant, Client: restoreApp, Paths: []string{"ana@contoso.test/Mail"}, SignIn: func(SignIn) {}})
	if err != nil {
		t.Fatal(err)
	}
	rs, err := p.SignInRestore(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer rs.Close()
	m := &mailer{x: rs.x, ctx: context.Background(), user: "ana@contoso.test"}
	for range 3 {
		ctx, cancel := context.WithCancel(context.Background())
		if err := m.with(ctx, 1, func(c *imapConn) (bool, error) { _, err := c.exists("x"); return err != nil, err }); err != nil {
			t.Fatal(err)
		}
		cancel()
		time.Sleep(20 * time.Millisecond) // what the end of ctx would do
	}
	m.conns[1].logout()
	l.mu.Lock()
	defer l.mu.Unlock()
	if n := len(slices.DeleteFunc(slices.Clone(l.commands), func(c string) bool { return c != "AUTHENTICATE" })); n != 1 {
		t.Errorf("%d IMAP sign-ins, want 1", n)
	}
}

func TestPlanRestore(t *testing.T) {
	newLiveTenant(t)
	r, sn := liveBackup(t)
	for _, c := range []struct {
		paths []string
		dest  string
		sites map[string]string
		want  string
		items uint64
	}{
		{nil, "", nil, "choose what", 0},
		{[]string{"nobody@contoso.test/Mail"}, "", nil, "not in the backup", 0},
		{[]string{"ana@contoso.test/Mail/Inbox/Projects_ 2026", "ana@contoso.test/Mail/Inbox"}, "", nil, "", 3},
		{[]string{"ana@contoso.test", "SharePoint"}, "bob@contoso.test", sn.M365Sites, "one account or one site", 0},
		{[]string{"SharePoint/Sales"}, "", nil, "does not hold the address", 0},
		{[]string{"SharePoint/Sales"}, "https://contoso.sharepoint.com/sites/new", nil, "", 1},
		{[]string{"SharePoint/Sales"}, "bob@contoso.test", nil, "not a SharePoint site address", 0},
		{[]string{"ana@contoso.test"}, "https://contoso.sharepoint.com/sites/new", nil, "not an account address", 0},
		{[]string{"ana@contoso.test/Mail"}, "a\r\nb@contoso.test", nil, "not an account address", 0},
	} {
		p, err := PlanRestore(context.Background(), r, sn, RestoreOptions{Paths: c.paths, Destination: c.dest, Sites: c.sites})
		if c.want != "" {
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("%v to %q: %v", c.paths, c.dest, err)
			}
			continue
		}
		if err != nil || p.Items() != c.items {
			t.Errorf("%v: %v %+v", c.paths, err, p)
		}
	}
}

type refuseAll struct{ passed int }

func (r *refuseAll) RoundTrip(*http.Request) (*http.Response, error) {
	r.passed++
	return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
}

// The gate lets the restore's calls through and nothing else.
func TestRestoreGate(t *testing.T) {
	const g = "https://graph.microsoft.com/v1.0"
	const up = "https://contoso-my.sharepoint.com/personal/ana/_api/v2.0/drive/items/1/uploadSession?guid=1&tempauth=x"
	next := &refuseAll{}
	gate := &restoreGate{next: next}
	if err := gate.upload(up, true); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"https://evil.example/up", "http://contoso.sharepoint.com/up", "https://sharepoint.com.evil.example/", "https://u@contoso.sharepoint.com/"} {
		if gate.upload(bad, true) == nil {
			t.Errorf("upload address %s taken", bad)
		}
	}
	const rename = `"@microsoft.graph.conflictBehavior":"rename"`
	for _, c := range []struct {
		ok                bool
		method, url, body string
		header            string
	}{
		{true, "GET", g + "/users/ana%40contoso.com/drive?$select=id", "", ""},
		{true, "GET", g + "/sites/contoso.sharepoint.com:/sites/a%20b:/drives", "", ""},
		{true, "GET", g + "/sites/contoso.sharepoint.com/drives", "", ""},
		{true, "POST", g + "/drives/d/items/root/children", `{"name":"a","folder":{},` + rename + `}`, ""},
		{true, "POST", g + "/drives/d/items/i:/a%2Fb.txt:/createUploadSession", `{"item":{` + rename + `}}`, ""},
		{true, "PUT", g + "/drives/d/items/i:/a.txt:/content?@microsoft.graph.conflictBehavior=rename", "", ""},
		{true, "POST", g + "/users/a/calendars", `{"name":"x"}`, ""},
		{true, "POST", g + "/users/a/calendars/c/events", `{"subject":"x"}`, ""},
		{true, "POST", g + "/users/a/contactFolders/c/contacts", `{}`, ""},
		{true, "PUT", up, "x", ""},
		{true, "GET", up, "", ""},
		{true, "POST", "https://login.microsoftonline.com/t/oauth2/v2.0/token", "a=b", ""},

		{false, "DELETE", up, "", ""},
		{false, "POST", up, "", ""},
		{false, "PUT", up, "x", "Authorization"},
		{false, "PUT", up + "1", "x", ""},
		{false, "DELETE", g + "/drives/d/items/i", "", ""},
		{false, "PATCH", g + "/drives/d/items/i", `{"name":"b"}`, ""},
		{false, "PUT", g + "/drives/d/items/i/content", "x", ""},
		{false, "PUT", g + "/drives/d/items/i:/a.txt:/content", "x", ""},
		{false, "PUT", g + "/drives/d/items/i:/a.txt:/content?@microsoft.graph.conflictBehavior=replace", "x", ""},
		{false, "POST", g + "/drives/d/items/i/createUploadSession", `{"item":{` + rename + `}}`, ""},
		{false, "POST", g + "/drives/d/items/i:/a:/createUploadSession", `{"item":{"@microsoft.graph.conflictBehavior":"replace"}}`, ""},
		{false, "POST", g + "/drives/d/items/i:/a:/createUploadSession", `{}`, ""},
		{false, "POST", g + "/drives/d/items/i/children", `{"name":"a","file":{},` + rename + `}`, ""},
		{false, "POST", g + "/drives/d/items/i/permanentDelete", `{}`, ""},
		{false, "POST", g + "/drives/d/items/i/copy", `{}`, ""},
		{false, "POST", g + "/users/a/sendMail", `{}`, ""},
		{false, "POST", g + "/users/a/messages", `{}`, ""},
		{false, "POST", g + "/users/a/messages/m/move", `{}`, ""},
		{false, "DELETE", g + "/users/a/calendars/c", "", ""},
		{false, "POST", g + "/users/a/calendars/c/events", `{"attendees":[]}`, ""},
		{false, "POST", g + "/users/a/calendars/c/events", `{"isOnlineMeeting":true}`, ""},
		{false, "POST", g + "/$batch", `{}`, ""},
		{false, "POST", g + "/users/a/contactFolders", `{}`, "X-HTTP-Method-Override"},
		{false, "GET", g + "/users/a/messages", "", ""},
		{false, "GET", "https://graph.microsoft.com/beta/users/a/drive", "", ""},
		{false, "GET", "https://graph.microsoft.com.evil.example/v1.0/users/a/drive", "", ""},
		{false, "GET", "http://graph.microsoft.com/v1.0/users/a/drive", "", ""},
		{false, "GET", "https://login.microsoftonline.com/t/oauth2/v2.0/token", "", ""},
		{false, "GET", "https://example.com/", "", ""},
	} {
		req, err := http.NewRequest(c.method, c.url, strings.NewReader(c.body))
		if err != nil {
			t.Fatal(err)
		}
		if c.header != "" {
			req.Header.Set(c.header, "DELETE")
		}
		before := next.passed
		_, err = gate.RoundTrip(req)
		if (err == nil) != c.ok || (next.passed > before) != c.ok {
			t.Errorf("%s %s %s: %v", c.method, c.url, c.body, err)
		}
		if err != nil && strings.Contains(err.Error(), "tempauth") {
			t.Errorf("the refusal tells the address: %v", err)
		}
	}
	for _, v := range []string{"DELETE", "STORE", "UID STORE", "UID EXPUNGE", "EXPUNGE", "MOVE", "UID MOVE", "RENAME", "COPY", "SELECT", "CLOSE", "SETACL", "UNSUBSCRIBE", "create", ""} {
		if imapAllowed(v, "") == nil {
			t.Errorf("IMAP %s allowed", v)
		}
	}
	if imapAllowed("CREATE", "\"a\"\r\nB9 DELETE INBOX") == nil || imapAllowed("CREATE", `"a"`) != nil {
		t.Error("IMAP arguments")
	}
}

func TestIMAPNames(t *testing.T) {
	// RFC 3501 5.1.3 and names people use.
	for in, want := range map[string]string{
		"~peter/mail/台北/日本語": "~peter/mail/&U,BTFw-/&ZeVnLIqe-",
		"R&D":                "R&-D",
		"Поруке":             "&BB8EPgRABEMEOgQ1-",
		"smile 😀":            "smile &2D3eAA-",
		"line\r\nend":        "line&AA0ACg-end",
	} {
		if got := utf7(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
	if q := imapQuote(`a"b\c`); q != `"a\"b\\c"` {
		t.Error(q)
	}
}

func TestMessageDate(t *testing.T) {
	head := "Received: from a by b; Wed, 30 Sep 2026 09:15:42 +0200\r\nDate: Wed, 30 Sep 2026 07:10:00 +0000\r\n\r\nx"
	mod := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for _, c := range []struct{ name, head, want string }{
		{"2026-09-30 0715 Hi [1].eml", head, "2026-09-30T07:15:42Z"},
		{"2026-09-29 0715 Hi [1].eml", head, "2026-09-29T07:15:00Z"},
		{"Hi.eml", head, "2026-09-30T07:15:42Z"},
		{"Hi.eml", "no header", "2026-12-01T00:00:00Z"},
	} {
		if got := messageDate(&repo.Node{Name: c.name, ModTime: mod}, []byte(c.head)).Format(time.RFC3339); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
}

// Every recurrence the backup writes comes back as Graph had it.
func TestRecurrenceRoundTrip(t *testing.T) {
	for _, p := range []string{
		`{"pattern":{"interval":3,"type":"daily"},"range":{"startDate":"2026-10-05","type":"noEnd"}}`,
		`{"pattern":{"daysOfWeek":["monday","friday"],"firstDayOfWeek":"sunday","interval":1,"type":"weekly"},"range":{"numberOfOccurrences":10,"startDate":"2026-10-05","type":"numbered"}}`,
		`{"pattern":{"dayOfMonth":5,"interval":1,"type":"absoluteMonthly"},"range":{"endDate":"2027-10-05","startDate":"2026-10-05","type":"endDate"}}`,
		`{"pattern":{"daysOfWeek":["monday"],"index":"first","interval":2,"type":"relativeMonthly"},"range":{"startDate":"2026-10-05","type":"noEnd"}}`,
		`{"pattern":{"dayOfMonth":5,"interval":1,"month":10,"type":"absoluteYearly"},"range":{"startDate":"2026-10-05","type":"noEnd"}}`,
		`{"pattern":{"daysOfWeek":["monday"],"index":"last","interval":1,"month":10,"type":"relativeYearly"},"range":{"startDate":"2026-10-05","type":"noEnd"}}`,
	} {
		e := &Event{Start: dateTimeTZ{DateTime: "2026-10-05T08:00:00"}, End: dateTimeTZ{DateTime: "2026-10-05T09:00:00"}}
		if err := json.Unmarshal([]byte(p), &e.Recurrence); err != nil {
			t.Fatal(err)
		}
		ev, zoneless, err := graphEvent(e.ICS())
		if err != nil {
			t.Fatal(err)
		}
		if got, _ := json.Marshal(ev["recurrence"]); string(got) != p || !zoneless {
			t.Errorf("got  %s\nwant %s", got, p)
		}
	}
	for _, bad := range []string{"", "BEGIN:VCALENDAR", "BEGIN:VEVENT\r\nDTSTART:x\r\nDTEND:y", "BEGIN:VEVENT\r\nDTSTART:20261005T080000Z\r\nDTEND:20261005T080000Z\r\nRRULE:FREQ=HOURLY"} {
		if _, _, err := graphEvent([]byte(bad)); err == nil {
			t.Errorf("%q taken", bad)
		}
	}
}

func TestContactRoundTrip(t *testing.T) {
	born := time.Date(1980, 5, 1, 0, 0, 0, 0, time.UTC)
	in := Contact{DisplayName: "Ana; Anić, dr", GivenName: "Ana", Surname: "Anić", MiddleName: "M", Title: "dr", NickName: "A", CompanyName: "A;B", Department: "IT", JobTitle: "Boss",
		EmailAddresses: []emailAddress{{Address: "ana@x.test"}}, BusinessPhones: []string{"1"}, HomePhones: []string{"2", "3"}, MobilePhone: "4",
		HomeAddress: physicalAddress{Street: "Long street 1\nfloor 2", City: "Niš", PostalCode: "18000", CountryOrRegion: "Serbia"}, Birthday: &born,
		PersonalNotes: strings.Repeat("noteš, ", 40), BusinessHomePage: "https://x.test/a:b", Categories: []string{"a,b", "c"}}
	m, err := graphContact(in.VCard())
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(m)
	var out Contact
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	in.EmailAddresses[0].Name = in.DisplayName
	x, _ := json.Marshal(in)
	y, _ := json.Marshal(out)
	if string(x) != string(y) {
		t.Errorf("got  %s\nwant %s", y, x)
	}
	if _, err := graphContact([]byte("hello:x")); err == nil {
		t.Error("no contact taken")
	}
}
