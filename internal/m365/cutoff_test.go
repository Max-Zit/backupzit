package m365

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/repo"
)

// cutOff sends the first half of a body and closes the connection.
func cutOff(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Length", "100000")
	_, _ = w.Write([]byte(body))
	w.(http.Flusher).Flush()
	panic(http.ErrAbortHandler)
}

// A download that is cut off ends: read again once, then an item error. The
// chunker took the error for a short read and asked again without end, at
// 100 % CPU (likely #190).
func TestBackupCutOffDownload(t *testing.T) {
	srv := newFakeGraph(t)
	inner := srv.Config.Handler
	var once, always atomic.Int32
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/messages/m1/$value") && once.Add(1) == 1:
			cutOff(w, "Subject: ")
		case strings.HasSuffix(r.URL.Path, "/messages/m3/$value"):
			always.Add(1)
			cutOff(w, "Subject: ")
		}
		inner.ServeHTTP(w, r)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	r := newRepo(t)
	c := NewClient(Credentials{Tenant: "contoso.test", Client: "app", Secret: "s3cret"})
	res, err := Backup(ctx, r, c, Options{Mail: true})
	if err != nil {
		t.Fatal(err)
	}
	if once.Load() != 2 || always.Load() != 2 {
		t.Errorf("tries: %d and %d, want 2 and 2", once.Load(), always.Load())
	}
	if len(res.ItemErrors) != 1 || !strings.Contains(res.Snapshot.Stats.Errors[0], "cut off") {
		t.Errorf("errors %q", res.Snapshot.Stats.Errors)
	}
}

// A list that fails keeps what the previous backup has of the folder: else it
// would drop out of the new backups and retention delete the last ones.
func TestBackupKeepsUnlistedFolders(t *testing.T) {
	all := []string{"ana@contoso.test/Mail/Inbox/Projects_ 2026", "ana@contoso.test/Mail/Sent Items", "ana@contoso.test/OneDrive/Documents/offer.docx",
		"ana@contoso.test/OneDrive/notes.txt", "ana@contoso.test/Calendar/Calendar", "ana@contoso.test/Contacts/Suppliers", "SharePoint/Sales/Documents/policy.pdf"}
	files := func(t *testing.T, r *repo.Repository, sn *repo.Snapshot) (n int) {
		var walk func(id repo.ID)
		walk = func(id repo.ID) {
			tr, err := r.LoadTree(context.Background(), id)
			if err != nil {
				t.Fatal(err)
			}
			for _, x := range tr.Nodes {
				if x.Type == repo.NodeDir {
					walk(*x.Subtree)
				} else {
					n++
				}
			}
		}
		walk(sn.Tree)
		return n
	}
	for _, path := range []string{
		"/users/u-ana/mailFolders", "/users/u-ana/mailFolders/f-inbox/childFolders", "/users/u-ana/mailFolders/f-inbox/messages", "/users/u-ana/mailFolders/f-proj/messages",
		"/users/u-ana/drive", "/drives/d1/items/root/children", "/drives/d1/items/i-docs/children",
		"/users/u-ana/calendars", "/users/u-ana/calendars/c1/events", "/users/u-ana/contacts", "/users/u-ana/contactFolders", "/users/u-ana/contactFolders/cf1/contacts",
		"/users/u-ana/contactFolders/cf1/childFolders", "/sites/s1/drives", "/drives/sd1/items/root/children", "/sites/contoso.sharepoint.com:/sites/sales:",
	} {
		t.Run(path, func(t *testing.T) {
			srv := newFakeGraph(t)
			inner := srv.Config.Handler
			var fail atomic.Bool
			srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if fail.Load() && strings.TrimPrefix(r.URL.Path, "/v1.0") == path {
					w.WriteHeader(http.StatusBadRequest) // not asked for again
					return
				}
				inner.ServeHTTP(w, r)
			})
			ctx := context.Background()
			r := newRepo(t)
			c := NewClient(Credentials{Tenant: "contoso.test", Client: "app", Secret: "s3cret"})
			o := Options{Mail: true, OneDrive: true, Calendar: true, SharePoint: true}
			if strings.HasPrefix(path, "/sites/contoso") {
				o.Sites = []string{"https://contoso.sharepoint.com/sites/sales"}
			}
			first, err := Backup(ctx, r, c, o)
			if err != nil || len(first.Snapshot.Stats.Errors) != 0 {
				t.Fatalf("%v %v", first, err)
			}
			fail.Store(true)
			o.Parent = first.Snapshot
			second, err := Backup(ctx, r, c, o)
			if err != nil {
				t.Fatal(err)
			}
			if len(second.Snapshot.Stats.Errors) != 1 {
				t.Errorf("errors %q", second.Snapshot.Stats.Errors)
			}
			for _, p := range all {
				if !hasPath(t, r, second.Snapshot, p) {
					t.Errorf("%s is gone", p)
				}
			}
			if a, b := files(t, r, first.Snapshot), files(t, r, second.Snapshot); a != b {
				t.Errorf("%d files, then %d", a, b)
			}
			if a, b := first.Snapshot.Stats.Files, second.Snapshot.Stats.Files; a != b {
				t.Errorf("counted %d files, then %d", a, b)
			}
			// Everything is listed again: the backup is as before.
			fail.Store(false)
			o.Parent = second.Snapshot
			third, err := Backup(ctx, r, c, o)
			if err != nil || len(third.Snapshot.Stats.Errors) != 0 || third.Snapshot.Stats.FilesNew != 0 || third.Snapshot.Tree == (repo.ID{}) {
				t.Errorf("third backup %+v %v", third.Snapshot.Stats, err)
			}
		})
	}
}
