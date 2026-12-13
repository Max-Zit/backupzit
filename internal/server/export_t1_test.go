package server

import (
	"context"
	"time"
)

// QueueAgentUpdateForTest queues an update of an agent to a made-up
// package (T1 pentest races).
func (s *Store) QueueAgentUpdateForTest(ctx context.Context, agentID int64) (int64, error) {
	return s.QueueAgentUpdate(ctx, agentID, agentUpdate{File: "backupzit-agent.msi", Version: "9.9.9"})
}

// ResetLoginGuardForTest forgets failed sign-ins and address blocks, so a
// test can go on after it provoked them on purpose.
func (s *Server) ResetLoginGuardForTest(ctx context.Context) {
	s.guard.mu.Lock()
	s.guard.fails = map[string][]time.Time{}
	s.guard.mu.Unlock()
	_, _ = s.store.db.Exec(ctx, `DELETE FROM login_blocks`)
}
