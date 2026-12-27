package repo_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
)

// MED 11a: a source backup that cannot be read is left out and named;
// the backups before and after it are still copied, complete, also when
// the unreadable one shares data with them. Only when none can be read
// does the copy fail.
func TestCopySkipsUnreadableSnapshot(t *testing.T) {
	ctx := context.Background()
	src, _, sns, files := copySource(t)

	// A backup with the first backup's data plus a chunk that is missing:
	// found unreadable only after most of its blobs were looked at.
	tr0, err := src.LoadTree(ctx, sns[0].Tree)
	if err != nil {
		t.Fatal(err)
	}
	node := tr0.Nodes[0]
	node.Content = append(append([]repo.ID{}, node.Content...), repo.ID{9, 9, 9})
	badTree, err := src.SaveTree(ctx, &repo.Tree{Nodes: []repo.Node{node}})
	if err != nil {
		t.Fatal(err)
	}
	if err := src.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	missingData := &repo.Snapshot{ID: repo.ID{1}, Time: time.Date(2026, 11, 19, 3, 0, 0, 0, time.UTC), Hostname: "h", Tree: badTree}
	// And one whose folder list is gone.
	missingTree := *sns[1]
	missingTree.Tree = repo.ID{2, 2, 2}

	dlocal, err := backend.OpenLocal(filepath.Join(t.TempDir(), "dst"))
	if err != nil {
		t.Fatal(err)
	}
	dst, err := repo.Init(ctx, dlocal)
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()

	st, copied, err := repo.Copy(ctx, src, dst, []*repo.Snapshot{missingData, sns[0], &missingTree, sns[2]}, []string{"job:9"}, nil)
	if err != nil {
		t.Fatalf("copy failed instead of leaving the unreadable backups out: %v", err)
	}
	if st.Snapshots != 2 || len(copied) != 2 {
		t.Fatalf("%d backups copied, want 2", st.Snapshots)
	}
	if len(st.Unreadable) != 2 || !strings.Contains(st.Unreadable[0], missingData.ID.Short()) || !strings.Contains(st.Unreadable[1], missingTree.ID.Short()) {
		t.Errorf("unreadable: %q", st.Unreadable)
	}
	for i, want := range [][]byte{files[0], files[2]} {
		if got := readFile(t, dst, copied[i]); !bytes.Equal(got, want) {
			t.Errorf("copy %d reads back wrong (%d bytes, want %d)", i, len(got), len(want))
		}
	}

	// Nothing readable: the copy fails as before, and stores nothing.
	dlocal2, err := backend.OpenLocal(filepath.Join(t.TempDir(), "dst2"))
	if err != nil {
		t.Fatal(err)
	}
	dst2, err := repo.Init(ctx, dlocal2)
	if err != nil {
		t.Fatal(err)
	}
	defer dst2.Close()
	if _, copied, err := repo.Copy(ctx, src, dst2, []*repo.Snapshot{&missingTree}, nil, nil); err == nil || len(copied) != 0 {
		t.Fatalf("only unreadable backups: %v, %d copied", err, len(copied))
	}
}

// One damaged data block in the source leaves out the backups that need it,
// and only those; blocks planned with such a backup reach the later ones.
func TestCopyGoesOnAfterDamagedData(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "src")
	be, err := backend.OpenLocal(dir)
	if err != nil {
		t.Fatal(err)
	}
	src, err := repo.Init(ctx, be)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	save := func(day int, blocks ...string) *repo.Snapshot {
		t.Helper()
		node := repo.Node{Name: "f", Type: repo.NodeFile}
		for _, b := range blocks {
			id, _, err := src.SaveBlob(ctx, repo.DataBlob, []byte(strings.Repeat(b, 500)))
			if err != nil {
				t.Fatal(err)
			}
			node.Content = append(node.Content, id)
			node.Size += uint64(500 * len(b))
		}
		// Each backup's data in packs of its own.
		if err := src.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		tree, err := src.SaveTree(ctx, &repo.Tree{Nodes: []repo.Node{node}})
		if err != nil {
			t.Fatal(err)
		}
		if err := src.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		sn := &repo.Snapshot{Time: time.Date(2026, 12, day, 3, 0, 0, 0, time.UTC), Hostname: "h", Tree: tree}
		if _, err := src.SaveSnapshot(ctx, sn); err != nil {
			t.Fatal(err)
		}
		return sn
	}
	bad := save(1, "damaged-later ")
	badID := repo.Hash([]byte(strings.Repeat("damaged-later ", 500)))
	loc, ok := src.Index().Lookup(repo.BlobHandle{Type: repo.DataBlob, ID: badID})
	if !ok {
		t.Fatal("not indexed")
	}
	first := save(2, "shared-one ", "damaged-later ") // planned with the shared block
	second := save(3, "shared-one ", "own ")
	third := save(4, "last ")

	var pack string
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, _ error) error {
		if d != nil && d.Name() == loc.Pack.String() {
			pack = p
		}
		return nil
	})
	b, err := os.ReadFile(pack)
	if err != nil {
		t.Fatal(err)
	}
	b[int(loc.Offset)+int(loc.Length)/2] ^= 0xff
	if err := os.Chmod(pack, 0o600); err != nil { // #nosec G302 -- a test file
		t.Fatal(err)
	}
	if err := os.WriteFile(pack, b, 0o600); err != nil {
		t.Fatal(err)
	}

	dbe, err := backend.OpenLocal(filepath.Join(t.TempDir(), "dst"))
	if err != nil {
		t.Fatal(err)
	}
	dst, err := repo.Init(ctx, dbe)
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	st, copied, err := repo.Copy(ctx, src, dst, []*repo.Snapshot{bad, first, second, third}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Unreadable) != 2 || len(copied) != 2 {
		t.Fatalf("unreadable %q, %d copied", st.Unreadable, len(copied))
	}
	for i, want := range []string{strings.Repeat("shared-one ", 500) + strings.Repeat("own ", 500), strings.Repeat("last ", 500)} {
		if got := readFile(t, dst, copied[i]); string(got) != want {
			t.Errorf("copy %d reads back wrong (%d bytes)", i, len(got))
		}
	}
	// Alone, it is an error, not a copy of nothing.
	if _, _, err := repo.Copy(ctx, src, dst, []*repo.Snapshot{bad}, nil, nil); err == nil {
		t.Error("only a damaged backup: no error")
	}
}
