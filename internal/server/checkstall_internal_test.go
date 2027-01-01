package server

import (
	"testing"

	"github.com/max-zit/backupzit/internal/api"
)

// A data check that hangs is pointed out like a backup.
func TestDataCheckIsWatched(t *testing.T) {
	if d, ok := stallAfter(api.KindRepoCheck, ""); !ok || d != checkStallAfter {
		t.Errorf("%s %v", d, ok)
	}
}
