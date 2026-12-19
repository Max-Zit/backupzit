package archiver

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// G1: a source the walk cannot read is reported; a file below a source
// that cannot be read is only an error of the backup.
func TestSourceUnreadable(t *testing.T) {
	ctx := context.Background()
	r := testRepo(t)
	dir := t.TempDir()
	folder := filepath.Join(dir, "folder")
	if err := os.MkdirAll(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	inner := filepath.Join(folder, "inner.txt")
	single := filepath.Join(dir, "single.txt")
	for _, p := range []string{inner, single} {
		if err := os.WriteFile(p, []byte("data"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	old := openSource
	t.Cleanup(func() { openSource = old })
	openSource = func(p string) (io.ReadCloser, error) {
		return nil, errors.New("locked (test)")
	}
	var got []string
	sn, err := Run(ctx, r, Options{Paths: []string{folder, single}, NoParent: true, FileReaders: 1,
		SourceUnreadable: func(p string, _ error) { got = append(got, p) }})
	if err != nil {
		t.Fatal(err)
	}
	if len(sn.Stats.Errors) != 2 {
		t.Fatalf("errors %v, want both files", sn.Stats.Errors)
	}
	if !slices.Equal(got, []string{single}) {
		t.Fatalf("unreadable sources %v, want only %s", got, single)
	}
}
