package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/max-zit/backupzit/internal/imaging"
	"github.com/max-zit/backupzit/internal/pve"
	"github.com/max-zit/backupzit/internal/repo"
)

// A JobGroup is a files job for several agents: the selected ones, all of
// an operating system or all agents. The console keeps one ordinary job per
// matching agent (its members), so runs, restores and reports work as for
// any job, and agents that join later are added by the scheduler.
type JobGroup struct {
	ID         int64
	Kind       string // JobFiles, JobImage (all internal disks, Windows) or JobSystem (Linux)
	Name       string
	Scope      string // GroupAgents, GroupAll, GroupWindows, GroupLinux, GroupMacOS
	AgentIDs   []int64
	ExcludeIDs []int64
	TargetID   int64
	TargetName string
	Paths      []string
	Excludes   []string
	Schedule   string
	Retention  repo.RetentionPolicy
	Options    JobOptions
	Enabled    bool
	CreatedAt  time.Time
}

const (
	GroupAgents  = "agents"
	GroupAll     = "all"
	GroupWindows = "windows"
	GroupLinux   = "linux"
	GroupMacOS   = "macos"
	// GroupHVCluster: the nodes of the Hyper-V failover cluster named in
	// Options.HVCluster (a VM job; each node backs up the clustered VMs it
	// owns, all into one repository of the cluster).
	GroupHVCluster = "hvcluster"
)

var groupScopes = []string{GroupAgents, GroupAll, GroupWindows, GroupLinux, GroupMacOS, GroupHVCluster}

// Matches reports whether the group backs up agent a.
func (g JobGroup) Matches(a Agent) bool {
	if a.Recovery || a.RemovedAt != nil {
		return false
	}
	// An agent without root runs only some kinds of jobs (#161): it gets
	// no new member of the others (one it had stays: userModeKeeps), and
	// the group page lists it with the reason (groupRows).
	if a.UserMode && !userModeJob(g.Kind) {
		return false
	}
	if g.Scope == GroupHVCluster || g.Kind == JobVM {
		return g.Scope == GroupHVCluster && g.Kind == JobVM && g.Options.HVCluster != "" && a.HVClusterTrusted() &&
			strings.EqualFold(a.HVCluster(), g.Options.HVCluster) && !slices.Contains(g.ExcludeIDs, a.ID)
	}
	// Disk images are made of Windows computers, system backups of Linux
	// ones, also when the agents are chosen.
	switch g.Kind {
	case JobImage:
		if agentPlatform(a) != GroupWindows {
			return false
		}
	case JobSystem:
		if agentPlatform(a) != GroupLinux {
			return false
		}
	}
	if g.Scope == GroupAgents {
		return slices.Contains(g.AgentIDs, a.ID)
	}
	if slices.Contains(g.ExcludeIDs, a.ID) {
		return false
	}
	switch g.Scope {
	case GroupAll:
		return true
	case GroupWindows, GroupLinux, GroupMacOS:
		return agentPlatform(a) == g.Scope
	}
	return false
}

// IsWindows reports whether the agent runs on Windows (job forms).
func (a Agent) IsWindows() bool { return agentPlatform(a) == GroupWindows }

// IsLinux tells whether the agent runs on Linux.
func (a Agent) IsLinux() bool { return agentPlatform(a) == GroupLinux }

// agentPlatform is GroupWindows, GroupLinux or GroupMacOS for the agent:
// the family it reported first (OSFamily), else that of its system.
func agentPlatform(a Agent) string {
	if a.OSFamily != "" {
		return a.OSFamily
	}
	return osFamily(a.OS)
}

// osFamily is GroupWindows, GroupLinux or GroupMacOS for the operating
// system an agent reports: "Windows 11 Pro (build …)", the PRETTY_NAME of
// a Linux distribution ("Ubuntu 24.04.1 LTS") or "darwin".
// windowsOS tells whether an agent's reported system name is Windows. The
// agent reports the product name, and some Windows editions do not carry
// the word Windows: Microsoft Hyper-V Server 2016/2019 ("Hyper-V Server
// 2019") and Azure Stack HCI (#158).
func windowsOS(name string) bool {
	os := strings.ToLower(name)
	return strings.Contains(os, "windows") || strings.Contains(os, "hyper-v server") || strings.Contains(os, "azure stack hci")
}

