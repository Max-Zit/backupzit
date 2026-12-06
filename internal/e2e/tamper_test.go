package e2e

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/checker"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/restorer"
)

// outcome of working with a repository: where it stopped, if it did.
type tamperOutcome struct {
	stage string // "", open, list, check, restore
	files map[string]compatFileEntry
}

func tryRepository(t *testing.T, dir, password string, encrypted bool) tamperOutcome {
	t.Helper()
	ctx := context.Background()
	be, err := backend.OpenLocal(dir)
	if err != nil {
		return tamperOutcome{stage: "open"}
	}
	var opts []repo.Option
	if encrypted {
		opts = append(opts, repo.Password(password))
	}
	r, err := repo.Open(ctx, be, opts...)
	if err != nil {
		return tamperOutcome{stage: "open"}
	}
	defer r.Close()
	sns, err := r.ListSnapshots(ctx)
	if err != nil || len(sns) != 2 {
		return tamperOutcome{stage: "list"}
	}
	if res, err := checker.Run(ctx, r, checker.Options{ReadData: true, RetryPause: time.Millisecond}); err != nil || !res.OK() {
		return tamperOutcome{stage: "check"}
	}
	sort.Slice(sns, func(i, j int) bool { return sns[i].Time.Before(sns[j].Time) })
	target := tempDir(t)
	if st, err := restorer.Run(ctx, r, sns[len(sns)-1], restorer.Options{Target: target, Verify: true}); err != nil || len(st.Errors) > 0 {
		return tamperOutcome{stage: "restore"}
	}
	return tamperOutcome{files: restoredFiles(t, target)}
}

// A changed bit in any file of a repository is never a silent wrong result:
// the repository does not open, the check fails, or the restore fails. The
// check with --read-data must catch a change anywhere in a pack, index,
// snapshot or key file; in the config file a change may go unnoticed only if
// the restored files are exactly the ones that were backed up.
func TestTamperedRepositoryIsNeverSilent(t *testing.T) {
	const tag = "v0.68.2"
	raw, err := os.ReadFile(filepath.Join("testdata", "compat", tag, "expected.json"))
	if err != nil {
		t.Fatal(err)
	}
	var exp compatExpected
	if err := json.Unmarshal(raw, &exp); err != nil {
		t.Fatal(err)
	}
	want := exp.Snapshots["2"]
	for _, kind := range []string{"plain", "enc"} {
		src := filepath.Join("testdata", "compat", tag, kind)
		var files []string
		filepath.WalkDir(src, func(p string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				rel, _ := filepath.Rel(src, p)
				files = append(files, rel)
			}
			return nil
		})
		for _, rel := range files {
			info, _ := os.Stat(filepath.Join(src, rel))
			for _, at := range []int64{0, info.Size() / 2, info.Size() - 1} {
				if at < 0 {
					continue
				}
				dir := t.TempDir()
				copyTree(t, src, dir)
				p := filepath.Join(dir, rel)
				b, _ := os.ReadFile(p)
				b[at] ^= 0x01
				if err := os.WriteFile(p, b, 0o644); err != nil {
					t.Fatal(err)
				}
				out := tryRepository(t, dir, exp.Password, kind == "enc")
				if out.stage != "" {
					continue // stopped with an error: what is wanted
				}
				// Only the config file has bytes that nothing depends on
				// (an encrypted repository's config is authenticated, but a
				// plain-text field may change harmlessly); everything else
				// must be noticed by the check that reads all data.
				if rel != "config" {
					t.Errorf("%s %s @%d: a changed bit was not noticed", kind, rel, at)
				}
				for name, w := range want {
					if g := out.files[name]; g != w {
						t.Errorf("%s %s @%d: silent wrong result: %s = %+v, want %+v", kind, rel, at, name, g, w)
					}
				}
			}
		}
	}
}
