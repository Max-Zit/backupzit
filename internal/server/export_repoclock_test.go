package server

import "time"

// SetAgentClockOffset records that an agent's clock is off by d, as its
// poll would (S29).
func (s *Server) SetAgentClockOffset(agentID int64, d time.Duration) {
	now := s.clock()
	s.clocks.seen(agentID, now.Add(d).UnixMilli(), now)
}