func osFamily(name string) string {
	os := strings.ToLower(name)
	switch {
	case os == "":
		return ""
	case windowsOS(name):
		return GroupWindows
	case strings.Contains(os, "darwin"), strings.Contains(os, "macos"), strings.Contains(os, "mac os"):
		return GroupMacOS
	}
	return GroupLinux
}

// member is the job of the group for one agent.
func (g JobGroup) member(agentID int64) Job {
	j := Job{Kind: g.Kind, AgentID: agentID, TargetID: g.TargetID, Name: g.Name, Paths: g.Paths, Excludes: g.Excludes,
		Schedule: g.Schedule, Retention: g.Retention, Options: g.Options, Enabled: g.Enabled, GroupID: &g.ID}
	if g.Kind == JobImage {
		all := imaging.AllDisks
		j.ImageDisk = &all
	}
	return j
}

// sameSettings reports whether a member job already has the group's settings.
func (g JobGroup) sameSettings(j Job) bool {
	return j.Name == g.Name && slices.Equal(j.Paths, g.Paths) && slices.Equal(j.Excludes, g.Excludes) &&
		j.Schedule == g.Schedule && j.Retention == g.Retention && sameJSON(j.Options, g.Options)
}

func (g *JobGroup) check() error {
	g.Name = strings.TrimSpace(g.Name)
	if g.Name == "" {
		return errors.New("enter a name")
	}
	if !slices.Contains(groupScopes, g.Scope) {
		return errors.New("choose which agents the job backs up")
	}
	if g.Scope == GroupAgents && len(g.AgentIDs) == 0 {
		return errors.New("choose at least one agent")
	}
	if (g.Scope == GroupHVCluster) != (g.Kind == JobVM) {
		return errors.New("a job for a Hyper-V cluster backs up its virtual machines; for the other kinds choose agents")
	}
	g.Options.ImageExclude = nil // disks are left out of the job of one machine only (#83)
	switch g.Kind {
	case JobVM:
		if g.Options.HVCluster == "" {
			return errors.New("choose the Hyper-V cluster")
		}
		if len(g.Paths) == 0 {
			return errors.New("choose the virtual machines to back up, or all of them")
		}
		if !(len(g.Paths) == 1 && g.Paths[0] == "*") {
			for _, v := range g.Paths {
				if n, err := strconv.Atoi(v); err != nil || n < 100 {
					return fmt.Errorf("invalid guest ID %q", v)
				}
			}
		}
		g.Excludes = []string{}
	case "", JobFiles:
		g.Kind = JobFiles
		if len(g.Paths) == 0 {
			return errors.New("enter at least one folder")
		}
	case JobImage:
		if g.Scope == GroupLinux || g.Scope == GroupMacOS {
			return errors.New("disk images are made of Windows computers; choose all agents, all Windows agents or chosen agents")
		}
		g.Paths, g.Excludes = []string{}, []string{}
	case JobSystem:
		if g.Scope == GroupWindows || g.Scope == GroupMacOS {
			return errors.New("Linux system backups are made of Linux computers; choose all agents, all Linux agents or chosen agents")
		}
		g.Paths = []string{"/"}
	default:
		return errors.New("a job for several agents backs up files and folders, disk images or Linux systems")
	}
	if g.Scope == GroupAgents {
		g.ExcludeIDs = nil
	} else {
		g.AgentIDs = nil
	}
	if g.AgentIDs == nil {
		g.AgentIDs = []int64{}
	}
	if g.ExcludeIDs == nil {
		g.ExcludeIDs = []int64{}
	}
	if g.Excludes == nil {
		g.Excludes = []string{}
	}
	return g.Options.Validate()
}

const groupCols = `g.id, g.kind, g.name, g.scope, g.agent_ids, g.exclude_ids, g.target_id, st.name, g.paths, g.excludes, g.schedule, g.retention, g.options, g.enabled, g.created_at`

const groupFrom = ` FROM job_groups g JOIN storage_targets st ON st.id=g.target_id`

func scanGroup(r pgx.Row) (JobGroup, error) {
	var g JobGroup
	err := r.Scan(&g.ID, &g.Kind, &g.Name, &g.Scope, &g.AgentIDs, &g.ExcludeIDs, &g.TargetID, &g.TargetName, &g.Paths, &g.Excludes,
		&g.Schedule, &g.Retention, &g.Options, &g.Enabled, &g.CreatedAt)
	return g, err
}

