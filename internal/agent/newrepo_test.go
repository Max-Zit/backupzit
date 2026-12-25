package agent

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
)

// A backup that finds its storage empty says so; one that opens the
// repository does not count as having made it.
func TestNewRepositoryIsNoted(t *testing.T) {
	old := initSettle
	initSettle = 10 * time.Millisecond
	defer func() { initSettle = old }()
	a := &Agent{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	rs := api.Repository{URL: t.TempDir(), Password: "pw"}
	for i, want := range []bool{true, false} {
		ctx, created := watchRepoCreated(context.Background())
		_, done, err := a.openRepo(ctx, rs, true)
		if err != nil {
			t.Fatal(err)
		}
		done()
		if created.Load() != want {
			t.Errorf("open %d: created %v", i+1, created.Load())
		}
	}
	res := api.RunResult{Status: api.StatusSuccess, Message: "Removed 1 old backup."}
	noteNewRepo(&res)
	if res.Status != api.StatusWarning || !strings.Contains(res.Message, "right disk or share") || !strings.HasSuffix(res.Message, ". Removed 1 old backup") {
		t.Errorf("%+v", res)
	}
	res = api.RunResult{Status: api.StatusFailed, Message: "no space"}
	if noteNewRepo(&res); res.Status != api.StatusFailed {
		t.Error("a failed run became a warning")
	}
}
