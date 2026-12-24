package agent

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
)

// The first runs of two jobs at the same time into new storage end up with
// one repository.
func TestParallelFirstRunsShareOneRepository(t *testing.T) {
	old := initSettle
	initSettle = 50 * time.Millisecond
	defer func() { initSettle = old }()
	rs := api.Repository{URL: t.TempDir(), Password: "pw"}
	a := &Agent{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	const runs = 3
	ids := make([]string, runs)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range runs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			r, done, err := a.openRepo(context.Background(), rs, true)
			if err != nil {
				t.Error(err)
				return
			}
			ids[i] = r.Config().ID
			done()
		}()
	}
	close(start)
	wg.Wait()
	for _, id := range ids {
		if id != ids[0] {
			t.Fatalf("several repositories were created: %q", ids)
		}
	}
}