func (s *Store) ListJobGroups(ctx context.Context) ([]JobGroup, error) {
	rows, err := s.db.Query(ctx, `SELECT `+groupCols+groupFrom+` ORDER BY g.name`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (JobGroup, error) { return scanGroup(r) })
}

func (s *Store) GetJobGroup(ctx context.Context, id int64) (JobGroup, error) {
	g, err := scanGroup(s.db.QueryRow(ctx, `SELECT `+groupCols+groupFrom+` WHERE g.id=$1`, id))
	return g, notFound(err)
}

func (s *Store) CreateJobGroup(ctx context.Context, g JobGroup) (int64, error) {
	if err := g.check(); err != nil {
		return 0, err
	}
	if _, err := s.GetTarget(ctx, g.TargetID); err != nil {
		return 0, errors.New("unknown storage target")
	}
	if err := s.checkGroupSchedule(ctx, &g); err != nil {
		return 0, err
	}
	var id int64
	err := s.db.QueryRow(ctx, `INSERT INTO job_groups(name, scope, agent_ids, exclude_ids, target_id, paths, excludes, schedule, retention, options, enabled, kind)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,true,$11) RETURNING id`,
		g.Name, g.Scope, g.AgentIDs, g.ExcludeIDs, g.TargetID, g.Paths, g.Excludes, g.Schedule, g.Retention, g.Options, g.Kind).Scan(&id)
	return id, err
}

// checkGroupSchedule refuses a schedule no member job could take (C6).
func (s *Store) checkGroupSchedule(ctx context.Context, g *JobGroup) error {
	j := g.member(0)
	if err := s.checkSchedule(ctx, &j); err != nil {
		return err
	}
	g.Schedule = j.Schedule
	return nil
}

// UpdateJobGroup saves the settings of a group (not its storage target);
// the members follow with the next reconcileGroups.
func (s *Store) UpdateJobGroup(ctx context.Context, g JobGroup) error {
	if err := g.check(); err != nil {
		return err
	}
	if err := s.checkGroupSchedule(ctx, &g); err != nil {
		return err
	}
	_, err := s.db.Exec(ctx, `UPDATE job_groups SET name=$2, scope=$3, agent_ids=$4, exclude_ids=$5, paths=$6, excludes=$7, schedule=$8, retention=$9, options=$10 WHERE id=$1`,
		g.ID, g.Name, g.Scope, g.AgentIDs, g.ExcludeIDs, g.Paths, g.Excludes, g.Schedule, g.Retention, g.Options)
	return err
}

func (s *Store) SetJobGroupEnabled(ctx context.Context, id int64, enabled bool) error {
	if _, err := s.db.Exec(ctx, `UPDATE job_groups SET enabled=$2 WHERE id=$1`, id, enabled); err != nil {
		return err
	}
	_, err := s.db.Exec(ctx, `UPDATE jobs SET enabled=$2, last_scheduled_at=now() WHERE group_id=$1`, id, enabled)
	return err
}

// DeleteJobGroup deletes the group and its member jobs; their backups stay.
func (s *Store) DeleteJobGroup(ctx context.Context, id int64) error {
	if _, err := s.db.Exec(ctx, keepJobNameSQL+`(j.group_id=$1 OR j.source_job_id IN (SELECT id FROM jobs WHERE group_id=$1))`, id); err != nil {
		return err
	}
	_, err := s.db.Exec(ctx, `DELETE FROM job_groups WHERE id=$1`, id)
	return err
}

func (s *Store) groupMembers(ctx context.Context, id int64) ([]Job, error) {
	rows, err := s.db.Query(ctx, `SELECT `+jobCols+jobFrom+` WHERE j.group_id=$1 ORDER BY a.hostname`, id)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Job, error) { return scanJob(r) })
}

// groupChange is what reconcileGroups did, for the audit log.
type groupChange struct {
	Group, Agent string
	What         string // English, for the audit log
}

