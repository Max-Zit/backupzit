package agent

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
)

// A database restore waits for a prune that runs, and holds the repository
// while it reads the backup.
func TestSQLRestoreLocksTheRepository(t *testing.T) {
	dir := t.TempDir()
	be, err := backend.OpenLocal(dir)
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Init(context.Background(), be)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	a := &Agent{log: slog.New(slog.DiscardHandler), client: &Client{cfg: &Config{}}}
	for _, engine := range []string{"", "postgres", "mysql"} {
		run := api.Run{Kind: api.KindSQLRestore, SnapshotID: strings.Repeat("a", 64), Repository: api.Repository{URL: dir},
			SQL: &api.SQLRun{Engine: engine, Restore: &api.SQLRestore{Database: "shop"}}}
		lock, err := r.Lock(context.Background(), true, 0)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		if res := a.sqlRestore(ctx, run); !strings.Contains(res.Message, context.DeadlineExceeded.Error()) {
			t.Errorf("%q beside a prune: %s", engine, res.Message)
		}
		cancel()
		_ = lock.Unlock()
		if res := a.sqlRestore(context.Background(), run); !strings.Contains(res.Message, "not found") {
			t.Errorf("%q: %s", engine, res.Message)
		}
		if l, err := be.List(context.Background(), "locks"); err != nil || len(l) != 0 {
			t.Errorf("%q: locks left: %v %v", engine, l, err)
		}
	}
}
