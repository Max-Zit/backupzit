package agent

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/repo"
)

// C1: files of a network share go back to their original location only while
// that share is connected for the restore, never onto the agent's own disk.
func TestCheckShareRestore(t *testing.T) {
	mnt := api.NASMountDir + "/nas01/data"
	unc := `\\bz-no-such-host.invalid\data`
	for _, c := range []struct {
		name     string
		paths    []string
		includes []string
		root     string
		ok       bool
	}{
		{"local files", []string{"/etc", `C:\Users`}, nil, "", true},
		{"nothing connected", []string{mnt + "/Projects"}, nil, "", false},
		{"connected", []string{mnt + "/Projects", mnt}, nil, mnt, true},
		{"another share connected", []string{mnt + "/Projects"}, nil, api.NASMountDir + "/nas01/data2", false},
		{"another host in capitals", []string{mnt}, nil, api.NASMountDir + "/NAS01/data", false},
		{"only a local path selected", []string{"/etc", mnt}, []string{"/etc/hosts"}, "", true},
		{"a path of the share selected", []string{"/etc", mnt}, []string{mnt + "/a.txt"}, "", false},
		{"a folder above the share selected", []string{mnt}, []string{"/mnt"}, "", false},
		{"snapshot syntax", []string{mnt}, []string{"mnt/backupzit-nas/nas01/data/a"}, "", false},
		{"UNC not connected", []string{unc + `\Projects`}, nil, "", false},
		{"UNC connected", []string{unc + `\Projects`}, nil, `\\BZ-no-such-host.invalid\Data`, true},
		{"another UNC share connected", []string{unc}, nil, `\\nas02\data`, false},
		{"UNC path on a Linux mount", []string{unc}, nil, mnt, false},
	} {
		if err := checkShareRestore(c.paths, c.includes, c.root); (err == nil) != c.ok {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

func TestWholeShare(t *testing.T) {
	for in, want := range map[string]string{
		"smb://nas01/data":            "smb://nas01/data",
		"smb://nas01/data/Scans/2026": "smb://nas01/data",
		"smb://nas01/my%20data/a":     "smb://nas01/my%20data",
		"nfs://nas01/volume1/data":    "nfs://nas01/volume1/data",
	} {
		if got := wholeShare(&api.NASShare{URL: in, User: "u"}); got.URL != want || got.User != "u" {
			t.Errorf("%s: %+v", in, got)
		}
	}
}

// The restore itself refuses, before it writes anything: a share that is not
// connected (old consoles), and a copy of unknown content that turns out to
// hold disk images (K1).
func TestRestoreRefusals(t *testing.T) {
	ctx := context.Background()
	a := New(&Config{}, slog.New(slog.NewTextHandler(io.Discard, nil)), "test")
	loc := api.Repository{URL: t.TempDir(), Password: "key"}
	r, done, err := a.openRepo(ctx, loc, true)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := r.SaveTree(ctx, &repo.Tree{})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	save := func(sn repo.Snapshot) string {
		t.Helper()
		sn.Time, sn.Tree = time.Now(), tree
		id, err := r.SaveSnapshot(ctx, &sn)
		if err != nil {
			t.Fatal(err)
		}
		return id.String()
	}
	share := save(repo.Snapshot{Paths: []string{api.NASMountDir + "/bz-test-nas/data"}})
	image := save(repo.Snapshot{Images: []repo.DiskImage{{}}})
	files := save(repo.Snapshot{Paths: []string{"/srv"}})
	done()
	for _, c := range []struct {
		name string
		run  api.Run
		want string // "": restored
	}{
		{"share to its original place", api.Run{SnapshotID: share}, "not connected"},
		{"share into a folder", api.Run{SnapshotID: share, RestoreTarget: t.TempDir()}, ""},
		{"unknown copy with images", api.Run{SnapshotID: image, RestoreTarget: t.TempDir(), FilesOnly: true}, "disk images"},
		{"unknown copy with files", api.Run{SnapshotID: files, RestoreTarget: t.TempDir(), FilesOnly: true}, ""},
	} {
		c.run.Kind, c.run.Repository = api.KindRestore, loc
		res := a.restore(ctx, c.run)
		if c.want == "" && res.Status != api.StatusSuccess || c.want != "" && (res.Status != api.StatusFailed || !strings.Contains(res.Message, c.want)) {
			t.Errorf("%s: %s %q", c.name, res.Status, res.Message)
		}
	}
}