// reconcileGroups gives every matching agent its member job, brings the
// members to the group's settings and removes members of agents the group
// no longer covers (their backups stay). An agent that cannot run the job
// yet (e.g. too old for {users}) is skipped and listed on the group page.
func (s *Store) reconcileGroups(ctx context.Context) ([]groupChange, error) {
	groups, err := s.ListJobGroups(ctx)
	if err != nil || len(groups) == 0 {
		return nil, err
	}
	agents, err := s.ListAgents(ctx)
	if err != nil {
		return nil, err
	}
	var changes []groupChange
	for _, g := range groups {
		members, err := s.groupMembers(ctx, g.ID)
		if err != nil {
			return changes, err
		}
		members, extra, err := s.dropExtraMembers(ctx, members)
		if err != nil {
			return changes, err
		}
		for _, m := range extra {
			changes = append(changes, groupChange{g.Name, m.Hostname, "second job without backups removed"})
		}
		have := map[int64]bool{}
		for _, m := range members {
			have[m.AgentID] = true
			if i := slices.IndexFunc(agents, func(a Agent) bool { return a.ID == m.AgentID }); i >= 0 && g.Matches(agents[i]) && !g.sameSettings(m) {
				u := g.member(m.AgentID)
				u.ID, u.Enabled = m.ID, m.Enabled
				_ = s.UpdateJob(ctx, u) // an agent that cannot run the new settings keeps the old ones (refusals)
			}
		}
		for _, a := range agents {
			if have[a.ID] || !g.Matches(a) {
				continue
			}
			if _, err := s.CreateJob(ctx, g.member(a.ID)); err == nil {
				changes = append(changes, groupChange{g.Name, a.Hostname, "added"})
			}
		}
		for _, m := range members {
			i := slices.IndexFunc(agents, func(a Agent) bool { return a.ID == m.AgentID })
			if i >= 0 && g.userModeKeeps(agents[i]) {
				continue
			}
			if i < 0 || !g.Matches(agents[i]) {
				if err := s.DeleteJob(ctx, m.ID); err != nil {
					return changes, err
				}
				changes = append(changes, groupChange{g.Name, m.Hostname, "removed (its backups stay)"})
			}
		}
	}
	return changes, nil
}

// dropExtraMembers deletes the second member jobs of an agent that never ran
// (Connect after a reinstall made them before 0.81, C7) and returns the
// members left. One with runs has backups of its own and stays.
func (s *Store) dropExtraMembers(ctx context.Context, members []Job) (left, extra []Job, err error) {
	count := map[int64]int{}
	for _, m := range members {
		count[m.AgentID]++
	}
	for _, m := range members {
		if count[m.AgentID] > 1 {
			gone, err := deleteUnusedJobs(ctx, s.db, `id=$1`, m.ID)
			if err != nil {
				return nil, nil, err
			}
			if gone {
				count[m.AgentID]--
				extra = append(extra, m)
				continue
			}
		}
		left = append(left, m)
	}
	return left, extra, nil
}

// execer is a pool or a transaction.
type execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// deleteUnusedJobs deletes the jobs that match cond, never ran and are not
// copied by another job, and tells whether there were any.
func deleteUnusedJobs(ctx context.Context, q execer, cond string, args ...any) (bool, error) {
	ct, err := q.Exec(ctx, `DELETE FROM jobs WHERE `+cond+` AND NOT EXISTS (SELECT 1 FROM runs r WHERE r.job_id=jobs.id)
		AND NOT EXISTS (SELECT 1 FROM jobs c WHERE c.source_job_id=jobs.id)`, args...) // #nosec G202 -- cond is a fixed text
	return err == nil && ct.RowsAffected() > 0, err
}

// refusals tells why members of g keep their old settings: their agents
// cannot run the job as it is now (C6). By agent.
func (s *Store) refusals(ctx context.Context, g JobGroup, agents []Agent, members []Job) map[int64]error {
	out := map[int64]error{}
	for _, m := range members {
		i := slices.IndexFunc(agents, func(a Agent) bool { return a.ID == m.AgentID })
		if i < 0 || !g.Matches(agents[i]) || g.sameSettings(m) {
			continue
		}
		j := g.member(m.AgentID)
		j.ID = m.ID
		if err := s.checkJob(ctx, &j); err != nil {
			out[m.AgentID] = err
		}
	}
	return out
}

