package m365

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/repo"
)

// fakeTenant is a tenant whose accounts and drives a test can change.
type fakeTenant struct {
	mu       sync.Mutex
	users    map[string]string // ID -> user principal name
	drives   map[string]map[string]*fakeItem
	sites    map[string][2]string // ID -> name, address
	delta    bool                 // answers the delta request
	lie      string               // folder whose entries the delta request leaves out
	requests map[string]int       // by kind
	bare     map[string]bool      // sites without a document library
	broken   string               // address of a site that cannot be read
	content  int
}

type fakeItem struct {
	id, parent, name string
	folder           bool
	body             string
	at               time.Time
}

func newFakeTenant(t *testing.T) *fakeTenant {
	f := &fakeTenant{users: map[string]string{}, drives: map[string]map[string]*fakeItem{}, sites: map[string][2]string{}, delta: true, requests: map[string]int{}}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	l, g := LoginURL, GraphURL
	t.Cleanup(func() { LoginURL, GraphURL = l, g })
	LoginURL, GraphURL = srv.URL, srv.URL+"/v1.0"
	return f
}

func (f *fakeTenant) json(it *fakeItem) map[string]any {
	m := map[string]any{"id": it.id, "name": it.name, "lastModifiedDateTime": it.at, "parentReference": map[string]string{"id": it.parent}}
	if it.folder {
		n := 0
		for _, x := range f.of(it) {
			if x.parent == it.id {
				n++
			}
		}
		m["folder"] = map[string]int{"childCount": n}
	} else {
		m["file"], m["size"] = map[string]any{}, len(it.body)
	}
	return m
}

// of is the drive an item is in.
func (f *fakeTenant) of(it *fakeItem) map[string]*fakeItem {
	for _, d := range f.drives {
		if d[it.id] == it {
			return d
		}
	}
	return nil
}

func (f *fakeTenant) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	gone := func() {
		w.WriteHeader(404)
		out(map[string]any{"error": map[string]string{"code": "itemNotFound", "message": r.URL.Path}})
	}
	if strings.HasSuffix(r.URL.Path, "/token") {
		out(map[string]any{"access_token": "e30.e30.sig", "expires_in": 3600})
		return
	}
	p := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1.0"), "/"), "/")
	switch {
	case p[0] == "users" && len(p) == 1:
		var v []map[string]string
		for id, n := range f.users {
			v = append(v, map[string]string{"id": id, "userPrincipalName": n})
		}
		out(map[string]any{"value": v})
	case p[0] == "users" && len(p) == 2:
		for id, n := range f.users {
			if strings.EqualFold(n, p[1]) || id == p[1] {
				out(map[string]string{"id": id, "userPrincipalName": n})
				return
			}
		}
		gone()
	case p[0] == "users" && p[2] == "drive":
		if f.drives["d-"+p[1]] == nil {
			gone()
			return
		}
		out(map[string]string{"id": "d-" + p[1]})
	case p[0] == "sites" && p[1] == "getAllSites":
		var v []map[string]string
		for id, s := range f.sites {
			v = append(v, map[string]string{"id": id, "displayName": s[0], "webUrl": s[1]})
		}
		out(map[string]any{"value": v})
	case p[0] == "sites" && f.broken != "" && strings.Contains(r.URL.Path, f.broken):
		w.WriteHeader(400)
		out(map[string]any{"error": map[string]string{"code": "generalException", "message": "broken"}})
	case p[0] == "sites" && p[len(p)-1] != "drives": // by its ID or address
		for id, s := range f.sites {
			if path := strings.TrimPrefix(s[1], "https://t.test"); len(p) == 2 && p[1] == id || strings.HasSuffix(r.URL.Path, "/sites/t.test:"+path+":") {
				out(map[string]string{"id": id, "displayName": s[0], "webUrl": s[1]})
				return
			}
		}
		gone()
	case p[0] == "sites" && f.bare[p[1]]:
		out(map[string]any{"value": []any{}})
	case p[0] == "sites":
		out(map[string]any{"value": []map[string]string{{"id": "d-" + p[1], "name": "Documents"}}})
	case p[0] == "drives" && len(p) == 4 && p[2] == "root" && p[3] == "delta":
		f.requests["delta"]++
		if !f.delta {
			gone()
			return
		}
		v := []any{map[string]any{"id": "root-" + p[1], "name": "root", "root": map[string]any{}, "folder": map[string]int{}}}
		for _, it := range f.drives[p[1]] {
			m := f.json(it)
			if it.parent == "root" {
				m["parentReference"] = map[string]string{"id": "root-" + p[1]}
			}
			if f.lie != "" && it.parent == f.lie {
				continue
			}
			old := map[string]any{}
			for k, x := range m {
				old[k] = x
			}
			old["name"] = "an earlier name"
			v = append(v, old, m) // the last occurrence counts
		}
		v = append(v, map[string]any{"id": "x-deleted", "deleted": map[string]string{"state": "deleted"}})
		out(map[string]any{"value": v, "@odata.deltaLink": GraphURL + "/never"})
	case p[0] == "drives" && p[len(p)-1] == "children":
		f.requests["children"]++
		v := []any{}
		for _, it := range f.drives[p[1]] {
			if it.parent == p[3] {
				v = append(v, f.json(it))
			}
		}
		out(map[string]any{"value": v})
	case p[0] == "drives" && p[len(p)-1] == "content":
		f.content++
		_, _ = w.Write([]byte(f.drives[p[1]][p[3]].body))
	default:
		gone()
	}
}

