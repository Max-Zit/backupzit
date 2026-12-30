package agent

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
)

// Backups somebody removed while the run waited for the repository do not
// count for the retention: it keeps as many as the policy says of those left.
func TestRetentionListsAgainUnderTheLock(t *testing.T) {
	ctx := context.Background()
	be, err := backend.OpenLocal(filepath.Join(t.TempDir(), "repo"))
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Init(ctx, be, repo.Password("relist"))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	tree, err := r.SaveTree(ctx, &repo.Tree{})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	var ids []repo.ID
	for i := range 4 { // oldest first
		id, err := r.SaveSnapshot(ctx, &repo.Snapshot{Time: time.Now().Add(time.Duration(i-10) * time.Hour), Tree: tree, Tags: []string{jobTag(5)}})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// Between the first list and the removal: the two newest go.
		for _, id := range ids[2:] {
			_ = be.Remove(ctx, "snapshots/"+id.String())
		}
		_ = json.NewEncoder(w).Encode(api.KeepReply{})
	}))
	defer ts.Close()
	a := New(&Config{ServerURL: ts.URL}, slog.New(slog.NewTextHandler(io.Discard, nil)), "test")
	gone, note, _ := a.applyRetention(ctx, r, api.Run{ID: 7, JobID: 5, Retention: &repo.RetentionPolicy{KeepLast: 2}})
	if len(gone) != 0 {
		t.Errorf("removed %d of the 2 backups left: %s", len(gone), note)
	}
}
