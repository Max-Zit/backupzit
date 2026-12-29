//go:build linux

package vmfs

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// Folders of real file systems, made by mke2fs and mkfs.xfs where the machine
// has them: with every block size, the smallest groups and all sizes of
// directory blocks, each file is listed (0.85 D1, D2).
// BACKUPZIT_TEST_MKFS_FILES is the number of files, 3000 by default.

func mkfsFiles(t *testing.T) int {
	n, err := strconv.Atoi(os.Getenv("BACKUPZIT_TEST_MKFS_FILES"))
	if err != nil {
		return 3000
	}
	t.Logf("%d files", n)
	return n
}

func findTool(t *testing.T, name string) string {
	t.Helper()
	for _, dir := range append(filepath.SplitList(os.Getenv("PATH")), "/sbin", "/usr/sbin", "/usr/local/sbin") {
		if p, err := exec.LookPath(filepath.Join(dir, name)); err == nil {
			return p
		}
	}
	t.Skip(name + " is not installed")
	return ""
}

func runTool(t *testing.T, okCodes string, name string, args ...string) {
	t.Helper()
	c := exec.Command(name, args...)
	out, err := c.CombinedOutput()
	if err != nil && !strings.Contains(okCodes, fmt.Sprint(" ", c.ProcessState.ExitCode(), " ")) {
		t.Fatalf("%s %q: %v\n%s", name, args, err, out)
	}
}

func mkfsName(i int) string { return fmt.Sprintf("file-%06d%s", i, strings.Repeat("x", i%60)) }

func checkImage(t *testing.T, img string, files int) {
	t.Helper()
	f, err := os.Open(img)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	vols, err := Volumes(f, st.Size())
	if err != nil || len(vols) != 1 {
		t.Fatalf("volumes: %v %v", vols, err)
	}
	fsys, err := Open(vols[0])
	if err != nil {
		t.Fatal(err)
	}
	es, err := fsys.List("/many")
	if err != nil {
		t.Fatal(err)
	}
	if len(es) != files {
		t.Fatalf("%d entries, want %d", len(es), files)
	}
	for i, e := range es {
		if e.Name != mkfsName(i) || e.IsDir {
			t.Fatalf("entry %d: %+v", i, e)
		}
	}
}

func TestMke2fsFolders(t *testing.T) {
	mke2fs, e2fsck := findTool(t, "mke2fs"), findTool(t, "e2fsck")
	files := mkfsFiles(t)
	src := t.TempDir()
	if err := os.Mkdir(filepath.Join(src, "many"), 0o755); err != nil {
		t.Fatal(err)
	}
	for i := range files {
		if err := os.WriteFile(filepath.Join(src, "many", mkfsName(i)), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		block, group int
		more         string
	}{
		{1024, 256, "-I 128"}, {1024, 8192, ""}, {2048, 256, ""}, {4096, 256, ""}, {4096, 32768, ""}, {4096, 32768, "-O ^64bit,^metadata_csum"},
		{4096, 32768, "-O ^extents,^64bit"}, {4096, 32768, "-O large_dir"}, {65536, 256, ""}, {65536, 65528, ""},
	} {
		t.Run(fmt.Sprintf("%d-%d%s", c.block, c.group, c.more), func(t *testing.T) {
			img := filepath.Join(t.TempDir(), "img")
			args := []string{"-F", "-q", "-t", "ext4", "-b", fmt.Sprint(c.block), "-g", fmt.Sprint(c.group), "-N", fmt.Sprint(files + 2000), "-J", "size=" + fmt.Sprint(max(c.block/1024, 4)), "-d", src}
			args = append(append(args, strings.Fields(c.more)...), img, fmt.Sprintf("%dk", max(files/2, 200*1024)))
			runTool(t, "", mke2fs, args...)
			checkImage(t, img, files) // folders without an index
			// -D makes the hash tree of a large folder, which exits with 1:
			// something was changed.
			runTool(t, " 1 ", e2fsck, "-f", "-y", "-D", img)
			checkImage(t, img, files)
		})
	}
}

func TestMkfsXFSFolders(t *testing.T) {
	mkfs := findTool(t, "mkfs.xfs")
	files := mkfsFiles(t)
	proto := filepath.Join(t.TempDir(), "proto")
	var b strings.Builder
	b.WriteString("/dev/null\n0 0\nd--755 0 0\nmany d--755 0 0\n")
	for i := range files {
		fmt.Fprintf(&b, "%s ---644 0 0 /dev/null\n", mkfsName(i))
	}
	b.WriteString("$\n$\n")
	if err := os.WriteFile(proto, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []string{
		"-b size=4096", "-b size=4096 -n size=8192", "-b size=4096 -n size=65536", "-b size=1024 -n size=4096", "-b size=1024 -n size=65536", "-b size=65536",
		// Version 4, as CentOS 7 made them at first: no checksums, with and
		// without the file type in the folders.
		"-m crc=0 -n ftype=0", "-m crc=0 -n ftype=1", "-m crc=0 -b size=1024 -n size=8192", "-m crc=0 -n size=65536",
	} {
		t.Run(strings.ReplaceAll(c, " ", ""), func(t *testing.T) {
			img := filepath.Join(t.TempDir(), "img")
			f, err := os.Create(img)
			if err != nil {
				t.Fatal(err)
			}
			if err := f.Truncate(max(int64(files)*2560, 512<<20)); err != nil {
				t.Fatal(err)
			}
			_ = f.Close()
			runTool(t, "", mkfs, append(strings.Fields(c), "-q", "-f", "-p", proto, img)...)
			checkImage(t, img, files)
		})
	}
}

// Small files kept inside their inode (inline_data, not a default) were read from
// wrong blocks without an error.
func TestMke2fsInlineData(t *testing.T) {
	mke2fs := findTool(t, "mke2fs")
	src, img := t.TempDir(), filepath.Join(t.TempDir(), "img")
	big := strings.Repeat("0123456789abcdef", 1<<12)
	for name, s := range map[string]string{"small": "1\n", "big": big} {
		if err := os.WriteFile(filepath.Join(src, name), []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	runTool(t, "", mke2fs, "-F", "-q", "-t", "ext4", "-O", "inline_data", "-I", "256", "-d", src, img, "32768k")
	f, err := os.Open(img)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	vols, err := Volumes(f, 32<<20)
	if err != nil || len(vols) != 1 {
		t.Fatalf("volumes: %v %v", vols, err)
	}
	fsys, err := Open(vols[0])
	if err != nil {
		t.Fatal(err)
	}
	dst := t.TempDir()
	st, err := Extract(t.Context(), fsys, []string{"/small", "/big"}, dst)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dst, "big")); string(b) != big {
		t.Errorf("big: %d bytes, %v", len(b), st.Errors)
	}
	if _, err := os.Stat(filepath.Join(dst, "small")); err == nil || len(st.Errors) != 1 || !strings.Contains(st.Errors[0], "inline_data") {
		t.Errorf("small: %v %v", err, st.Errors)
	}
}