// change makes random changes to a drive.
func (f *fakeTenant) change(rnd *rand.Rand, drive string, n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	d := f.drives[drive]
	if d == nil {
		d = map[string]*fakeItem{}
		f.drives[drive] = d
	}
	pick := func(folder bool) *fakeItem {
		var ids []string
		for i := range 10000 {
			id := fmt.Sprintf("%s-%d", drive, i)
			if it := d[id]; it != nil && it.folder == folder {
				ids = append(ids, id)
			}
		}
		if len(ids) == 0 {
			return nil
		}
		return d[ids[rnd.IntN(len(ids))]]
	}
	below := func(it *fakeItem, id string) bool {
		for it != nil {
			if it.id == id {
				return true
			}
			it = d[it.parent]
		}
		return false
	}
	for range n {
		at := time.Date(2026, 1, 1, 0, 0, rnd.IntN(1e6), 0, time.UTC)
		switch k := rnd.IntN(10); {
		case k < 6:
			id := fmt.Sprintf("%s-%d", drive, rnd.IntN(10000))
			parent := "root"
			if x := pick(true); x != nil && rnd.IntN(4) > 0 {
				parent = x.id
			}
			if d[id] == nil {
				d[id] = &fakeItem{id: id, parent: parent, name: "n" + id, folder: k < 2, body: strings.Repeat(id, 1+rnd.IntN(20)), at: at}
			}
		case k == 6: // changed
			if x := pick(false); x != nil {
				x.body, x.at = x.body+"+", at
			}
		case k == 7: // moved with all it holds
			x, to := pick(rnd.IntN(2) == 0), pick(true)
			if x != nil && to != nil && !below(to, x.id) {
				x.parent = to.id
			}
		case k == 8: // renamed
			if x := pick(rnd.IntN(2) == 0); x != nil {
				x.name += "r"
			}
		case k == 9: // deleted with all it holds
			if x := pick(rnd.IntN(3) == 0); x != nil {
				var gone []string
				for id, y := range d {
					if below(y, x.id) {
						gone = append(gone, id)
					}
				}
				for _, id := range gone {
					delete(d, id)
				}
			}
		}
	}
}

