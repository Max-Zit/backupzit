package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Agents that are not always on (#84). An agent that has not contacted the
// console for 15 minutes counts as missing: the dashboard lists it under
// Needs attention, GET /api/v1/status reports ok=false (agents_missing) and
// the daily report is marked ATTENTION and names it. Laptops and desktops
// are off for hours or weeks, so each agent has its own threshold: the
// default, a number of hours or days, or never. The online state (Online,
// 3 minutes) stays factual, and the RPO of the jobs still reports missing
// backups.

const (
	defaultMissingAfter = 15 * time.Minute
	missingNever        = -1
	maxMissingHours     = 720
	maxMissingDays      = 365
)

// MissingThreshold is how long the agent may go without contact before it
// counts as missing; 0 for never. Recovery agents never count: they exist
// for one restore and are removed automatically.
func (a Agent) MissingThreshold() time.Duration {
	switch {
	case a.MissingAfter < 0 || a.Recovery:
		return 0
	case a.MissingAfter == 0:
		return defaultMissingAfter
	}
	return time.Duration(a.MissingAfter) * time.Minute
}

// AlwaysOn reports whether the agent counts as missing after the default 15
// minutes (the label always_on of the agent metrics): false for an agent
// with a threshold of hours, days or never, and for recovery agents.
func (a Agent) AlwaysOn() bool { return a.MissingAfter == 0 && !a.Recovery }

// Missing reports whether the agent counts as missing at now: not seen for
// longer than its threshold.
func (a Agent) Missing(now time.Time) bool {
	d := a.MissingThreshold()
	if d == 0 {
		return false
	}
	return a.LastSeen == nil || now.Sub(*a.LastSeen) > d
}

// MissingUnit is the choice the agent page shows: default, hours, days or
// never. Whole days are shown as days.
func (a Agent) MissingUnit() string {
	switch {
	case a.MissingAfter < 0:
		return "never"
	case a.MissingAfter == 0:
		return "default"
	case a.MissingAfter%(24*60) == 0:
		return "days"
	}
	return "hours"
}

// MissingHours and MissingDays are the numbers the form shows (a sensible
// start value when the other unit is chosen).
func (a Agent) MissingHours() int {
	if a.MissingUnit() == "hours" {
		return max(a.MissingAfter/60, 1)
	}
	return 8
}

func (a Agent) MissingDays() int {
	if a.MissingUnit() == "days" {
		return a.MissingAfter / (24 * 60)
	}
	return 7
}

// missingAfterEN describes a threshold for the audit log.
func missingAfterEN(m int) string {
	switch a := (Agent{MissingAfter: m}); a.MissingUnit() {
	case "never":
		return "never (not always on)"
	case "default":
		return "after 15 minutes (default)"
	case "days":
		return fmt.Sprintf("after %d days", a.MissingDays())
	}
	return fmt.Sprintf("after %d hours", m/60)
}

var (
	errMissingHours = errors.New("Enter 1 to 720 hours.") // maxMissingHours
	errMissingDays  = errors.New("Enter 1 to 365 days.")  // maxMissingDays
	errMissingUnit  = errors.New("Choose when the agent counts as missing.")
)

// parseMissingAfter reads the form of the agent page into minutes (0 the
// default, -1 never).
func parseMissingAfter(unit, hours, days string) (int, error) {
	switch unit {
	case "default":
		return 0, nil
	case "never":
		return missingNever, nil
	case "hours":
		n, err := strconv.Atoi(strings.TrimSpace(hours))
		if err != nil || n < 1 || n > maxMissingHours {
			return 0, errMissingHours
		}
		return n * 60, nil
	case "days":
		n, err := strconv.Atoi(strings.TrimSpace(days))
		if err != nil || n < 1 || n > maxMissingDays {
			return 0, errMissingDays
		}
		return n * 24 * 60, nil
	}
	return 0, errMissingUnit
}

// SetAgentMissingAfter stores when the agent counts as missing.
func (s *Store) SetAgentMissingAfter(ctx context.Context, id int64, minutes int) error {
	tag, err := s.db.Exec(ctx, `UPDATE agents SET missing_after=$2 WHERE id=$1 AND removed_at IS NULL`, id, minutes)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// missingAgents counts the agents that count as missing at now.
func missingAgents(agents []Agent, now time.Time) int {
	n := 0
	for _, a := range agents {
		if a.Missing(now) {
			n++
		}
	}
	return n
}

func (s *Server) handleAgentMissing(w http.ResponseWriter, r *http.Request, user string) {
	id, err := pathID(r)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	back := fmt.Sprintf("/agents/%d", id)
	a, err := s.store.GetAgent(r.Context(), id)
	if errors.Is(err, ErrNotFound) {
		http.NotFound(w, r)
		return
	} else if err != nil {
		s.serverError(w, err)
		return
	}
	if a.Recovery {
		redirectErr(w, r, back, errors.New("A recovery agent never counts as missing."))
		return
	}
	m, err := parseMissingAfter(r.FormValue("missing"), r.FormValue("missing_hours"), r.FormValue("missing_days"))
	if err != nil {
		redirectErr(w, r, back, err)
		return
	}
	// Nobody would be told any more that the agent is gone: not with a stolen
	// session alone.
	if m == missingNever && a.MissingAfter != missingNever &&
		!s.stepUp(w, r, user, "When the agent counts as missing", requestLanguage(r).T("Never count %v as missing? Nobody is told any more when it stays away.", a.Name()), back, "missing") {
		return
	}
	if err := s.store.SetAgentMissingAfter(r.Context(), id, m); err != nil {
		redirectErr(w, r, back, err)
		return
	}
	if m != a.MissingAfter {
		s.audit(r, "agent.missing_after", "agent %d (%s): counts as missing %s → %s", a.ID, a.Hostname, missingAfterEN(a.MissingAfter), missingAfterEN(m))
	}
	redirectMsg(w, r, back, "Saved.")
}
