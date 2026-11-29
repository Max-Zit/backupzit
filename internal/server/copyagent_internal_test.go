package server

import (
	"testing"
	"time"
)

// #82: an agent that only runs a copy job (e.g. the one on the BackupZit
// server copying the clients' backups) backs up nothing of its own: it is
// listed as an agent in no backup job.
func TestCopyAgentIsNotProtectedByCopying(t *testing.T) {
	now := time.Now()
	old := now.Add(-48 * time.Hour)
	agents := []Agent{{ID: 1, Hostname: "pc", EnrolledAt: old}, {ID: 2, Hostname: "server", EnrolledAt: old}}
	jobs := []Job{{ID: 10, Kind: JobFiles, AgentID: 1, Enabled: true}, {ID: 11, Kind: JobCopy, AgentID: 2, Enabled: true}}
	bare := unprotectedAgents(agents, jobs, now)
	if len(bare) != 1 || bare[0].ID != 2 {
		t.Errorf("without backup: %+v", bare)
	}
}