// contents lists every path of a snapshot with its size and blobs.
func contents(t *testing.T, r *repo.Repository, id repo.ID, at string, out map[string]string) map[string]string {
	t.Helper()
	if out == nil {
		out = map[string]string{}
	}
	tr, err := r.LoadTree(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range tr.Nodes {
		p := at + "/" + n.Name
		if n.Type == repo.NodeDir {
			out[p] = "folder"
			contents(t, r, *n.Subtree, p, out)
		} else {
			out[p] = fmt.Sprint(n.Size, n.ModTime, n.Content)
		}
	}
	return out
}

func sameContents(t *testing.T, what string, a, b map[string]string) {
	t.Helper()
	for p, v := range a {
		if b[p] != v {
			t.Fatalf("%s: %s: %q and %q", what, p, v, b[p])
		}
	}
	if len(a) != len(b) {
		t.Fatalf("%s: %d and %d entries", what, len(a), len(b))
	}
}

var testCreds = Credentials{Tenant: "t.test", Client: "app", Secret: "s"}

// The listing of the whole drive gives the same backup as asking folder by
// folder, after any changes, with far fewer requests.
func TestWholeDriveListingEqualsWalk(t *testing.T) {
	f := newFakeTenant(t)
	f.users["u1"], f.users["u2"] = "ana@t.test", "bob@t.test"
	r := newRepo(t)
	ctx := context.Background()
	seed := uint64(time.Now().UnixNano())
	rnd := rand.New(rand.NewPCG(seed, 1)) // #nosec G404 -- test data
	t.Logf("seed %d", seed)
	var parent *repo.Snapshot
	for round := range 12 {
		f.change(rnd, "d-u1", 60)
		f.change(rnd, "d-u2", 40)
		run := func(delta bool, parent *repo.Snapshot) *Result {
			f.mu.Lock()
			f.delta, f.requests = delta, map[string]int{}
			f.mu.Unlock()
			res, err := Backup(ctx, r, NewClient(testCreds), Options{OneDrive: true, Parent: parent})
			if err != nil || len(res.Snapshot.Stats.Errors) > 0 {
				t.Fatalf("round %d delta %v: %v %+v", round, delta, err, res)
			}
			return res
		}
		walk := run(false, nil)
		n := f.requests["children"]
		flat := run(true, parent)
		sameContents(t, fmt.Sprintf("round %d", round), contents(t, r, walk.Snapshot.Tree, "", nil), contents(t, r, flat.Snapshot.Tree, "", nil))
		if got := f.requests["children"]; got != 2 || n < 4 {
			t.Errorf("round %d: %d folder requests, %d before", round, got, n)
		}
		parent = flat.Snapshot
	}
	// A folder the listing is wrong about is asked for itself.
	f.mu.Lock()
	for id, it := range f.drives["d-u1"] {
		if it.folder {
			for _, x := range f.drives["d-u1"] {
				if x.parent == id && !x.folder {
					f.lie = id
				}
			}
		}
	}
	lie := f.lie
	f.delta, f.requests = true, map[string]int{}
	f.mu.Unlock()
	if lie == "" {
		t.Skip("no folder with a file")
	}
	res, err := Backup(ctx, r, NewClient(testCreds), Options{OneDrive: true, Parent: parent})
	if err != nil {
		t.Fatal(err)
	}
	sameContents(t, "a wrong listing", contents(t, r, parent.Tree, "", nil), contents(t, r, res.Snapshot.Tree, "", nil))
}

// An account or site deleted in the tenant stays in the backups until it is
// removed there; a renamed one goes on without being stored twice.
func TestGoneAndRenamed(t *testing.T) {
	f := newFakeTenant(t)
	f.users["u1"], f.users["u2"], f.users["u3"] = "ana@t.test", "bob@t.test", "eva@t.test"
	f.sites["s1"], f.sites["s2"] = [2]string{"Sales", "https://t.test/sites/sales"}, [2]string{"HR", "https://t.test/sites/hr"}
	file := func(drive, name, body string) {
		f.drives[drive] = map[string]*fakeItem{drive + "-1": {id: drive + "-1", parent: "root", name: name, body: body, at: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}}
	}
	for _, u := range []string{"u1", "u2", "u3", "s1", "s2"} {
		file("d-"+u, u+".txt", "content of "+u)
	}
	r := newRepo(t)
	ctx := context.Background()
	o := Options{OneDrive: true, SharePoint: true}
	run := func() (*Result, map[string]string) {
		t.Helper()
		f.content = 0
		res, err := Backup(ctx, r, NewClient(testCreds), o)
		if err != nil {
			t.Fatal(err)
		}
		o.Parent = res.Snapshot
		return res, contents(t, r, res.Snapshot.Tree, "", nil)
	}
	has := func(c map[string]string, want ...string) {
		t.Helper()
		n := 0
		for p, v := range c {
			if v != "folder" {
				n++
			}
			_ = p
		}
		for _, p := range want {
			if c[p] == "" {
				t.Errorf("%s is missing in %v", p, c)
			}
		}
		if n != len(want) {
			t.Errorf("%d files, want %d: %v", n, len(want), c)
		}
	}
	first, c := run()
	has(c, "/ana@t.test/OneDrive/u1.txt", "/bob@t.test/OneDrive/u2.txt", "/eva@t.test/OneDrive/u3.txt", "/SharePoint/Sales/Documents/s1.txt", "/SharePoint/HR/Documents/s2.txt")

	// Bob and HR are deleted, Eva and Sales renamed.
	delete(f.users, "u2")
	delete(f.sites, "s2")
	f.users["u3"] = "eva.new@t.test"
	f.sites["s1"] = [2]string{"Sales Team", "https://t.test/sites/sales"}
	var res *Result
	for range 2 {
		res, c = run()
		has(c, "/ana@t.test/OneDrive/u1.txt", "/bob@t.test/OneDrive/u2.txt", "/eva.new@t.test/OneDrive/u3.txt", "/SharePoint/Sales Team/Documents/s1.txt", "/SharePoint/HR/Documents/s2.txt")
		if len(res.Gone) != 2 || res.Gone[0].Name != "bob@t.test" || res.Gone[1].Name != "https://t.test/sites/hr" || !res.Gone[0].Since.Equal(first.Snapshot.Time) {
			t.Fatalf("gone: %+v, want since %s", res.Gone, first.Snapshot.Time)
		}
		if f.content != 0 || len(res.Snapshot.Stats.Errors) != 0 || res.Snapshot.Stats.Files != 5 {
			t.Errorf("%d downloads, errors %v, %d files", f.content, res.Snapshot.Stats.Errors, res.Snapshot.Stats.Files)
		}
	}
	// A new account with Bob's address does not get, nor replace, his files.
	f.users["u9"] = "bob@t.test"
	file("d-u9", "u9.txt", "the new Bob")
	_, c = run()
	has(c, "/ana@t.test/OneDrive/u1.txt", "/bob@t.test/OneDrive/u9.txt", "/bob@t.test (former)/OneDrive/u2.txt", "/eva.new@t.test/OneDrive/u3.txt",
		"/SharePoint/Sales Team/Documents/s1.txt", "/SharePoint/HR/Documents/s2.txt")
	res, _ = run()
	if len(res.Gone) != 2 || res.Gone[0].Name != "bob@t.test (former)" || !res.Gone[0].Since.Equal(first.Snapshot.Time) {
		t.Errorf("gone after the new account: %+v", res.Gone)
	}
	// Removed by the administrator; one that is there again is told.
	o.Forget = []string{"bob@t.test (former)", "https://t.test/sites/hr", "ana@t.test"}
	res, c = run()
	has(c, "/ana@t.test/OneDrive/u1.txt", "/bob@t.test/OneDrive/u9.txt", "/eva.new@t.test/OneDrive/u3.txt", "/SharePoint/Sales Team/Documents/s1.txt")
	if len(res.Gone) != 0 || len(res.Back) != 1 || res.Back[0] != "ana@t.test" {
		t.Errorf("after the removal: gone %+v, back %v", res.Gone, res.Back)
	}
	o.Forget = nil

	// Named accounts, and one the administrator excludes.
	delete(f.users, "u1")
	o.Users, o.SharePoint = []string{"ana@t.test", "eva.new@t.test", "nobody@t.test"}, false
	res, c = run()
	has(c, "/ana@t.test/OneDrive/u1.txt", "/eva.new@t.test/OneDrive/u3.txt")
	if len(res.Gone) != 1 || len(res.Snapshot.Stats.Errors) != 1 || !strings.Contains(res.Snapshot.Stats.Errors[0], "nobody@t.test") {
		t.Errorf("named: gone %+v errors %v", res.Gone, res.Snapshot.Stats.Errors)
	}
	// Excluded: one that is there goes, one that is gone stays until it is removed.
	o.Users, o.ExcludeUsers = nil, []string{"ANA@t.test", "eva.new@t.test"}
	if _, c = run(); c["/ana@t.test/OneDrive/u1.txt"] == "" || c["/eva.new@t.test/OneDrive/u3.txt"] != "" {
		t.Errorf("excluded: %v", c)
	}
	o.ExcludeUsers = nil
	run()
	// The tenant answers with no accounts at all: nothing is lost, and it is told.
	f.users = map[string]string{}
	res, c = run()
	if c["/eva.new@t.test/OneDrive/u3.txt"] == "" || c["/bob@t.test/OneDrive/u9.txt"] == "" {
		t.Errorf("an empty list of accounts removed them: %v", c)
	}
	_ = res
}

// Whatever is changed in the job, an account or site that is gone stays in the
// backups until an administrator removes it.
func TestGoneStaysWhateverTheJobCovers(t *testing.T) {
	const ana, bob, eva, sales, hr = "/ana@t.test/OneDrive/u1.txt", "/bob@t.test/OneDrive/u2.txt", "/eva@t.test/OneDrive/u3.txt",
		"/SharePoint/Sales/Documents/s1.txt", "/SharePoint/HR/Documents/s2.txt"
	everything := Options{OneDrive: true, SharePoint: true}
	for name, x := range map[string]struct {
		o    Options
		want []string
	}{
		"everything":       {everything, []string{ana, bob, eva, sales, hr}},
		"a list":           {Options{OneDrive: true, SharePoint: true, Users: []string{"ana@t.test"}, Sites: []string{"https://t.test/sites/sales"}}, []string{ana, bob, sales, hr}},
		"excluded":         {Options{OneDrive: true, SharePoint: true, ExcludeUsers: []string{"bob@t.test", "eva@t.test"}, ExcludeSites: []string{"https://t.test/sites/hr"}}, []string{ana, bob, sales, hr}},
		"without sites":    {Options{OneDrive: true, Users: []string{"ana@t.test"}}, []string{ana, bob, hr}},
		"without accounts": {Options{SharePoint: true, Users: []string{"eva@t.test"}}, []string{bob, sales, hr}},
		"removed":          {Options{OneDrive: true, Users: []string{"ana@t.test"}, Forget: []string{"bob@t.test", "https://t.test/sites/hr"}}, []string{ana}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeTenant(t)
			f.users["u1"], f.users["u2"], f.users["u3"] = "ana@t.test", "bob@t.test", "eva@t.test"
			f.sites["s1"], f.sites["s2"] = [2]string{"Sales", "https://t.test/sites/sales"}, [2]string{"HR", "https://t.test/sites/hr"}
			for _, u := range []string{"u1", "u2", "u3", "s1", "s2"} {
				d := "d-" + u
				f.drives[d] = map[string]*fakeItem{d + "-1": {id: d + "-1", parent: "root", name: u + ".txt", body: u, at: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}}
			}
			r := newRepo(t)
			var parent *repo.Snapshot
			run := func(o Options) *Result {
				t.Helper()
				o.Parent = parent
				res, err := Backup(context.Background(), r, NewClient(testCreds), o)
				if err != nil {
					t.Fatal(err)
				}
				parent = res.Snapshot
				return res
			}
			run(everything)
			delete(f.users, "u2")
			delete(f.sites, "s2")
			run(everything)
			for range 2 {
				res := run(x.o)
				var got []string
				for p, v := range contents(t, r, res.Snapshot.Tree, "", nil) {
					if v != "folder" {
						got = append(got, p)
					}
				}
				slices.Sort(got)
				slices.Sort(x.want)
				if !slices.Equal(got, x.want) || len(res.Snapshot.Stats.Errors) != 0 {
					t.Errorf("%v, want %v; errors %v", got, x.want, res.Snapshot.Stats.Errors)
				}
				if gone := name != "removed"; gone != (len(res.Gone) == 2) {
					t.Errorf("told as gone: %+v", res.Gone)
				}
			}
		})
	}
}

