package hardened

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The storage folder belongs to the service's account; what the administrator
// runs there as root must not write anywhere else, whatever lies in it, and
// must leave files the service can read (run as root this checks the owner).
func TestCommandsDoNotFollowLinks(t *testing.T) {
	old := setImmutableAttr
	setImmutableAttr = func(string, bool) error { return nil }
	defer func() { setImmutableAttr = old }()
	root, outside := t.TempDir(), t.TempDir()
	victim := filepath.Join(outside, "victim")
	if err := os.WriteFile(victim, []byte("untouched"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := OpenStore(root, 1)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"r/data/a", "r/data/b"} {
		if err := s.Save(n, strings.NewReader(n)); err != nil {
			t.Fatal(err)
		}
		if err := s.Remove(n); err != nil {
			t.Fatal(err)
		}
	}
	meta := filepath.Join(root, metaDir)
	const uid = 12345
	if os.Geteuid() == 0 {
		if err := os.Chown(meta, uid, uid); err != nil {
			t.Fatal(err)
		}
	}
	for _, n := range []string{"deleted.log.tmp", "clock.tmp", "clock", "probe"} {
		if err := os.Symlink(victim, filepath.Join(meta, n)); err != nil {
			t.Fatal(err)
		}
	}
	if s, err = OpenStore(root, 1); err != nil {
		t.Fatal(err)
	}
	if n, err := s.Undelete(time.Now().Add(-time.Hour)); err != nil || n != 2 {
		t.Fatalf("undelete: %d, %v", n, err)
	}
	if err := s.AcceptClock(); err != nil {
		t.Fatal(err)
	}
	if err := s.CheckImmutable(); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(victim); string(b) != "untouched" {
		t.Fatalf("a link was followed: %q", b)
	}
	for _, n := range []string{"deleted.log", "clock"} {
		fi, err := os.Lstat(filepath.Join(meta, n))
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode() != 0o600 {
			t.Errorf("%s: mode %v", n, fi.Mode())
		}
		if st := fi.Sys().(*syscall.Stat_t); os.Geteuid() == 0 && (st.Uid != uid || st.Gid != uid) {
			t.Errorf("%s belongs to %d:%d", n, st.Uid, st.Gid)
		}
	}
	if _, ok := readClock(clockPath(root)); !ok {
		t.Error("the clock was not written")
	}
	if left, _ := filepath.Glob(filepath.Join(meta, ".tmp-*")); len(left) > 0 {
		t.Errorf("left behind: %v", left)
	}

	// The metadata folder itself as a link to another one.
	if err := os.Rename(meta, meta+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, meta); err != nil {
		t.Fatal(err)
	}
	if err := s.AcceptClock(); err == nil {
		t.Error("written into the folder a link names")
	}
	if l, _ := os.ReadDir(outside); len(l) != 1 {
		t.Errorf("files outside: %v", l)
	}
}

// A pipe or a link where a file is read is an error, not a wait.
func TestOpenRegular(t *testing.T) {
	dir := t.TempDir()
	pipe, link, file := filepath.Join(dir, "pipe"), filepath.Join(dir, "link"), filepath.Join(dir, "file")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(file, link); err != nil {
		t.Fatal(err)
	}
	for p, ok := range map[string]bool{pipe: false, link: false, dir: false, file: true} {
		f, err := openRegular(p)
		if (err == nil) != ok {
			t.Errorf("%s: %v", p, err)
		}
		if err == nil {
			_ = f.Close()
		}
	}
}

// The key commands change the key file only when it is a file of its own, and
// leave it readable for the service (through the group in a folder of root's).
func TestKeyFileNotThroughLink(t *testing.T) {
	dir := t.TempDir()
	victim := filepath.Join(dir, "victim")
	if err := os.WriteFile(victim, []byte("untouched"), 0o600); err != nil {
		t.Fatal(err)
	}
	k := NewKeys(filepath.Join(dir, "keys"))
	if err := os.Symlink(victim, k.path); err != nil {
		t.Fatal(err)
	}
	if _, err := k.Add("a"); err == nil {
		t.Error("a key was added through a link")
	}
	if b, _ := os.ReadFile(victim); string(b) != "untouched" {
		t.Fatalf("a link was followed: %q", b)
	}
	if err := os.Remove(k.path); err != nil {
		t.Fatal(err)
	}
	token, err := k.Add("a")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := k.AddWithLimits("b", Limits{Rate: 5}); err != nil {
		t.Fatal(err)
	}
	if err := k.Remove("b"); err != nil {
		t.Fatal(err)
	}
	if n, ok := NewKeys(k.path).Check(token); !ok || n != "a" {
		t.Errorf("the first key is gone: %q %v", n, ok)
	}
	want := os.FileMode(0o600)
	if os.Geteuid() == 0 {
		want = 0o640
	}
	if fi, err := os.Lstat(k.path); err != nil || fi.Mode() != want {
		t.Errorf("key file: %v %v, want %v", fi.Mode(), err, want)
	}
}

// "status" as root before the service first ran must not leave a folder the
// service cannot write to.
func TestMetaDirBelongsToOwnerOfStore(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	root := t.TempDir()
	if err := os.Chown(root, 1234, 1235); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenStore(root, 1); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Lstat(filepath.Join(root, metaDir))
	if err != nil {
		t.Fatal(err)
	}
	if st := fi.Sys().(*syscall.Stat_t); st.Uid != 1234 || st.Gid != 1235 {
		t.Errorf("owner %d:%d", st.Uid, st.Gid)
	}
}
