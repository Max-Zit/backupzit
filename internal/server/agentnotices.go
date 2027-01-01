package server

import (
	"context"
	"sync"
	"time"
)

// What one agent reports can make the console write to the audit log and send
// emails. An agent somebody took over could do that with every poll, so each
// kind of notice has a limit for a day.

// noticeLimit counts the notices of each agent and kind (in memory: after a
// restart of the console the day begins anew).
type noticeLimit struct {
	mu sync.Mutex
	m  map[noticeKey]noticeDay
}

type noticeKey struct {
	agent int64
	kind  string
}

type noticeDay struct {
	since time.Time
	n     int
}

// take tells whether one more notice of this kind may go out, at most limit
// within a day, and whether it is the last of them.
func (x *noticeLimit) take(agentID int64, kind string, limit int, now time.Time) (ok, last bool) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.m == nil {
		x.m = map[noticeKey]noticeDay{}
	}
	if len(x.m) > 10000 { // agents that are gone
		for k, d := range x.m {
			if now.Sub(d.since) >= 24*time.Hour {
				delete(x.m, k)
			}
		}
	}
	k := noticeKey{agentID, kind}
	d := x.m[k]
	if age := now.Sub(d.since); age >= 24*time.Hour || age < 0 {
		d = noticeDay{since: now}
	}
	if d.n >= limit {
		return false, false
	}
	d.n++
	x.m[k] = d
	return true, d.n == limit
}

// maxAgentAudit is how often a day one action of an agent is audited.
const maxAgentAudit = 10

// auditAgent writes what an agent caused to the audit log, at most
// maxAgentAudit times a day for each action.
func (s *Server) auditAgent(ctx context.Context, agentID int64, action, detail, remote string) {
	ok, last := s.agentNotices.take(agentID, action, maxAgentAudit, s.clock())
	if !ok {
		return
	}
	if last {
		detail += "; it happened often today: further ones within a day are not recorded"
	}
	s.appendAudit(ctx, "", action, detail, remote)
}
