package agent

import (
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
)

// On immutable storage a running backup writes its recover note at most
// every 30 minutes: every note there stays locked for the lock period
// (0.73 review L5). Elsewhere every few minutes.
func TestRecoverNoteInterval(t *testing.T) {
	for _, c := range []struct {
		url      string
		lockDays int
		want     time.Duration
	}{
		{"/srv/backups/pc1", 0, recoverNoteEvery},
		{"s3://s3.example.com/bucket/pc1", 0, recoverNoteEvery},
		{"s3://s3.example.com/bucket/pc1", 30, 30 * time.Minute},
		{"hardened://nas:8500/pc1", 0, 30 * time.Minute},
	} {
		run := api.Run{Repository: api.Repository{URL: c.url, S3LockDays: c.lockDays}}
		if got := recoverNoteInterval(run); got != c.want {
			t.Errorf("%s (lock %d days): every %v, want %v", c.url, c.lockDays, got, c.want)
		}
	}
}
