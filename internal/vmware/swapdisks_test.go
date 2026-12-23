package vmware

import (
	"errors"
	"fmt"
	"maps"
	"strings"
	"testing"
)

// 0.80 L8: a rename that fails while the restored disks are put in place
// leaves the VM with all its old disks.
func TestSwapDisks(t *testing.T) {
	names := func(n string) dsPath { return dsPath{DS: "ds", Path: "vm/" + n + ".vmdk"} }
	var swaps []diskSwap
	start := map[dsPath]string{}
	for i := range 3 {
		n := fmt.Sprintf("d%d", i)
		s := diskSwap{key: "scsi0:" + n, cur: names(n), old: names(n + ".replaced"), tmp: names(n + ".restoring")}
		swaps = append(swaps, s)
		start[s.cur], start[s.tmp] = "old "+n, "new "+n
	}
	run := func(fails func(n int) bool) (map[dsPath]string, error) {
		files := maps.Clone(start)
		n := 0
		err := swapDisks(swaps, func(src, dst dsPath) error {
			n++
			if fails(n) {
				return errors.New("storage gone")
			}
			if _, taken := files[dst]; taken || files[src] == "" {
				t.Fatalf("move %s to %s", src, dst)
			}
			files[dst] = files[src]
			delete(files, src)
			return nil
		})
		return files, err
	}

	files, err := run(func(int) bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	for i, s := range swaps {
		if files[s.cur] != fmt.Sprintf("new d%d", i) || files[s.old] != fmt.Sprintf("old d%d", i) {
			t.Errorf("after the restore: %v", files)
		}
	}
	for fail := 1; fail <= 6; fail++ {
		files, err := run(func(n int) bool { return n == fail })
		if err == nil || !strings.Contains(err.Error(), "keeps its old disks") {
			t.Errorf("move %d fails: %v", fail, err)
		}
		if !maps.Equal(files, start) {
			t.Errorf("move %d fails: %v", fail, files)
		}
	}
	// The storage stays away: the error names what is where.
	if _, err := run(func(n int) bool { return n >= 4 }); err == nil || strings.Contains(err.Error(), "keeps its old disks") ||
		!strings.Contains(err.Error(), "could not be moved back") {
		t.Errorf("storage gone: %v", err)
	}
}
