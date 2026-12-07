package server

import (
	"context"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

// Agents send their own time with every poll (0.44.0 and newer). A clock
// that is off makes backups to S3 and Azure fail (requests are refused
// when the time differs by more than 15 minutes) and schedules run at the
// wrong hour, so the console warns before that happens.

// clockSkewWarn is the offset from which the console warns.
const clockSkewWarn = 2 * time.Minute

type clockTracker struct {
	mu sync.Mutex
	m  map[int64]clockEntry
}

type clockEntry struct {
	offset time.Duration // agent time minus console time
	at     time.Time
}

// seen records the time an agent reported (unix milliseconds) at now.
func (c *clockTracker) seen(agentID, agentMillis int64, now time.Time) {
	if agentMillis <= 0 {
		return // older agent
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[int64]clockEntry{}
	}
	c.m[agentID] = clockEntry{offset: time.UnixMilli(agentMillis).Sub(now), at: now}
}

// skewed lists the agents whose clock is off by clockSkewWarn or more,
// from polls of the last 15 minutes.
func (c *clockTracker) skewed(now time.Time) map[int64]time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := map[int64]time.Duration{}
	for id, e := range c.m {
		if now.Sub(e.at) > 15*time.Minute {
			continue
		}
		if e.offset >= clockSkewWarn || e.offset <= -clockSkewWarn {
			out[id] = e.offset
		}
	}
	return out
}

// offset is how far an agent's clock was off at its last poll within the
// last hour (ok false: no recent report).
func (c *clockTracker) offset(agentID int64, now time.Time) (time.Duration, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[agentID]
	if !ok || now.Sub(e.at) > time.Hour {
		return 0, false
	}
	return e.offset, true
}

// Repository locks carry the time of the machine that wrote them, and a
// lock older than 30 minutes counts as left behind by a crashed holder
// (repo/lock.go). A backup or restore on an agent whose clock is far
// behind writes a lock that looks expired to the console, and one far
// ahead a lock the console ignores as planted, so a deletion by the
// console could remove data that backup still relies on (S29). The
// console knows each agent's clock offset from its polls; it refuses its
// own deletions in a repository while an agent that uses it is off by
// lockSkewLimit or more (a lock is refreshed every 5 minutes, which leaves
// a margin to the 30). The storage's own file times would also tell the
// age, but not every storage has them (S3 and Azure differ, a hardened
// repository hides them) and a storage clock can be off as well.
const lockSkewLimit = 15 * time.Minute

// writerClockOff says why the console must not delete in repoURL now: an
// agent that backs up to it, copies from it or restores from it has a
// clock off by lockSkewLimit or more (nil: none).
func (s *Server) writerClockOff(ctx context.Context, repoURL string) error {
	rows, err := s.store.db.Query(ctx, `SELECT DISTINCT a.id, `+agentNameSQL+` FROM runs r JOIN agents a ON a.id=r.agent_id
		WHERE (r.repo_url=$1 OR r.source_repo_url=$1) AND a.removed_at IS NULL`, repoURL)
	if err != nil {
		return err
	}
	type writer struct {
		id   int64
		name string
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (writer, error) {
		var w writer
		err := r.Scan(&w.id, &w.name)
		return w, err
	})
	if err != nil {
		return err
	}
	now := s.clock()
	for _, w := range list {
		off, ok := s.clocks.offset(w.id, now)
		if ok && (off >= lockSkewLimit || off <= -lockSkewLimit) {
			return textError{"the clock of %s is off by %d minutes from the console's, so its repository locks cannot be judged: turn on time synchronization there, then try again", []any{w.name, int(off.Abs().Minutes())}}
		}
	}
	return nil
}

// skewText says how far and in which direction a clock is off.
func skewText(l *language, d time.Duration) string {
	ahead := d > 0
	if d < 0 {
		d = -d
	}
	n := humanAge(l, d)
	if ahead {
		return l.T("the clock of this computer is %s ahead of the console — turn on time synchronization there (S3 and Azure refuse requests from 15 minutes on)", n)
	}
	return l.T("the clock of this computer is %s behind the console — turn on time synchronization there (S3 and Azure refuse requests from 15 minutes on)", n)
}

// skewShort is the offset for the agents table, e.g. "+12 min".
func skewShort(l *language, d time.Duration) string {
	if d < 0 {
		return "−" + humanAge(l, -d)
	}
	return "+" + humanAge(l, d)
}
