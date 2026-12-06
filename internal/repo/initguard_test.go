package repo

import (
	"context"
	"strings"
	"testing"
	"time"
)

// A repository whose config file is lost is not initialized again over its
// data: that would add a second master key and polynomial next to the first,
// and half of the repository could no longer be decrypted.
func TestInitRefusesLocationWithRepositoryData(t *testing.T) {
	ctx := context.Background()
	for _, dir := range []string{"data", "index", "snapshots"} {
		t.Run(dir, func(t *testing.T) {
			mem := newMemBackend()
			mem.objs[dir+"/0123"] = []byte("x")
			_, err := Init(ctx, mem, Password("pw"))
			if err == nil || !strings.Contains(err.Error(), "no config file") {
				t.Fatalf("Init over %s/: %v", dir, err)
			}
			if _, ok := mem.objs["config"]; ok {
				t.Error("a config was written")
			}
			if len(mem.objects("keys/")) != 0 {
				t.Error("a key was written")
			}
		})
	}
}

func TestInitAfterLostConfigKeepsOldKeyAndData(t *testing.T) {
	ctx := context.Background()
	mem := newMemBackend()
	r := newTestRepo(t, mem, 64<<10, Password("pw"))
	id, _, err := r.SaveBlob(ctx, DataBlob, randBlob(7, 12<<10))
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	tree, err := r.SaveTree(ctx, &Tree{Nodes: []Node{{Name: "f", Type: NodeFile, Content: []ID{id}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := r.SaveSnapshot(ctx, &Snapshot{Time: time.Now(), Tree: tree}); err != nil {
		t.Fatal(err)
	}
	keys := len(mem.objects("keys/"))
	delete(mem.objs, "config")
	if _, err := Init(ctx, mem, Password("pw")); err == nil {
		t.Fatal("Init over a repository without config succeeded")
	}
	if n := len(mem.objects("keys/")); n != keys {
		t.Errorf("key files: %d, was %d", n, keys)
	}
}

// A failed Init leaves a key file and nothing else; it can be repeated.
func TestInitCanBeRepeatedAfterAFailedInit(t *testing.T) {
	ctx := context.Background()
	mem := newMemBackend()
	if _, err := Init(ctx, mem, Password("pw")); err != nil {
		t.Fatal(err)
	}
	delete(mem.objs, "config")
	if _, err := Init(ctx, mem, Password("pw")); err != nil {
		t.Fatalf("second Init over only a key file: %v", err)
	}
}
