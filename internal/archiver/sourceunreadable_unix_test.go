//go:build linux || darwin

package archiver

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// G1: a source whose folder cannot be listed is reported; a folder below a
// source that cannot be listed is only an error of the backup.
func TestSourceFolderUnreadable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root lists every folder")
	}
	ctx := context.Background()
	r := testRepo(t)
	dir := t.TempDir()
	closed := filepath.Join(dir, "closed")
	open := filepath.Join(dir, "open")
	sub := filepath.Join(open, "sub")
	for _, d := range []string{closed, sub} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range []string{closed, sub} {
		if err := os.Chmod(d, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(d, 0o755) })
	}
	var got []string
	sn, err := Run(ctx, r, Options{Paths: []string{closed, open}, NoParent: true,
		SourceUnreadable: func(p string, _ error) { got = append(got, p) }})
	if err != nil {
		t.Fatal(err)
	}
	if len(sn.Stats.Errors) != 2 || len(got) != 1 || got[0] != closed {
		t.Fatalf("errors %v, unreadable sources %v", sn.Stats.Errors, got)
	}
}
