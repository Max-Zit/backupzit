package imaging

import (
	"bytes"
	"compress/bzip2"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// openLinksAttrs opens testdata/links-attrs.ntfs.bz2, an NTFS volume made
// by Windows Server 2025 (format, then):
//
//	\target.txt, \folder\inside.txt   plain files
//	\symlink.txt                      mklink symlink.txt target.txt
//	\symdir                           mklink /D symdir folder
//	\junction                         mklink /J junction D:\folder
//	\hidden.txt                       attrib +h
//	\readonly.txt                     attrib +r, with the stream "note"
//	\system.txt                       attrib +h +s
//	\hiddendir\plain.txt              attrib +h on the folder
func openLinksAttrs(t *testing.T) *Volume {
	t.Helper()
	f, err := os.Open(filepath.Join("testdata", "links-attrs.ntfs.bz2"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	img, err := io.ReadAll(bzip2.NewReader(f))
	if err != nil {
		t.Fatal(err)
	}
	v, err := OpenNTFS(bytes.NewReader(img))
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// TestNTFSReparseAndAttrs: the listing tells links (symbolic links and
// junctions) and the DOS attributes hidden, read-only and system.
func TestNTFSReparseAndAttrs(t *testing.T) {
	v := openLinksAttrs(t)
	es, err := v.List(`\`)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]Entry{}
	for _, e := range es {
		got[e.Name] = e
	}
	const dos = AttrReadOnly | AttrHidden | AttrSystem
	for _, c := range []struct {
		name  string
		dir   bool
		tag   uint32
		attrs uint32
	}{
		{"target.txt", false, 0, 0},
		{"folder", true, 0, 0},
		{"symlink.txt", false, TagSymlink, 0},
		{"symdir", true, TagSymlink, 0},
		{"junction", true, TagMountPoint, 0},
		{"hidden.txt", false, 0, AttrHidden},
		{"readonly.txt", false, 0, AttrReadOnly},
		{"readonly.txt:note", false, 0, AttrReadOnly}, // the file's attributes
		{"system.txt", false, 0, AttrHidden | AttrSystem},
		{"hiddendir", true, 0, AttrHidden},
	} {
		e, ok := got[c.name]
		if !ok {
			t.Errorf("%s not listed", c.name)
			continue
		}
		if e.IsDir != c.dir || e.ReparseTag != c.tag || e.Attrs&dos != c.attrs {
			t.Errorf("%s: dir %v tag %#x attrs %#x, want %v %#x %#x", c.name, e.IsDir, e.ReparseTag, e.Attrs&dos, c.dir, c.tag, c.attrs)
		}
		if e.IsLink() != (c.tag != 0) {
			t.Errorf("%s: IsLink %v", c.name, e.IsLink())
		}
	}
	if e, err := v.Stat(`\hiddendir\plain.txt`); err != nil || e.Attrs&dos != 0 || e.ReparseTag != 0 {
		t.Errorf("plain.txt: %+v %v", e, err)
	}
}

// TestNTFSExtractLinksAndAttrs (PR #96): links are still
// written as empty files or folders, never through, but the run reports
// them; hidden, read-only and system are set on the restored files and
// folders (on Windows; elsewhere read-only removes the write permission).
func TestNTFSExtractLinksAndAttrs(t *testing.T) {
	v := openLinksAttrs(t)
	dir := t.TempDir()
	st, err := v.ExtractBelow(context.Background(), []string{`\`}, dir, func(p string) string {
		return filepath.Join(dir, filepath.FromSlash(strings.ReplaceAll(p, `\`, "/")))
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Errors) != 1 {
		t.Fatalf("errors: %q, want the one about links", st.Errors)
	}
	msg := st.Errors[0]
	if !strings.HasPrefix(msg, "3 symbolic links and junctions were restored as empty files or folders") {
		t.Errorf("message %q", msg)
	}
	for _, p := range []string{`\junction`, `\symdir`, `\symlink.txt`} {
		if !strings.Contains(msg, p) {
			t.Errorf("message %q does not name %s", msg, p)
		}
	}
	// As before: an empty file or folder, not a link.
	for p, isDir := range map[string]bool{"symlink.txt": false, "symdir": true, "junction": true} {
		fi, err := os.Lstat(filepath.Join(dir, p))
		if err != nil {
			t.Errorf("%s: %v", p, err)
			continue
		}
		if !fi.Mode().IsRegular() && !fi.IsDir() || fi.IsDir() != isDir || fi.Size() != 0 && !isDir {
			t.Errorf("%s: mode %v size %d", p, fi.Mode(), fi.Size())
		}
	}
	for p, want := range map[string]string{
		"target.txt":          "link target",
		"hidden.txt":          "hidden file",
		"readonly.txt":        "read-only file",
		"system.txt":          "hidden system file",
		"hiddendir/plain.txt": "plain file in a hidden folder",
		"folder/inside.txt":   "inside the folder",
		"readonly.txt:note":   "stream of a read-only file", // written before read-only is set
	} {
		b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(p)))
		if err != nil || string(b) != want {
			t.Errorf("%s = %q, %v; want %q", p, b, err, want)
		}
	}
	checkAttrs(t, dir, map[string]uint32{
		"target.txt":          0,
		"hidden.txt":          AttrHidden,
		"readonly.txt":        AttrReadOnly,
		"system.txt":          AttrHidden | AttrSystem,
		"hiddendir":           AttrHidden,
		"hiddendir/plain.txt": 0,
		"folder":              0,
	})

	// A second restore into the same folder replaces the read-only file;
	// its stream, selected on its own, is written before the file becomes
	// read-only.
	st, err = v.ExtractBelow(context.Background(), []string{`\readonly.txt`, `\readonly.txt:note`}, dir, func(p string) string {
		return filepath.Join(dir, filepath.FromSlash(strings.ReplaceAll(p, `\`, "/")))
	}, nil)
	if err != nil || len(st.Errors) != 0 || st.Files != 2 {
		t.Fatalf("again: %+v %v", st, err)
	}
	checkAttrs(t, dir, map[string]uint32{"readonly.txt": AttrReadOnly})
	if b, err := os.ReadFile(filepath.Join(dir, "readonly.txt:note")); err != nil || string(b) != "stream of a read-only file" {
		t.Errorf("readonly.txt:note = %q, %v", b, err)
	}
}

func TestLinksMessage(t *testing.T) {
	if got := LinksMessage([]string{`\a`}); got != `1 symbolic link or junction was restored as an empty file or folder (links themselves are not restored): \a` {
		t.Errorf("one: %q", got)
	}
	var many []string
	for i := range 12 {
		many = append(many, fmt.Sprintf(`\l%d`, i))
	}
	got := LinksMessage(many)
	if !strings.HasPrefix(got, "12 symbolic links and junctions were restored as empty files or folders") ||
		!strings.Contains(got, `\l9`) || strings.Contains(got, `\l10`) || !strings.HasSuffix(got, `\l9 and 2 more`) {
		t.Errorf("many: %q", got)
	}
}

// TestEntryIsLink: symbolic links (also those WSL makes) and junctions are
// links; other reparse points (deduplication, cloud files) are not.
func TestEntryIsLink(t *testing.T) {
	for tag, want := range map[uint32]bool{0: false, TagSymlink: true, TagMountPoint: true, TagLxSymlink: true, 0x80000013: false, 0x9000001A: false} {
		if got := (Entry{ReparseTag: tag}).IsLink(); got != want {
			t.Errorf("tag %#x: IsLink %v", tag, got)
		}
	}
}
