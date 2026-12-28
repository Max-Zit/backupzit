package m365

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
)

// brokenReads is a storage whose data cannot be read for a while.
type brokenReads struct {
	backend.Backend
	broken atomic.Bool
}

func (b *brokenReads) LoadRange(ctx context.Context, name string, off int64, n int) ([]byte, error) {
	if b.broken.Load() && strings.HasPrefix(name, "data/") {
		return nil, errors.New("the storage does not answer")
	}
	return b.Backend.LoadRange(ctx, name, off, n)
}

// When the previous backup cannot be read, the state of a locked account that
// only it still holds must not be dropped: the backup fails and the next one
// keeps it (0.84, S6).
func TestBackupPreviousUnreadable(t *testing.T) {
	old := repo.DefaultRetryPause
	repo.DefaultRetryPause = time.Millisecond
	defer func() { repo.DefaultRetryPause = old }()
	newFakeGraph(t)
	ctx := context.Background()
	local, err := backend.OpenLocal(filepath.Join(t.TempDir(), "repo"))
	if err != nil {
		t.Fatal(err)
	}
	be := &brokenReads{Backend: local}
	r, err := repo.Init(ctx, be, repo.Password("prev-unread"))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	c := NewClient(Credentials{Tenant: "contoso.test", Client: "app", Secret: "s3cret"})
	o := Options{Mail: true, OneDrive: true}
	first, err := Backup(ctx, r, c, o)
	if err != nil {
		t.Fatal(err)
	}
	// Open again: without the trees in memory.
	r2, err := repo.Open(ctx, be, repo.Password("prev-unread"))
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Close()
	lockGraph(t, "/users/u-ana/drive")
	o.Parent = first.Snapshot
	be.broken.Store(true)
	if res, err := Backup(ctx, r2, c, o); err == nil || !strings.Contains(err.Error(), "could not be read") {
		t.Fatalf("backup without the previous one: %+v %v", res, err)
	}
	be.broken.Store(false)
	res, err := Backup(ctx, r2, c, o)
	if err != nil {
		t.Fatal(err)
	}
	if !hasPath(t, r2, res.Snapshot, "ana@contoso.test/OneDrive") {
		t.Error("the state of the locked OneDrive is gone")
	}
}