// A job that names its accounts and sites: one that was renamed is still read,
// and the data of one whose address was given to somebody new stays.
func TestNamedAccountsRenamedAndReused(t *testing.T) {
	f := newFakeTenant(t)
	f.users["u1"], f.users["u2"] = "ana@t.test", "bob@t.test"
	f.sites["s1"], f.sites["s2"] = [2]string{"Sales", "https://t.test/sites/sales"}, [2]string{"HR", "https://t.test/sites/hr"}
	file := func(drive, name string) {
		f.drives[drive] = map[string]*fakeItem{drive + "-1": {id: drive + "-1", parent: "root", name: name, body: name, at: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}}
	}
	for _, u := range []string{"u1", "u2", "s1", "s2"} {
		file("d-"+u, u+".txt")
	}
	r := newRepo(t)
	o := Options{OneDrive: true, SharePoint: true, Users: []string{"ana@t.test", "bob@t.test"}, Sites: []string{"https://t.test/sites/sales", "https://t.test/sites/hr"}}
	run := func(what string, want ...string) *Result {
		t.Helper()
		res, err := Backup(context.Background(), r, NewClient(testCreds), o)
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		o.Parent = res.Snapshot
		c := contents(t, r, res.Snapshot.Tree, "", nil)
		n := 0
		for _, v := range c {
			if v != "folder" {
				n++
			}
		}
		for _, p := range want {
			if c[p] == "" {
				t.Errorf("%s: %s is missing in %v", what, p, c)
			}
		}
		if n != len(want) {
			t.Errorf("%s: %d files, want %d: %v", what, n, len(want), c)
		}
		return res
	}
	run("first", "/ana@t.test/OneDrive/u1.txt", "/bob@t.test/OneDrive/u2.txt", "/SharePoint/Sales/Documents/s1.txt", "/SharePoint/HR/Documents/s2.txt")

	// Renamed, and new files since: more than once, so the ID must stay known.
	f.users["u1"] = "ana.new@t.test"
	f.sites["s1"] = [2]string{"Sales", "https://t.test/sites/sales2"}
	for _, name := range []string{"later.txt", "last.txt"} {
		file("d-u1", name)
		file("d-s1", "s-"+name)
		res := run("renamed", "/ana@t.test/OneDrive/"+name, "/bob@t.test/OneDrive/u2.txt", "/SharePoint/Sales/Documents/s-"+name, "/SharePoint/HR/Documents/s2.txt")
		if len(res.Renamed) != 2 || len(res.Gone) != 0 || len(res.Snapshot.Stats.Errors) != 0 {
			t.Errorf("renamed: %v gone %+v errors %v", res.Renamed, res.Gone, res.Snapshot.Stats.Errors)
		}
	}

	// Deleted, and the addresses given to somebody new.
	delete(f.users, "u2")
	delete(f.sites, "s2")
	f.users["u8"] = "bob@t.test"
	f.sites["s8"] = [2]string{"HR", "https://t.test/sites/hr"}
	file("d-u8", "u8.txt")
	file("d-s8", "s8.txt")
	all := []string{"/ana@t.test/OneDrive/last.txt", "/bob@t.test/OneDrive/u8.txt", "/bob@t.test (former)/OneDrive/u2.txt",
		"/SharePoint/Sales/Documents/s-last.txt", "/SharePoint/HR/Documents/s8.txt", "/SharePoint/HR (former)/Documents/s2.txt"}
	run("reused", all...)
	res := run("reused, once more", all...)
	if len(res.Gone) != 2 || len(res.Snapshot.Stats.Errors) != 0 {
		t.Errorf("reused: gone %+v errors %v", res.Gone, res.Snapshot.Stats.Errors)
	}
	// One failed look at the address drops neither of the two sites.
	f.broken = "/sites/hr"
	for range 4 {
		if res = run("unread", all...); len(res.Snapshot.Stats.Errors) != 1 || len(res.Gone) != 2 {
			t.Errorf("unread: gone %+v errors %v", res.Gone, res.Snapshot.Stats.Errors)
		}
	}
	f.broken = ""
	// The new site gets another address: it is still found.
	f.sites["s8"] = [2]string{"HR", "https://t.test/sites/people"}
	if res = run("the new one renamed", all...); len(res.Renamed) != 3 || len(res.Snapshot.Stats.Errors) != 0 {
		t.Errorf("renamed after a reuse: %v %v", res.Renamed, res.Snapshot.Stats.Errors)
	}
	f.sites["s8"] = [2]string{"HR", "https://t.test/sites/hr"}
	// Removed by the administrator, and one that is there again.
	o.Forget = []string{"https://t.test/sites/hr", "https://t.test/sites/hr (former)"}
	if res = run("removed", all[0], all[1], all[2], all[3], all[4]); len(res.Back) != 1 {
		t.Errorf("back: %v", res.Back)
	}
	o.Forget = nil
	// A site whose libraries are no longer listed keeps them, and it is told.
	f.bare = map[string]bool{"s8": true}
	if res = run("no libraries", all[0], all[1], all[2], all[3], all[4]); len(res.Snapshot.Stats.Errors) != 1 {
		t.Errorf("no libraries: %v", res.Snapshot.Stats.Errors)
	}
	// Nobody is left: every run says that nothing new is backed up.
	f.users = map[string]string{}
	for range 2 {
		res = run("nobody", all[0], all[1], all[2], all[3], all[4])
		if e := strings.Join(res.Snapshot.Stats.Errors, "\n"); !strings.Contains(e, "nothing new is backed up") {
			t.Errorf("nobody left: %s", e)
		}
	}
}

