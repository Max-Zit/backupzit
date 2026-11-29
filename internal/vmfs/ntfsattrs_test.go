package vmfs

import (
	"bytes"
	"compress/bzip2"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/imaging"
)

// TestExtractNTFSLinksAndAttrs (issue 09, stage 1): a VM file restore from
// NTFS reports the symbolic links and junctions it writes as empty files or
// folders and sets hidden, read-only and system (see the volume in
// imaging's openLinksAttrs).
func TestExtractNTFSLinksAndAttrs(t *testing.T) {
	f, err := os.Open(filepath.Join("..", "imaging", "testdata", "links-attrs.ntfs.bz2"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	img, err := io.ReadAll(bzip2.NewReader(f))
	if err != nil {
		t.Fatal(err)
	}
	v, err := imaging.OpenNTFS(bytes.NewReader(img))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	st, err := Extract(context.Background(), safeFS{ntfsFS{v}}, []string{"/"}, dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Errors) != 1 || !strings.HasPrefix(st.Errors[0], "3 symbolic links and junctions were restored as empty files or folders") {
		t.Fatalf("errors %q", st.Errors)
	}
	for _, p := range []string{"/junction", "/symdir", "/symlink.txt"} {
		if !strings.Contains(st.Errors[0], p) {
			t.Errorf("message %q does not name %s", st.Errors[0], p)
		}
	}
	if b, err := os.ReadFile(filepath.Join(dir, "readonly.txt:note")); err != nil || string(b) != "stream of a read-only file" {
		t.Errorf("readonly.txt:note = %q, %v", b, err)
	}
	checkNTFSAttrs(t, dir, map[string]uint32{
		"target.txt":   0,
		"hidden.txt":   imaging.AttrHidden,
		"readonly.txt": imaging.AttrReadOnly,
		"system.txt":   imaging.AttrHidden | imaging.AttrSystem,
		"hiddendir":    imaging.AttrHidden,
	})
}
