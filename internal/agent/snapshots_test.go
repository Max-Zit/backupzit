package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/api"
)

// #90: a job that requires snapshots fails on an agent that reads files
// live (Linux), before it opens the repository, instead of backing up
// without them.
func TestRequiredSnapshotsWithoutSnapshots(t *testing.T) {
	a := &Agent{VSS: false}
	res := a.backup(context.Background(), api.Run{Kind: api.KindBackup, Paths: []string{t.TempDir()}, Snapshots: api.SnapshotsRequired})
	if res.Status != api.StatusFailed || !strings.Contains(res.Message, "requires snapshots") {
		t.Fatalf("got %s %q", res.Status, res.Message)
	}
}