// refusalText names the agents of a saved group that keep the old settings,
// with the reasons ("" when all took the change).
func (s *Store) refusalText(ctx context.Context, l *language, g JobGroup) (string, error) {
	agents, err := s.ListAgents(ctx)
	if err != nil {
		return "", err
	}
	members, err := s.groupMembers(ctx, g.ID)
	if err != nil {
		return "", err
	}
	refused := s.refusals(ctx, g, agents, members)
	var list []string
	for _, a := range agents {
		if err := refused[a.ID]; err != nil {
			list = append(list, a.Label()+": "+l.T(err.Error()))
		}
	}
	if n := len(list) - 5; n > 0 {
		list = append(list[:5], fmt.Sprintf("+%d", n))
	}
	return strings.Join(list, "; "), nil
}

// syncGroups runs reconcileGroups and writes its changes to the audit log.
func (s *Store) syncGroups(ctx context.Context) error {
	// Nodes a trusted node of their Hyper-V cluster lists join first (X1).
	joined, err := s.trustClusterNodes(ctx)
	for _, j := range joined {
		_, _ = s.AppendAudit(ctx, "", "agent.hvcluster", j, "")
	}
	if err != nil {
		return err
	}
	changes, err := s.reconcileGroups(ctx)
	for _, c := range changes {
		_, _ = s.AppendAudit(ctx, "", "group.member", fmt.Sprintf("group job %s: %s %s", c.Group, c.Agent, c.What), "")
	}
	return err
}

// groupMemberRow is one agent on the group page.
type groupMemberRow struct {
	Agent Agent
	Job   *Job
	Issue string // why the agent has no member job
	// Kept: why the member job keeps its old settings (C6).
	Kept string
	// WaitsOK: the agent reports the job's Hyper-V cluster but is not a
	// trusted node of it yet; a user can confirm it (X1).
	WaitsOK bool
}

