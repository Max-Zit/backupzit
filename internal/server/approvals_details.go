package server

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/max-zit/backupzit/internal/repo"
)

// What an approver has to know besides the title and the object of a request:
// shown on the Approvals page, and in the mail and the audit entry about the
// request (0.88).

// approvalDetails are those facts in language l, one per line; most requests
// have none.
func (s *Server) approvalDetails(ctx context.Context, l *language, a Approval) ([]string, error) {
	switch a.Action {
	case "agent.delete":
		return s.removalDetails(ctx, l, a)
	case "user.role":
		var p userRoleRequest
		if err := json.Unmarshal(a.Payload, &p); err != nil {
			return nil, err
		}
		cur, err := s.store.GetUser(ctx, a.ObjectID)
		if err != nil {
			return nil, err
		}
		out := userChangeDetails(l, cur, p.User)
		// An account without rights gets another address alone: who gives it
		// rights again should know that it may have been somebody's second one.
		at, err := s.store.emailChangedAt(ctx, cur.ID)
		if err != nil {
			return nil, err
		}
		if at != nil && time.Since(*at) < addressRecent {
			out = append(out, l.T("The email address of this account was changed on %s. Accounts with one address count as one person.", at.Local().Format("2006-01-02 15:04")))
		}
		return out, nil
	case "user.email":
		var p userEmailRequest
		if err := json.Unmarshal(a.Payload, &p); err != nil {
			return nil, err
		}
		return []string{changeLine(l, "Email", p.Before, p.Email)}, nil
	case "job.anomaly_mode":
		var p anomalyModeChange
		if err := json.Unmarshal(a.Payload, &p); err != nil {
			return nil, err
		}
		return []string{changeLine(l, "Check for suspicious backups", l.T(anomalyModeTitle(p.Before)), l.T(anomalyModeTitle(p.Mode)))}, nil
	}
	return nil, nil
}

// commandChange shows the command before the backup now and after a requested
// edit of a job or a job for several agents ("": the edit leaves it).
func (s *Server) commandChange(ctx context.Context, l *language, a Approval) (string, error) {
	var from, to string
	switch a.Action {
	case "job.update":
		c := a.JobChange()
		if !slices.Contains(c.Held, "pre_command") {
			return "", nil
		}
		j, err := s.store.GetJob(ctx, a.ObjectID)
		if err != nil {
			return "", err
		}
		if err := s.store.openPreCommand(&c); err != nil {
			return "", err
		}
		from, to = j.Options.PreCommand, c.PreCommand
	case "group.update":
		g, err := s.store.GetJobGroup(ctx, a.ObjectID)
		if err != nil {
			return "", err
		}
		from, to = g.Options.PreCommand, a.GroupUpdate().Group.Options.PreCommand
	}
	if from == to {
		return "", nil
	}
	return changeLine(l, "Command before the backup", from, to), nil
}

// addressRecent is how long a changed address is pointed out to the approver.
const addressRecent = 30 * 24 * time.Hour

// changeLine names a value before and after a change, or the value when it
// stays. label is an English catalog key.
func changeLine(l *language, label, from, to string) string {
	show := func(v string) string {
		if v == "" {
			return "—"
		}
		return v
	}
	if from == to {
		return l.T(label) + ": " + show(to)
	}
	return l.T(label) + ": " + show(from) + " → " + show(to)
}

// userChangeDetails is what saving p gives the account cur. Its address is
// always named: it decides who counts as one person.
func userChangeDetails(l *language, cur, p User) []string {
	out := []string{changeLine(l, "Role", l.T(cur.RoleName()), l.T(p.RoleName())),
		changeLine(l, "Email", strings.TrimSpace(cur.Email), strings.TrimSpace(p.Email))}
	if name := strings.TrimSpace(p.DisplayName); name != cur.DisplayName {
		out = append(out, changeLine(l, "Full name", cur.DisplayName, name))
	}
	if cur.Disabled && !p.Disabled {
		out = append(out, l.T("The account is disabled now and gets enabled."))
	}
	return out
}