// A drive for which there is no room in memory is read folder by folder.
func TestDriveListingIsBounded(t *testing.T) {
	old := maxDriveItems
	maxDriveItems = 3
	defer func() { maxDriveItems = old }()
	f := newFakeTenant(t)
	f.users["u1"] = "ana@t.test"
	f.change(rand.New(rand.NewPCG(1, 1)), "d-u1", 80) // #nosec G404 -- test data
	r, c := newRepo(t), NewClient(testCreds)
	res, err := Backup(context.Background(), r, c, Options{OneDrive: true})
	if err != nil || len(res.Snapshot.Stats.Errors) != 0 || f.requests["children"] < 3 {
		t.Fatalf("%v %+v, %d folder requests", err, res, f.requests["children"])
	}
	if c.held.Load() != 0 {
		t.Errorf("%d items still counted", c.held.Load())
	}
}

func TestServiceOfNextLink(t *testing.T) {
	for u, want := range map[string]string{"/users/a1/mailFolders/x/messages": "mailbox a1", "/users('a1')/mailFolders('x')/messages?$skip=9": "mailbox a1", "/users/a1/drive": "files", "/drives/d/root/delta": "files"} {
		if got := serviceOf(GraphURL + u); got != want {
			t.Errorf("%s: %s, want %s", u, got, want)
		}
	}
}
