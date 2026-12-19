package restorer

import (
	"io/fs"
	"testing"

	"github.com/max-zit/backupzit/internal/repo"
)

// 0.78 review S4: a restore elsewhere gives files no setuid/setgid bit and
// no file capabilities; folders keep setgid; in place nothing changes.
func TestElsewhereMeta(t *testing.T) {
	file := &repo.Node{Name: "su", Type: repo.NodeFile, Mode: uint32(fs.FileMode(0o755) | fs.ModeSetuid | fs.ModeSetgid),
		Unix: &repo.UnixMeta{UID: 0, Xattrs: map[string][]byte{capabilityXattr: []byte("cap"), "user.mark": []byte("x")}}}
	dir := &repo.Node{Name: "shared", Type: repo.NodeDir, Mode: uint32(fs.ModeDir | fs.ModeSetgid | 0o775)}

	in := &restorer{opts: Options{Target: "/r"}}
	if got := in.meta(file); got != file {
		t.Error("without Elsewhere the node's own metadata is not used")
	}

	rs := &restorer{opts: Options{Target: "/r", Elsewhere: true}}
	m := rs.meta(file)
	if fs.FileMode(m.Mode) != 0o755 {
		t.Errorf("file mode %v, want -rwxr-xr-x", fs.FileMode(m.Mode))
	}
	if _, ok := m.Unix.Xattrs[capabilityXattr]; ok {
		t.Error("file capabilities kept")
	}
	if string(m.Unix.Xattrs["user.mark"]) != "x" {
		t.Errorf("other extended attributes lost: %v", m.Unix.Xattrs)
	}
	// The snapshot's node is not changed (hard links, verify).
	if fs.FileMode(file.Mode)&fs.ModeSetuid == 0 || file.Unix.Xattrs[capabilityXattr] == nil {
		t.Error("the node of the snapshot was changed")
	}
	if got := rs.meta(dir); got != dir {
		t.Error("a folder lost its own metadata (setgid)")
	}
}