// groupRows lists the agents of a group with their member jobs, and the
// matching agents that have none with the reason.
func (s *Store) groupRows(ctx context.Context, g JobGroup) ([]groupMemberRow, error) {
	agents, err := s.ListAgents(ctx)
	if err != nil {
		return nil, err
	}
	members, err := s.groupMembers(ctx, g.ID)
	if err != nil {
		return nil, err
	}
	refused := s.refusals(ctx, g, agents, members)
	var rows []groupMemberRow
	for _, a := range agents {
		if g.Scope == GroupHVCluster && a.HVClusterWaits() && strings.EqualFold(a.HVCluster(), g.Options.HVCluster) && !slices.Contains(g.ExcludeIDs, a.ID) {
			rows = append(rows, groupMemberRow{Agent: a, WaitsOK: true,
				Issue: "waits for your OK: no trusted node of the cluster lists it as a node"})
			continue
		}
		if a.UserMode && !userModeJob(g.Kind) {
			if g.userModeKeeps(a) {
				row := groupMemberRow{Agent: a, Issue: userModeGroupIssue}
				if i := slices.IndexFunc(members, func(j Job) bool { return j.AgentID == a.ID }); i >= 0 {
					row.Job = &members[i]
				}
				rows = append(rows, row)
			}
			continue
		}
		if !g.Matches(a) {
			continue
		}
		row := groupMemberRow{Agent: a}
		if err := refused[a.ID]; err != nil {
			row.Kept = err.Error()
		}
		if i := slices.IndexFunc(members, func(j Job) bool { return j.AgentID == a.ID }); i >= 0 {
			row.Job = &members[i]
		} else {
			j := g.member(a.ID)
			if err := s.checkJob(ctx, &j); err != nil {
				row.Issue = err.Error()
			} else {
				row.Issue = "added within a minute"
			}
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// ---- web

// groupFromForm reads the agent choice of a job form: agent_id
// "group:<scope>", with the agents (group_agents) for the "agents" scope or
// the agents left out (group_exclude) for the others.
func groupFromForm(r *http.Request, g JobGroup) JobGroup {
	g.Scope = strings.TrimPrefix(r.FormValue("agent_id"), "group:")
	if v := r.FormValue("scope"); v != "" {
		g.Scope = v
	}
	g.AgentIDs, g.ExcludeIDs = formIDs(r, "group_agents"), formIDs(r, "group_exclude")
	if c, ok := strings.CutPrefix(r.FormValue("agent_id"), "hvcluster:"); ok {
		g.Scope, g.Options.HVCluster = GroupHVCluster, c
	}
	g.Name = r.FormValue("name")
	g.Paths, g.Excludes = lines(r.FormValue("paths")), lines(r.FormValue("excludes"))
	if g.Kind == JobVM {
		g.Paths, g.Excludes = vmFormSelection(r)
	}
	return g
}

func formIDs(r *http.Request, name string) []int64 {
	var ids []int64
	for _, v := range r.Form[name] {
		if id, err := strconv.ParseInt(v, 10, 64); err == nil && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids
}

// handleGroupCreate creates a group job from the new job form.
func (s *Server) handleGroupCreate(w http.ResponseWriter, r *http.Request, sched string) {
	k := r.FormValue("kind")
	if strings.HasPrefix(r.FormValue("agent_id"), "hvcluster:") {
		k = JobVM
	} else if k != JobFiles && k != JobImage && k != JobSystem {
		redirectErr(w, r, "/jobs/new", errors.New("a job for several agents backs up files and folders, disk images or Linux systems; choose one agent for the other kinds"))
		return
	}
	g := groupFromForm(r, JobGroup{Kind: k, TargetID: formID(r, "target_id"), Schedule: sched, Retention: retentionFromForm(r),
		Options: optionsFromForm(r, JobOptions{}, canCommands(r))})
	if err := s.confirmCommands(r, JobOptions{}, g.Options); err != nil {
		redirectErr(w, r, "/jobs/new", err)
		return
	}
	id, err := s.store.CreateJobGroup(r.Context(), g)
	if err != nil {
		redirectErr(w, r, "/jobs/new", err)
		return
	}
	s.audit(r, "group.create", "#%d %s (%s)%s", id, g.Name, g.Scope, commandsAudit(JobOptions{}, g.Options))
	if err := s.store.syncGroups(r.Context()); err != nil {
		s.log.Error("group jobs", "err", err)
	}
	redirectMsg(w, r, fmt.Sprintf("/job-groups/%d", id), "Job created.")
}

func (s *Server) groupFromPath(w http.ResponseWriter, r *http.Request) (JobGroup, bool) {
	id, err := pathID(r)
	if err != nil {
		http.NotFound(w, r)
		return JobGroup{}, false
	}
	g, err := s.store.GetJobGroup(r.Context(), id)
	if errors.Is(err, ErrNotFound) {
		http.NotFound(w, r)
		return g, false
	} else if err != nil {
		s.serverError(w, err)
		return g, false
	}
	return g, true
}

func (s *Server) handleGroup(w http.ResponseWriter, r *http.Request, user string) {
	g, ok := s.groupFromPath(w, r)
	if !ok {
		return
	}
	rows, err := s.store.groupRows(r.Context(), g)
	if err != nil {
		s.serverError(w, err)
		return
	}
	failed, ok2 := 0, 0
	for _, row := range rows {
		if row.Job == nil || row.Job.LastStatus == nil {
			continue
		}
		switch *row.Job.LastStatus {
		case "failed":
			failed++
		case "success", "warning":
			ok2++
		}
	}
	var agents []Agent
	for _, row := range rows {
		agents = append(agents, row.Agent)
	}
	warnings := clusterVMTexts(requestLanguage(r), g, checkClusterVMs(g, agents, time.Now()))
	s.render(w, r, "jobgroup", pageData{Title: g.Name, Nav: "jobs", User: user,
		Data: map[string]any{"Group": g, "Rows": rows, "Failed": failed, "OK": ok2, "ClusterVMWarnings": warnings}})
}

func (s *Server) handleGroupEditPage(w http.ResponseWriter, r *http.Request, user string) {
	g, ok := s.groupFromPath(w, r)
	if !ok {
		return
	}
	agents, err := s.store.ListAgents(r.Context())
	if err != nil {
		s.serverError(w, err)
		return
	}
	form := s.jobForm(r, g.member(0), true, nil)
	// The VSS choice applies to the Windows members of a files job.
	form.Windows = g.Kind == JobFiles && g.Scope != GroupLinux && g.Scope != GroupMacOS
	s.render(w, r, "jobgroupedit", pageData{Title: g.Name, Nav: "jobs", User: user,
		Data: map[string]any{"Group": g, "Agents": agents, "Form": form,
			"ClusterGuests": clusterGuests(g, agents)}})
}

// clusterGuests are the VMs offered on the edit page of a cluster job: the
// clustered VMs of its cluster, and the chosen ones no node reports now
// (so saving keeps them).
func clusterGuests(g JobGroup, agents []Agent) []pve.Guest {
	if g.Kind != JobVM {
		return nil
	}
	var gs []pve.Guest
	for _, c := range hvClusters(agents) {
		if strings.EqualFold(c.Name, g.Options.HVCluster) {
			gs = c.Guests
		}
	}
	for _, p := range g.Paths {
		n, err := strconv.Atoi(p)
		if err != nil || slices.ContainsFunc(gs, func(x pve.Guest) bool { return x.VMID == n }) {
			continue
		}
		gs = append(gs, pve.Guest{VMID: n, Name: fmt.Sprintf("VM %d", n), Node: "not in the cluster now"})
	}
	return gs
}

func (s *Server) handleGroupEdit(w http.ResponseWriter, r *http.Request, _ string) {
	old, ok := s.groupFromPath(w, r)
	if !ok {
		return
	}
	back := fmt.Sprintf("/job-groups/%d", old.ID)
	_ = r.ParseForm()
	sched, err := scheduleFromForm(r)
	if err != nil {
		redirectErr(w, r, back+"/edit", err)
		return
	}
	g := groupFromForm(r, old)
	g.Schedule, g.Retention = sched, retentionFromForm(r)
	g.Options = optionsFromForm(r, old.Options, canCommands(r))
	if err := s.confirmJobEdit(r, old.Options, g.Options, old.Retention, g.Retention); err != nil {
		redirectErr(w, r, back+"/edit", err)
		return
	}
	if err := g.check(); err != nil {
		redirectErr(w, r, back+"/edit", err)
		return
	}
	if err := s.store.checkGroupSchedule(r.Context(), &g); err != nil {
		redirectErr(w, r, back+"/edit", err)
		return
	}
	// With four-eyes approval, an edit that stops backing up agents or
	// weakens the job (shorter retention, a schedule that runs less, fewer
	// folders, more excludes, B1) waits for a second user as a whole.
	if s.store.fourEyes(r.Context()) {
		held, reasons := weakens(old.Kind, groupProtect(old), groupProtect(g))
		drops := s.store.groupDrops(r.Context(), old, g)
		if drops {
			reasons = append(reasons, weakenReason{Format: "Agents are no longer backed up"})
		}
		narrowed := scopeNarrowed(old, g)
		if narrowed {
			reasons = append(reasons, weakenReason{Format: "New agents are no longer backed up by themselves"})
		}
		if len(held) > 0 || drops || narrowed {
			// Not a reason to wait by itself, but the approver must know that
			// the edit also changes what runs on the agents.
			if commandsChanged(old.Options, g.Options) {
				reasons = append(reasons, weakenReason{Format: "Commands that run on the agents or the checks of the boot test are changed too"})
			}
			if s.needsApproval(w, r, back, "group.update", old.ID, old.Name, groupUpdate{Group: g, Before: groupFingerprint(old), Reasons: reasons}) {
				return
			}
		}
	}
	if err := s.store.UpdateJobGroup(r.Context(), g); err != nil {
		redirectErr(w, r, back+"/edit", err)
		return
	}
	s.audit(r, "group.update", "#%d %s (%s)%s", g.ID, g.Name, g.Scope, commandsAudit(old.Options, g.Options))
	if err := s.store.syncGroups(r.Context()); err != nil {
		s.log.Error("group jobs", "err", err)
	}
	l := requestLanguage(r)
	if kept, err := s.store.refusalText(r.Context(), l, g); err != nil {
		s.log.Error("group jobs", "err", err)
	} else if kept != "" {
		redirectErr(w, r, back, errors.New(l.T("The job was saved, but these agents cannot take the change and keep their old settings: %s", kept)))
		return
	}
	redirectMsg(w, r, back, "Job saved.")
}

// groupDrops reports whether the new settings leave out an agent that the
// group backs up now.
func (s *Store) groupDrops(ctx context.Context, old, cur JobGroup) bool {
	agents, err := s.ListAgents(ctx)
	if err != nil {
		return true
	}
	for _, a := range agents {
		if old.Matches(a) && !cur.Matches(a) {
			return true
		}
	}
	return false
}

func (s *Server) handleGroupRun(w http.ResponseWriter, r *http.Request, _ string) {
	g, ok := s.groupFromPath(w, r)
	if !ok {
		return
	}
	back := fmt.Sprintf("/job-groups/%d", g.ID)
	members, err := s.store.groupMembers(r.Context(), g.ID)
	if err != nil {
		redirectErr(w, r, back, err)
		return
	}
	n := 0
	for _, m := range members {
		if _, err := s.store.QueueBackup(r.Context(), m.ID, "manual"); err == nil {
			n++
		}
	}
	s.audit(r, "group.run", "job for several agents %d (%s): %d backups queued", g.ID, g.Name, n) // L-7
	redirectMsg(w, r, back, fmt.Sprintf("Backups queued for %d agents.", n))
}

func (s *Server) handleGroupEnable(enabled bool) func(http.ResponseWriter, *http.Request, string) {
	return func(w http.ResponseWriter, r *http.Request, _ string) {
		g, ok := s.groupFromPath(w, r)
		if !ok {
			return
		}
		back := fmt.Sprintf("/job-groups/%d", g.ID)
		if !enabled && s.needsApproval(w, r, back, "group.disable", g.ID, g.Name, nil) {
			return
		}
		if err := s.store.SetJobGroupEnabled(r.Context(), g.ID, enabled); err != nil {
			redirectErr(w, r, back, err)
			return
		}
		s.audit(r, map[bool]string{true: "group.enable", false: "group.disable"}[enabled], "group job %d %s", g.ID, g.Name)
		redirectMsg(w, r, back, map[bool]string{true: "Job enabled.", false: "Job disabled."}[enabled])
	}
}

func (s *Server) handleGroupDelete(w http.ResponseWriter, r *http.Request, _ string) {
	g, ok := s.groupFromPath(w, r)
	if !ok {
		return
	}
	if s.needsApproval(w, r, fmt.Sprintf("/job-groups/%d", g.ID), "group.delete", g.ID, g.Name, nil) {
		return
	}
	if err := s.store.DeleteJobGroup(r.Context(), g.ID); err != nil {
		redirectErr(w, r, "/jobs", err)
		return
	}
	s.audit(r, "group.delete", "group job %d %s", g.ID, g.Name)
	redirectMsg(w, r, "/jobs", "Job deleted. Existing backups remain on the storage target.")
}

// memberOfGroup sends edits and deletion of a member job to its group.
func (s *Server) memberOfGroup(w http.ResponseWriter, r *http.Request, j Job) bool {
	if j.GroupID == nil {
		return false
	}
	redirectErr(w, r, fmt.Sprintf("/job-groups/%d", *j.GroupID), fmt.Errorf("%s is part of the job for several agents %q: change or delete it here", j.Hostname, deref(j.GroupName)))
	return true
}

// sameJSON compares two values as stored (nil and empty lists alike).
func sameJSON(a, b any) bool {
	x, err1 := json.Marshal(a)
	y, err2 := json.Marshal(b)
	return err1 == nil && err2 == nil && string(x) == string(y)
}

// groupScopeTitle names the agents a group backs up (English, translated
// by the templates).
func groupScopeTitle(scope string) string {
	switch scope {
	case GroupHVCluster:
		return "All nodes of the Hyper-V cluster"
	case GroupAll:
		return "All agents"
	case GroupWindows:
		return "All Windows agents"
	case GroupLinux:
		return "All Linux agents"
	case GroupMacOS:
		return "All macOS agents"
	}
	return "Chosen agents"
}

// groupCounts counts the member jobs per group.
func groupCounts(jobs []Job) map[int64]int {
	n := map[int64]int{}
	for _, j := range jobs {
		if j.GroupID != nil {
			n[*j.GroupID]++
		}
	}
	return n
}

// Scopes lists the choices of agents, for the edit form.
func (JobGroup) Scopes() []string {
	return []string{GroupAll, GroupWindows, GroupLinux, GroupMacOS, GroupAgents}
}

// userModeKeeps reports whether agent a is in user mode (#161) and would
// be a member of the group with root: it gets no new member job, but one
// it has stays (0.76 L5), so that an agent that reports user mode once (a
// start by hand without sudo) and then root again keeps its job, its ID
// and its history. Its runs are refused while it lacks root.
func (g JobGroup) userModeKeeps(a Agent) bool {
	if !a.UserMode || userModeJob(g.Kind) {
		return false
	}
	asRoot := a
	asRoot.UserMode = false
	return g.Matches(asRoot)
}
