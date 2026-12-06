package backend

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Save replaces an object under the same name (packs and index files are named
// by their content, so this happens) and leaves nothing but the object.
func TestLocalSaveReplacesAndLeavesNoTempFiles(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	l, err := OpenLocal(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	name := "data/ab/abcdef"
	for i := 0; i < 8; i++ {
		if err := l.Save(ctx, name, []byte("same bytes")); err != nil {
			t.Fatal(err)
		}
	}
	if err := l.Save(ctx, name, []byte("new bytes")); err != nil {
		t.Fatal(err)
	}
	got, err := l.Load(ctx, name)
	if err != nil || !bytes.Equal(got, []byte("new bytes")) {
		t.Fatalf("load: %q %v", got, err)
	}
	entries, err := os.ReadDir(filepath.Join(dir, "data", "ab"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp-") {
			t.Errorf("temporary file left behind: %s", e.Name())
		}
	}
	if len(entries) != 1 {
		t.Errorf("%d entries in the folder, want 1", len(entries))
	}
}