// removalDetails says what goes with an agent: its program, its backups and
// whose backups else. In the words of the remove dialog.
func (s *Server) removalDetails(ctx context.Context, l *language, a Approval) ([]string, error) {
	var o removalOpts
	if err := json.Unmarshal(a.Payload, &o); err != nil {
		return nil, err
	}
	var out []string
	if o.Uninstall {
		out = append(out, l.T("Uninstall the agent from the computer"))
	}
	switch o.Backups {
	case removeAllBackups:
		out = append(out, l.T("Delete all backups of this agent")+" ("+l.T("cannot be undone")+")")
	case removeKeepLast:
		out = append(out, l.T("Keep only the newest backup of each job"))
	default:
		return append(out, l.T("Keep all backups")), nil
	}
	repos, err := s.store.agentRepos(ctx, a.ObjectID)
	if err != nil {
		return nil, err
	}
	if shared := sharedWith(repos); len(shared) > 0 {
		out = append(out, l.T("Other agents stored restore points in the same repositories (further proxies of a vCenter connection, nodes of a cluster): %v. Deleting backups here deletes theirs the same way.", strings.Join(shared, ", ")))
	}
	jobs, err := s.store.ListJobs(ctx)
	if err != nil {
		return nil, err
	}
	if names := proxyJobs(jobs, a.ObjectID); len(names) > 0 {
		out = append(out, l.T("This agent also backs up other systems; deleting its backups deletes theirs too:")+" "+strings.Join(names, ", "))
	}
	return out, nil
}

// sharedWith names the other agents with restore points in the repositories.
func sharedWith(repos []agentRepo) []string {
	var out []string
	for _, x := range repos {
		for _, n := range x.OtherAgents {
			if !slices.Contains(out, n) {
				out = append(out, n)
			}
		}
	}
	sort.Strings(out)
	return out
}

// proxyJobs names the jobs of an agent that back up other systems.
func proxyJobs(jobs []Job, agentID int64) []string {
	var out []string
	for _, j := range jobs {
		if j.AgentID == agentID && (j.Kind == JobVM || j.Kind == JobM365 || j.Kind == JobNAS) {
			out = append(out, j.Name)
		}
	}
	return out
}

// auditDetails is approvalDetails for the audit log, "" when there are none.
func (s *Server) auditDetails(ctx context.Context, a Approval) string {
	d, err := s.approvalDetails(ctx, languages[0], a)
	if err != nil {
		s.log.Warn("approval request not described in full", "action", a.Action, "object", a.ObjectID, "err", err)
	}
	if len(d) == 0 {
		return ""
	}
	return ": " + strings.Join(d, "; ")
}

// retentionChange is the retention of a job before and after a request.
type retentionChange struct{ From, To repo.RetentionPolicy }

// retentionOf tells how a pending edit shortens the retention (nil: it does
// not). Of a job for several agents the request holds only the new one; the
// old is that of now, for a request on another state is not carried out.
func (s *Server) retentionOf(ctx context.Context, a Approval) *retentionChange {
	switch a.Action {
	case "job.update":
		if c := a.JobChange(); c.ShorterRetention() {
			return &retentionChange{c.Before.Retention, c.After.Retention}
		}
	case "group.update":
		c := a.GroupUpdate()
		if c.Before == "" {
			return nil
		}
		if g, err := s.store.GetJobGroup(ctx, a.ObjectID); err == nil && shorterRetention(g.Retention, c.Group.Retention) {
			return &retentionChange{g.Retention, c.Group.Retention}
		}
	}
	return nil
}

// retentionAudit notes a changed retention in the audit log.
func retentionAudit(old, cur repo.RetentionPolicy) string {
	if old == cur {
		return ""
	}
	return fmt.Sprintf("; retention changed: %s → %s", retentionText(languages[0], old), retentionText(languages[0], cur))
}
