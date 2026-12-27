package m365

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/max-zit/backupzit/internal/repo"
)

// lockedPaths are what the fake server answers with 423, as Microsoft does
// for a locked OneDrive or site.
var lockedPaths sync.Map

func lockGraph(t *testing.T, paths ...string) {
	t.Helper()
	for _, p := range paths {
		lockedPaths.Store(p, true)
	}
	t.Cleanup(lockedPaths.Clear)
}

// gonePaths are what it answers with 404, as for a mailbox without a license.
var gonePaths sync.Map

func goneGraph(t *testing.T, path string) {
	t.Helper()
	gonePaths.Store(path, true)
	t.Cleanup(gonePaths.Clear)
}

func hasPath(t *testing.T, r *repo.Repository, sn *repo.Snapshot, path string) bool {
	t.Helper()
	id := sn.Tree
	parts := strings.Split(path, "/")
	for i, p := range parts {
		tr, err := r.LoadTree(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		n := tr.Find(p)
		if n == nil {
			return false
		}
		if i == len(parts)-1 {
			return true
		}
		id = *n.Subtree
	}
	return false
}

// #195: a locked OneDrive or site is told, but no error, when everything is
// backed up; the last state of it stays in the new backup. For an account
// the job names it is an error.
func TestBackupLocked(t *testing.T) {
	for _, at := range []string{"/users/u-ana/drive", "/drives/d1/items/root/children"} {
		t.Run(at, func(t *testing.T) {
			newFakeGraph(t)
			ctx := context.Background()
			r := newRepo(t)
			c := NewClient(Credentials{Tenant: "contoso.test", Client: "app", Secret: "s3cret"})
			all := Options{Mail: true, OneDrive: true, SharePoint: true}
			first, err := Backup(ctx, r, c, all)
			if err != nil {
				t.Fatal(err)
			}
			siteDir := ""
			tr, _ := r.LoadTree(ctx, first.Snapshot.Tree)
			st, _ := r.LoadTree(ctx, *tr.Find(SharePointDir).Subtree)
			siteDir = SharePointDir + "/" + st.Nodes[0].Name
			lockGraph(t, at, "/sites/s1/drives")
			all.Parent = first.Snapshot
			res, err := Backup(ctx, r, c, all)
			if err != nil {
				t.Fatal(err)
			}
			if len(res.Snapshot.Stats.Errors) != 0 || strings.Join(res.Locked, " ") != "Ana@contoso.test https://contoso.sharepoint.com/sites/sales" {
				t.Fatalf("errors %v, locked %v", res.Snapshot.Stats.Errors, res.Locked)
			}
			for _, p := range []string{"ana@contoso.test/OneDrive", siteDir} {
				if !hasPath(t, r, res.Snapshot, p) {
					t.Errorf("%s of the last backup is gone", p)
				}
			}
			// Without a previous backup: only the note, no empty folder.
			all.Parent = nil
			if res, err = Backup(ctx, r, c, all); err != nil || len(res.Locked) != 2 || hasPath(t, r, res.Snapshot, "ana@contoso.test/OneDrive") {
				t.Fatalf("first backup of a locked drive: %+v %v", res, err)
			}
			named := Options{Mail: true, OneDrive: true, Users: []string{"ana@contoso.test"}}
			if res, err = Backup(ctx, r, c, named); err != nil || len(res.Snapshot.Stats.Errors) != 1 || !strings.Contains(res.Snapshot.Stats.Errors[0], "locked in Microsoft 365") {
				t.Fatalf("named account: %+v %v", res, err)
			}
			if _, err = Backup(ctx, r, c, Options{OneDrive: true}); err == nil || !strings.Contains(err.Error(), "locked") {
				t.Fatalf("only a locked OneDrive: %v", err)
			}
		})
	}
}

// #195: the OneDrive of single accounts is left out, their mail is not.
func TestBackupWithoutOneDrive(t *testing.T) {
	newFakeGraph(t)
	ctx := context.Background()
	r := newRepo(t)
	c := NewClient(Credentials{Tenant: "contoso.test", Client: "app", Secret: "s3cret"})
	res, err := Backup(ctx, r, c, Options{Mail: true, OneDrive: true, NoOneDrive: []string{"ANA@contoso.test"}})
	if err != nil || len(res.Snapshot.Stats.Errors) != 0 {
		t.Fatalf("%+v %v", res, err)
	}
	if hasPath(t, r, res.Snapshot, "ana@contoso.test/OneDrive") || !hasPath(t, r, res.Snapshot, "ana@contoso.test/"+MailDir) {
		t.Error("wrong parts in the backup")
	}
}

// A mailbox Microsoft 365 no longer has (the license was removed) keeps the
// state of the last backup, and the account is named; without an earlier
// backup it is only skipped, as before.
func TestBackupMailboxGone(t *testing.T) {
	newFakeGraph(t)
	ctx := context.Background()
	r := newRepo(t)
	c := NewClient(Credentials{Tenant: "contoso.test", Client: "app", Secret: "s3cret"})
	all := Options{Mail: true, OneDrive: true}
	first, err := Backup(ctx, r, c, all)
	if err != nil {
		t.Fatal(err)
	}
	const mail = "ana@contoso.test/" + MailDir
	if !hasPath(t, r, first.Snapshot, mail) {
		t.Fatal("no mail in the first backup")
	}
	goneGraph(t, "/users/u-ana/mailFolders")
	all.Parent = first.Snapshot
	res, err := Backup(ctx, r, c, all)
	if err != nil {
		t.Fatal(err)
	}
	if !hasPath(t, r, res.Snapshot, mail) || !listed(res.Locked, "ana@contoso.test") {
		t.Errorf("kept %v, named %v", hasPath(t, r, res.Snapshot, mail), res.Locked)
	}
	all.Parent = nil
	if res, err = Backup(ctx, r, c, all); err != nil || listed(res.Locked, "ana@contoso.test") || hasPath(t, r, res.Snapshot, mail) {
		t.Errorf("first backup without a mailbox: %v %v", res, err)
	}
}
