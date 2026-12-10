package repo

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/backend"
)

// WalkTree visits every node with its path, a folder shared by several
// paths at each, also with several readers at once (object store), and
// stops at an error of fn.
func TestWalkTree(t *testing.T) {
	ctx := context.Background()
	for _, objStore := range []bool{false, true} {
		local, err := backend.OpenLocal(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		var be backend.Backend = local
		if objStore {
			be = &objectStore{Backend: local}
		}
		r := newTestRepo(t, be, 16<<20)
		sn, _ := buildTreePack(t, r, 5)
		var got []string
		err = r.WalkTree(ctx, sn.Tree, func(dir []string, n *Node) error {
			got = append(got, strings.Join(append(dir[:len(dir):len(dir)], n.Name), "/"))
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		// 10 folders + big at the top, 3 sub folders each, one file each.
		if len(got) != 11+30+30 {
			t.Errorf("object store %v: %d nodes, want 71", objStore, len(got))
		}
		for _, p := range []string{"big", "d0000/s0", "d0009/s2/f.txt", "d0004/s1/f.txt"} {
			if !slices.Contains(got, p) {
				t.Errorf("object store %v: %s not visited", objStore, p)
			}
		}
		stop := errors.New("stop")
		calls := 0
		err = r.WalkTree(ctx, sn.Tree, func([]string, *Node) error {
			calls++
			return stop
		})
		if !errors.Is(err, stop) || calls != 1 {
			t.Errorf("object store %v: error %v after %d calls", objStore, err, calls)
		}
		_ = r.Close()
	}
}
