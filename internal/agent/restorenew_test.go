package agent

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/archiver"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/fsutil"
	"github.com/max-zit/backupzit/internal/repo"
)

// A restore over the API goes into a folder made for it: nothing that exists is
// touched, a folder or link somebody put at the name is refused.
func TestRestoreIntoNewFolder(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	if d, err := filepath.EvalSymlinks(dir); err == nil {
		dir = fsutil.LongPath(d)
	}
	repoDir, src := filepath.Join(dir, "repo"), filepath.Join(dir, "Sales")
	be, err := backend.OpenLocal(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Init(ctx, be, repo.Password("new-folder"))
	if err != nil {
		t.Fatal(err)
	}
	write := func(p, s string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(s), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	prices, other, deep := filepath.Join(src, "Prices.xlsx"), filepath.Join(src, "Other.txt"), filepath.Join(src, "Old", "2025.txt")
	write(prices, "good prices")
	write(other, "other")
	write(deep, "deep")
	sn, err := archiver.Run(ctx, r, archiver.Options{Paths: []string{src}, Version: "test"})
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
	write(prices, "") // somebody saved an empty version
	old := restoredRoot
	restoredRoot = func() string { return filepath.Join(dir, "Restored") }
	defer func() { restoredRoot = old }()

	a := &Agent{log: slog.New(slog.DiscardHandler), client: &Client{cfg: &Config{}}}
	run := func(where, name string, limit uint64, inc ...string) (api.RunResult, string) {
		res := a.restore(ctx, api.Run{Kind: api.KindRestore, SnapshotID: sn.ID.String(), Includes: inc, Repository: api.Repository{URL: repoDir, Password: "new-folder"},
			RestoreNew: &api.RestoreNew{Where: where, Name: name, MaxBytes: limit}})
		var d api.RestoreNewDetails
		_ = json.Unmarshal(res.Details, &d)
		return res, d.RestoredTo
	}
	content := func(p string) string {
		b, err := os.ReadFile(p)
		if err != nil {
			return "missing: " + err.Error()
		}
		return string(b)
	}
	res, to := run(api.RestoreBeside, "Restored 1", 0, prices, filepath.Join(src, "Old"))
	if res.Status != api.StatusSuccess || to != filepath.Join(src, "Restored 1") {
		t.Fatalf("beside: %+v %q", res, to)
	}
	if content(filepath.Join(to, "Prices.xlsx")) != "good prices" || content(filepath.Join(to, "Old", "2025.txt")) != "deep" {
		t.Error("the files are not in the new folder")
	}
	if e, _ := os.ReadDir(to); len(e) != 2 {
		t.Errorf("%d entries, want 2: %v", len(e), e)
	}
	if content(prices) != "" {
		t.Error("the original was overwritten")
	}
	if runtime.GOOS != "windows" {
		p, _ := os.Stat(src)
		n, _ := os.Stat(to)
		if p.Mode() != n.Mode() {
			t.Errorf("permissions %v, the folder above has %v", n.Mode(), p.Mode())
		}
	}

	// A name that exists, as a folder or a link.
	victim := filepath.Join(dir, "victim")
	if err := os.MkdirAll(victim, 0o755); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Symlink(victim, filepath.Join(src, "Restored 2")); err != nil {
			t.Fatal(err)
		}
	} else if err := os.Mkdir(filepath.Join(src, "Restored 2"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"Restored 1", "Restored 2", "", "..", "a/b", `a\b`, "C:x"} {
		if res, _ := run(api.RestoreBeside, name, 0, prices); res.Status != api.StatusFailed {
			t.Errorf("folder %q accepted: %s", name, res.Message)
		}
	}
	if e, _ := os.ReadDir(victim); len(e) != 0 {
		t.Error("written through a link")
	}
	for what, inc := range map[string][]string{"two folders": {prices, deep}, "nothing": nil, "not in the backup": {filepath.Join(src, "none")}} {
		if res, _ := run(api.RestoreBeside, "Restored x "+what, 0, inc...); res.Status != api.StatusFailed {
			t.Errorf("%s: %s", what, res.Message)
		}
	}
	if res, _ := run(api.RestoreBeside, "Restored big", 5, prices); res.Status != api.StatusFailed || !strings.Contains(res.Message, "more than") {
		t.Errorf("over the limit: %s", res.Message)
	}

	// Another computer: below a folder only administrators can open.
	res, to = run(api.RestoreElsewhere, "Old PC 1", 0, prices, deep)
	if runtime.GOOS == "windows" && res.Status == api.StatusFailed {
		t.Skip("needs an administrator: ", res.Message)
	}
	if res.Status != api.StatusSuccess || !strings.HasPrefix(to, restoredRoot()) {
		t.Fatalf("elsewhere: %+v %q", res, to)
	}
	n := 0
	_ = filepath.WalkDir(to, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			n++
		}
		return err
	})
	if n != 2 {
		t.Errorf("%d files restored", n)
	}
	if d, err := fsutil.OpenExisting(restoredRoot()); err != nil {
		t.Error(err)
	} else {
		if ok, err := d.OnlyAdmins(); err != nil || !ok {
			t.Errorf("others can open %s: %v", restoredRoot(), err)
		}
		d.Close()
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(restoredRoot(), 0o755); err != nil {
			t.Fatal(err)
		}
		if res, _ := run(api.RestoreElsewhere, "Old PC 2", 0, prices); res.Status != api.StatusFailed {
			t.Error("a folder open to others was used")
		}
	}
}
