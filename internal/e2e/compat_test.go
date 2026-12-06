package e2e

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/archiver"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/checker"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/restorer"
)

// Repositories written by released versions (testdata/compat/<tag>/{plain,enc},
// two backups each, made with the agent CLI built from that tag; see
// testdata/compat/README.md) must stay readable: they open, pass a full data
// check, restore byte for byte, and take a new backup on top of them that the
// next check accepts too. This is the "old backups remain restorable" rule.

type compatExpected struct {
	Tag       string                                `json:"tag"`
	Password  string                                `json:"password"`
	Snapshots map[string]map[string]compatFileEntry `json:"snapshots"`
}

type compatFileEntry struct {
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

func copyTree(t *testing.T, from, to string) {
	t.Helper()
	err := filepath.WalkDir(from, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(from, p)
		dst := filepath.Join(to, rel)
		if d.IsDir() {
			return os.MkdirAll(dst, 0o755)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(dst, b, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
}

// restoredFiles reads the files below the directory that holds readme.txt
// (the snapshot stores the source under its full path).
func restoredFiles(t *testing.T, target string) map[string]compatFileEntry {
	t.Helper()
	var root string
	filepath.WalkDir(target, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && d.Name() == "readme.txt" && root == "" {
			root = filepath.Dir(p)
		}
		return nil
	})
	if root == "" {
		t.Fatalf("readme.txt not found below %s", target)
	}
	out := map[string]compatFileEntry{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		sum := sha256.Sum256(b)
		out[filepath.ToSlash(rel)] = compatFileEntry{SHA256: hex.EncodeToString(sum[:]), Size: int64(len(b))}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestOldRepositoriesStayReadable(t *testing.T) {
	base := filepath.Join("testdata", "compat")
	tags, err := os.ReadDir(base)
	if err != nil || len(tags) == 0 {
		t.Fatalf("no compatibility repositories in %s: %v", base, err)
	}
	for _, tag := range tags {
		if !tag.IsDir() {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(base, tag.Name(), "expected.json"))
		if err != nil {
			t.Fatal(err)
		}
		var exp compatExpected
		if err := json.Unmarshal(raw, &exp); err != nil {
			t.Fatal(err)
		}
		for _, kind := range []string{"plain", "enc"} {
			t.Run(tag.Name()+"/"+kind, func(t *testing.T) {
				ctx := context.Background()
				dir := t.TempDir()
				copyTree(t, filepath.Join(base, tag.Name(), kind), dir)
				be, err := backend.OpenLocal(dir)
				if err != nil {
					t.Fatal(err)
				}
				var opts []repo.Option
				if kind == "enc" {
					opts = append(opts, repo.Password(exp.Password))
				}
				r, err := repo.Open(ctx, be, opts...)
				if err != nil {
					t.Fatalf("open: %v", err)
				}
				defer r.Close()
				if (kind == "enc") != r.Encrypted() {
					t.Errorf("encrypted = %v", r.Encrypted())
				}
				res, err := checker.Run(ctx, r, checker.Options{ReadData: true})
				if err != nil || !res.OK() || res.Snapshots != 2 {
					t.Fatalf("check: %+v %v", res, err)
				}
				sns, err := r.ListSnapshots(ctx)
				if err != nil || len(sns) != 2 {
					t.Fatalf("snapshots: %d %v", len(sns), err)
				}
				sort.Slice(sns, func(i, j int) bool {
					if !sns[i].Time.Equal(sns[j].Time) {
						return sns[i].Time.Before(sns[j].Time)
					}
					return sns[j].Parent != nil && *sns[j].Parent == sns[i].ID
				})
				for i, sn := range sns {
					want := exp.Snapshots[string(rune('1'+i))]
					target := tempDir(t)
					st, err := restorer.Run(ctx, r, sn, restorer.Options{Target: target, Verify: true})
					if err != nil || len(st.Errors) > 0 {
						t.Fatalf("restore of snapshot %d: %v %v", i+1, err, st)
					}
					got := restoredFiles(t, target)
					if len(got) != len(want) {
						t.Errorf("snapshot %d: %d files restored, want %d", i+1, len(got), len(want))
					}
					for name, w := range want {
						if g, ok := got[name]; !ok || g != w {
							t.Errorf("snapshot %d: %s = %+v, want %+v", i+1, name, g, w)
						}
					}
					for name := range got {
						if _, ok := want[name]; !ok && !strings.HasSuffix(name, ".lock") {
							t.Errorf("snapshot %d: unexpected file %s", i+1, name)
						}
					}
				}

				// A new backup on top of the old repository, with the old
				// snapshot as parent, and everything still checks out.
				src := t.TempDir()
				if err := os.WriteFile(filepath.Join(src, "today.txt"), []byte("written by the current version\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				newest, err := archiver.Run(ctx, r, archiver.Options{Paths: []string{src}, Parent: sns[1], Version: "test"})
				if err != nil {
					t.Fatalf("backup onto an old repository: %v", err)
				}
				if res, err := checker.Run(ctx, r, checker.Options{ReadData: true}); err != nil || !res.OK() || res.Snapshots != 3 {
					t.Fatalf("check after a new backup: %+v %v", res, err)
				}
				target := tempDir(t)
				if st, err := restorer.Run(ctx, r, newest, restorer.Options{Target: target, Verify: true}); err != nil || len(st.Errors) > 0 {
					t.Fatalf("restore of the new backup: %v %v", err, st)
				}
			})
		}
	}
}
