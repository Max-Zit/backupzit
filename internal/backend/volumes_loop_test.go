//go:build !windows

package backend

import (
	"os"
	"path/filepath"
	"testing"
)

// A mounted image file with the label of the backup disk is no disk, also
// with encryption on top.
func TestLoopDevicesAreNoDisks(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	labels, sys, mounts := filepath.Join(dir, "by-label"), filepath.Join(dir, "sys"), ""
	must(os.MkdirAll(labels, 0o755))
	must(os.MkdirAll(filepath.Join(sys, "dm-0", "slaves", "loop4"), 0o755))
	must(os.MkdirAll(filepath.Join(sys, "dm-1", "slaves", "sdc1"), 0o755))
	for label, dev := range map[string]string{"DISK": "sdb1", "IMAGE": "loop3", "PART": "loop3p1", "LUKSIMAGE": "dm-0", "LUKSDISK": "dm-1"} {
		must(os.WriteFile(filepath.Join(dir, dev), nil, 0o600))
		must(os.Symlink(filepath.Join(dir, dev), filepath.Join(labels, label)))
		mounts += filepath.Join(dir, dev) + " /media/" + label + " ext4 rw 0 0\n"
	}
	file := filepath.Join(dir, "mounts")
	must(os.WriteFile(file, []byte(mounts), 0o600))
	vols, err := volumesOf(file, labels, sys)
	must(err)
	got := map[string]string{}
	for _, v := range vols {
		got[v.Label] = v.Path
	}
	want := map[string]string{"DISK": "/media/DISK", "LUKSDISK": "/media/LUKSDISK", "IMAGE": "", "PART": "", "LUKSIMAGE": ""}
	if len(got) != len(want) {
		t.Fatalf("volumes %v", got)
	}
	for l, p := range want {
		if got[l] != p {
			t.Errorf("%s at %q, want %q", l, got[l], p)
		}
	}
}
