package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/repo"
)

// What happens to an agent's backups when the agent is removed.
const (
	removeKeepBackups = "keep" // everything stays on the storage
	removeKeepLast    = "last" // only the newest backup of each job stays
	removeAllBackups  = "all"  // the agent's repositories are deleted
)

// removalOpts are the choices of the remove dialog (also the payload of a
// four-eyes request).
type removalOpts struct {
	Uninstall bool   `json:"uninstall"`
	Backups   string `json:"backups"`
}

func (o removalOpts) valid() bool {
	return o.Backups == removeKeepBackups || o.Backups == removeKeepLast || o.Backups == removeAllBackups
}

// agentRepo is a repository holding backups made by an agent.
type agentRepo struct {
	TargetID   int64
	TargetName string
	TargetKind string
	URL        string
	Jobs       []string
	Backups    int
	// Others counts the restore points other agents stored in the same
	// repository (further proxies of a vCenter connection, nodes of a
	// cluster), OtherAgents names them: deleting the agent's backups deletes
	// theirs the same way (HIGH 3).
	Others      int
	OtherAgents []string
}

// Local reports whether the repository is on a disk of the agent's own
// computer, which the console cannot reach.
func (x agentRepo) Local() bool { return x.TargetKind == "local" || x.TargetKind == "usb" }

// agentRepos lists the repositories with backups of the agent (copies that
// copy jobs made on other storage are not included). VMware runs count only
// while the agent is the job's (the connection's) proxy: the parts a further
// proxy backed up, and the runs of a former connection proxy, are in the
// connection's repository with everybody else's backups (removing such an
// agent must not delete those, H-N1).
func (s *Store) agentRepos(ctx context.Context, agentID int64) ([]agentRepo, error) {
	rows, err := s.db.Query(ctx, `SELECT r.target_id, t.name, t.kind, r.repo_url,
			COALESCE(array_agg(DISTINCT COALESCE(j.name, NULLIF(r.job_name,''))) FILTER (WHERE COALESCE(j.name, NULLIF(r.job_name,'')) IS NOT NULL), '{}'),
			count(*) FILTER (WHERE r.status IN ('success','warning') AND r.snapshot_id<>'' AND NOT r.expired),
			(SELECT count(*) FROM runs o WHERE o.target_id=r.target_id AND o.repo_url=r.repo_url AND o.agent_id<>$1 AND `+otherPointSQL+`),
			(SELECT COALESCE(array_agg(DISTINCT COALESCE(NULLIF(oa.display_name,''), oa.hostname)), '{}') FROM runs o JOIN agents oa ON oa.id=o.agent_id
				WHERE o.target_id=r.target_id AND o.repo_url=r.repo_url AND o.agent_id<>$1 AND `+otherPointSQL+`)
		FROM runs r JOIN storage_targets t ON t.id=r.target_id LEFT JOIN jobs j ON j.id=r.job_id
		WHERE r.agent_id=$1 AND r.repo_url<>'' AND r.kind IN ('backup','image-backup','vm-backup','system-backup','sql-backup','sql-log')
			AND (r.vmware_host_id IS NULL OR j.agent_id = r.agent_id)
		GROUP BY r.target_id, t.name, t.kind, r.repo_url ORDER BY t.name, r.repo_url`, agentID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (agentRepo, error) {
		var x agentRepo
		err := r.Scan(&x.TargetID, &x.TargetName, &x.TargetKind, &x.URL, &x.Jobs, &x.Backups, &x.Others, &x.OtherAgents)
		sort.Strings(x.Jobs)
		sort.Strings(x.OtherAgents)
		return x, err
	})
}

// otherPointSQL selects the restore points of runs "o" (backups and copies
// that are still kept).
const otherPointSQL = `o.kind IN ('backup','image-backup','vm-backup','system-backup','sql-backup','sql-log','copy')
	AND o.status IN ('success','warning') AND o.snapshot_id<>'' AND NOT o.expired`

// softRemoveAgent keeps a removed agent as history of its backups: queued
// runs are dropped, its jobs deleted (runs keep the job's name) and it can
// no longer sign in.
func (s *Store) softRemoveAgent(ctx context.Context, id int64) ([]int64, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	// Parts of split VMware starts end as failed instead of vanishing, so
	// the start is decided (chains, copies) once the others are done (M-N3).
	rows, err := tx.Query(ctx, `UPDATE runs SET status='failed', message='The agent was removed.', finished_at=now()
		WHERE agent_id=$1 AND (status='running' OR (status='queued' AND batch IS NOT NULL)) RETURNING id`, id)
	if err != nil {
		return nil, err
	}
	ended, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return nil, err
	}
	for _, q := range []string{
		// Copy jobs of its jobs go too (also when another agent copies, #82).
		`UPDATE runs r SET job_name=j.name, job_ref=j.id FROM jobs j WHERE r.job_id=j.id AND (r.agent_id=$1 OR j.agent_id=$1
			OR j.source_job_id IN (SELECT id FROM jobs WHERE agent_id=$1))`,
		`DELETE FROM runs WHERE agent_id=$1 AND status='queued'`,
		`UPDATE vmware_hosts SET proxy_agent_id=NULL WHERE proxy_agent_id=$1`,
		// Its jobs are kept with it (and those copying its backups), so that
		// Connect brings them back to a reinstalled computer (#110).
		`UPDATE agents SET removed_jobs=(SELECT jsonb_agg(jsonb_build_object('job', to_jsonb(j),
			'runs', (SELECT coalesce(jsonb_agg(r.id), '[]'::jsonb) FROM runs r WHERE r.job_id=j.id)) ORDER BY j.id)
			FROM jobs j WHERE j.agent_id=$1 OR j.source_job_id IN (SELECT id FROM jobs WHERE agent_id=$1)) WHERE id=$1`,
		`DELETE FROM jobs WHERE agent_id=$1`,
		`DELETE FROM agent_removals WHERE agent_id=$1`,
		`UPDATE agents SET removed_at=now() WHERE id=$1`,
	} {
		if _, err := tx.Exec(ctx, q, id); err != nil {
			return nil, err
		}
	}
	return ended, tx.Commit(ctx)
}

// hasCopyPoints tells whether the agent made copies (copy jobs) that are
// still restore points: removing it must not take them out of the console,
// as the copies on the other storage are kept.
func (s *Store) hasCopyPoints(ctx context.Context, agentID int64) bool {
	var ok bool
	err := s.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM runs WHERE agent_id=$1 AND kind='copy'
		AND status IN ('success','warning') AND snapshot_id<>'' AND NOT expired)`, agentID).Scan(&ok)
	return ok || err != nil // not known: keep the agent and its backups
}

// hasConnectionParts tells whether the agent backed up parts of a split
// VMware start for a connection it is not (or no longer) the proxy of.
func (s *Store) hasConnectionParts(ctx context.Context, agentID int64) bool {
	var ok bool
	err := s.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM runs r LEFT JOIN jobs j ON j.id=r.job_id
		WHERE r.agent_id=$1 AND r.vmware_host_id IS NOT NULL AND r.snapshot_id<>''
		AND (j.agent_id IS NULL OR j.agent_id<>r.agent_id))`, agentID).Scan(&ok)
	return ok || err != nil // not known: keep the agent and its backups
}

// expireRepository marks every restore point of a deleted repository, of
// whichever agent (the parts of further VMware proxies too).
func (s *Store) expireRepository(ctx context.Context, targetID int64, url string) {
	_, _ = s.db.Exec(ctx, `UPDATE runs SET expired=true WHERE target_id=$1 AND repo_url=$2 AND NOT expired
		AND snapshot_id<>'' AND kind IN ('backup','image-backup','vm-backup','system-backup','sql-backup','sql-log','copy')`, targetID, url)
}

// removedAgent is a removed agent kept for its backups.
type removedAgent struct {
	Agent
	Backups int
	// Successor is the current agent with the same name, which can take
	// over the backups (0 if none).
	Successor int64
	// Jobs is how many of its jobs Connect brings back (#110).
	Jobs int
	// SuccessorEnrolledAs is the host name the successor enrolled with when
	// it reports this name only since (S25): Connect then warns.
	SuccessorEnrolledAs string
}

// listRemovedAgents lists the removed agents kept for their backups.
func (s *Store) listRemovedAgents(ctx context.Context) ([]removedAgent, error) {
	rows, err := s.db.Query(ctx, `SELECT `+agentCols+`,
			(SELECT count(*) FROM runs r WHERE r.agent_id=agents.id AND r.status IN ('success','warning') AND r.snapshot_id<>'' AND NOT r.expired),
			COALESCE((SELECT n.id FROM agents n WHERE n.removed_at IS NULL AND lower(n.hostname)=lower(agents.hostname) ORDER BY n.enrolled_at DESC LIMIT 1), 0),
			COALESCE((SELECT n.enroll_hostname FROM agents n WHERE n.removed_at IS NULL AND lower(n.hostname)=lower(agents.hostname) ORDER BY n.enrolled_at DESC LIMIT 1), ''),
			COALESCE(jsonb_array_length(removed_jobs), 0)
		FROM agents WHERE removed_at IS NOT NULL ORDER BY hostname, removed_at DESC`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (removedAgent, error) {
		var x removedAgent
		var enrolledAs string
		a, err := scanAgent(r, &x.Backups, &x.Successor, &enrolledAs, &x.Jobs)
		x.Agent = a
		if !a.ownRepo() {
			x.Successor = 0
		}
		if x.Successor != 0 && enrolledAs != "" && !strings.EqualFold(enrolledAs, a.Hostname) {
			x.SuccessorEnrolledAs = enrolledAs
		}
		return x, err
	})
}

// ownRepo reports whether the agent's repository folder is an agent's
// (backups found on storage can also be of a VMware connection or a
// Microsoft 365 tenant or a Hyper-V cluster, which no agent continues).
func (a Agent) ownRepo() bool {
	return !strings.HasPrefix(a.RepoDir, "esxi-") && !strings.HasPrefix(a.RepoDir, "m365-") && !strings.HasPrefix(a.RepoDir, "hvcluster-")
}

// agentAny returns an agent, also a removed one.
func (s *Store) agentAny(ctx context.Context, id int64) (Agent, error) {
	a, err := scanAgent(s.db.QueryRow(ctx, `SELECT `+agentCols+` FROM agents WHERE id=$1`, id))
	return a, notFound(err)
}

// adoptBackups gives the backups of a removed agent to a current agent: its
// history moves over. A current agent without backups of its own (just
// reinstalled) also takes over the removed agent's repositories, so its jobs
// continue there, deduplicated against the old backups; one with backups
// keeps its repositories (moved reports which).
func (s *Store) adoptBackups(ctx context.Context, agentID, removedID int64, restored *adoptedJobs) (moved bool, err error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	var dir string
	if err := tx.QueryRow(ctx, `SELECT repo_dir FROM agents WHERE id=$1 AND removed_at IS NOT NULL`, removedID).Scan(&dir); err != nil {
		return false, notFound(err)
	}
	var own bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM agents WHERE id=$1 AND removed_at IS NULL),
		EXISTS(SELECT 1 FROM runs WHERE agent_id=$1 AND snapshot_id<>'')`, agentID).Scan(&moved, &own); err != nil {
		return false, err
	}
	if !moved {
		return false, ErrNotFound
	}
	moved = !own
	if moved {
		// Repository folders are unique: the removed agent gives its folder up first.
		if _, err := tx.Exec(ctx, `UPDATE agents SET repo_dir=repo_dir || '.adopted-' || id WHERE id=$1`, removedID); err != nil {
			return false, err
		}
		if _, err := tx.Exec(ctx, `UPDATE agents SET repo_dir=$2 WHERE id=$1`, agentID, dir); err != nil {
			return false, err
		}
	}
	// Backups that were still to be deleted stay (cleanupRepo looks).
	if _, err := tx.Exec(ctx, `DELETE FROM repo_cleanups c USING runs r WHERE r.agent_id=$1 AND r.target_id=c.target_id AND r.repo_url=c.repo_url`, removedID); err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `UPDATE runs SET agent_id=$1 WHERE agent_id=$2`, agentID, removedID); err != nil {
		return false, err
	}
	if err := restoreRemovedJobs(ctx, tx, agentID, removedID, restored); err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM agents WHERE id=$1`, removedID); err != nil {
		return false, err
	}
	return moved, tx.Commit(ctx)
}

// adoptedJobs are the jobs of a removed agent that Connect brought back
// (#110), by name, and those it could not.
type adoptedJobs struct {
	Restored []Job
	Skipped  []string
	// Doubled: the agent has a job of the same group or template already,
	// with runs of its own (C7).
	Doubled []string
}

// removedJob is one saved job of a removed agent.
type removedJob struct {
	Job  json.RawMessage `json:"job"`
	Runs []int64         `json:"runs"`
}

// restoreRemovedJobs brings the jobs saved when the agent was removed back
// with their IDs (so their backups, chains and retention continue), as jobs
// of the agent that takes over; copy jobs of another agent keep it. Their
// runs are linked to them again. A job that cannot come back (its storage
// or source job was deleted since) is skipped.
func restoreRemovedJobs(ctx context.Context, tx pgx.Tx, agentID, removedID int64, out *adoptedJobs) error {
	var raw []byte
	if err := tx.QueryRow(ctx, `SELECT removed_jobs FROM agents WHERE id=$1`, removedID).Scan(&raw); err != nil || len(raw) == 0 {
		return err
	}
	var saved []removedJob
	if err := json.Unmarshal(raw, &saved); err != nil {
		return nil // nothing usable saved
	}
	type head struct {
		ID         int64  `json:"id"`
		Name       string `json:"name"`
		AgentID    int64  `json:"agent_id"`
		SourceID   *int64 `json:"source_job_id"`
		GroupID    *int64 `json:"group_id"`
		TemplateID *int64 `json:"template_id"`
	}
	done := map[int64]bool{}
	// Jobs first, then the copy jobs of jobs already back (a copy of a copy
	// after its source).
	for pass := 0; pass < 4 && len(done) < len(saved); pass++ {
		for _, sj := range saved {
			var h head
			if json.Unmarshal(sj.Job, &h) != nil || h.ID == 0 || done[h.ID] {
				continue
			}
			if h.SourceID != nil && !done[*h.SourceID] && pass < 3 {
				var exists bool
				_ = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM jobs WHERE id=$1)`, *h.SourceID).Scan(&exists)
				if !exists {
					continue
				}
			}
			done[h.ID] = true
			owner := h.AgentID
			if owner == removedID {
				owner = agentID
			}
			if _, err := tx.Exec(ctx, `SAVEPOINT restore_job`); err != nil {
				return err
			}
			if h.GroupID != nil || h.TemplateID != nil {
				// The agent enrolled again and got the job of its group (or one
				// from the template) anew: that one makes way while it never ran.
				const same = `agent_id=$1 AND id<>$2 AND (group_id=$3 OR template_id=$4)`
				if _, err := deleteUnusedJobs(ctx, tx, same, owner, h.ID, h.GroupID, h.TemplateID); err != nil {
					return err
				}
				var doubled bool
				if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM jobs WHERE `+same+`)`, owner, h.ID, h.GroupID, h.TemplateID).Scan(&doubled); err != nil {
					return err
				}
				if doubled {
					out.Doubled = append(out.Doubled, h.Name)
					continue
				}
			}
			_, err := tx.Exec(ctx, `INSERT INTO jobs SELECT * FROM jsonb_populate_record(NULL::jobs, $1::jsonb)`, string(sj.Job))
			if err == nil {
				// From now on: a schedule missed while the agent was removed
				// does not start the job at once.
				_, err = tx.Exec(ctx, `UPDATE jobs SET agent_id=$2, last_scheduled_at=now() WHERE id=$1
					AND EXISTS (SELECT 1 FROM agents WHERE id=$2 AND removed_at IS NULL)`, h.ID, owner)
			}
			if err == nil {
				_, err = tx.Exec(ctx, `DELETE FROM jobs WHERE id=$1 AND NOT EXISTS (SELECT 1 FROM agents a WHERE a.id=jobs.agent_id AND a.removed_at IS NULL)`, h.ID) // its agent is gone
			}
			if err == nil {
				_, err = tx.Exec(ctx, `UPDATE runs SET job_id=$1 WHERE id = ANY($2) AND job_id IS NULL AND EXISTS (SELECT 1 FROM jobs WHERE id=$1)`, h.ID, sj.Runs)
			}
			if err != nil {
				if _, rerr := tx.Exec(ctx, `ROLLBACK TO SAVEPOINT restore_job`); rerr != nil {
					return rerr
				}
				out.Skipped = append(out.Skipped, h.Name)
				continue
			}
			if _, err := tx.Exec(ctx, `RELEASE SAVEPOINT restore_job`); err != nil {
				return err
			}
			var gone bool
			_ = tx.QueryRow(ctx, `SELECT NOT EXISTS(SELECT 1 FROM jobs WHERE id=$1)`, h.ID).Scan(&gone)
			if gone {
				out.Skipped = append(out.Skipped, h.Name)
				continue
			}
			out.Restored = append(out.Restored, Job{ID: h.ID, Name: h.Name})
		}
	}
	return nil
}

func (s *Store) setAgentRemoval(ctx context.Context, agentID, runID int64, backups, by string) error {
	_, err := s.db.Exec(ctx, `INSERT INTO agent_removals(agent_id, run_id, backups, requested_by) VALUES($1,$2,$3,$4)
		ON CONFLICT (agent_id) DO UPDATE SET run_id=$2, backups=$3, requested_by=$4, requested_at=now()`, agentID, runID, backups, by)
	return err
}

// agentRemoval is the pending removal of an agent, if any.
func (s *Store) agentRemoval(ctx context.Context, agentID int64) (runID int64, backups, by string, ok bool) {
	err := s.db.QueryRow(ctx, `SELECT run_id, backups, requested_by FROM agent_removals WHERE agent_id=$1`, agentID).Scan(&runID, &backups, &by)
	return runID, backups, by, err == nil
}

func (s *Store) clearAgentRemoval(ctx context.Context, agentID int64) {
	_, _ = s.db.Exec(ctx, `DELETE FROM agent_removals WHERE agent_id=$1`, agentID)
}

func (s *Store) queueAgentUninstall(ctx context.Context, agentID int64) (int64, error) {
	id, err := s.insertRunOnce(ctx, fmt.Sprintf("agent-uninstall:%d", agentID), `INSERT INTO runs(agent_id, kind, trigger, repo_url, notified)
		SELECT $1,'agent-uninstall','manual','',true
		WHERE NOT EXISTS (SELECT 1 FROM runs WHERE agent_id=$1 AND kind='agent-uninstall' AND status IN ('queued','running'))
		RETURNING id`, agentID)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, errors.New("the agent is already uninstalling")
	}
	return id, err
}

// canUninstall reports whether the agent can remove itself: online, not a
// recovery system, and a version that knows the command.
func canUninstall(a Agent) bool {
	v, ok := parseVersion(a.Version)
	// An agent without root (user mode, #161) cannot remove its package.
	return ok && a.RemovedAt == nil && a.Online() && !a.Recovery && !a.UserMode && !versionLess(v, [3]int{0, 42, 7})
}

// handleAgentAdopt serves POST /agents/{id}/adopt: the agent of a
// reinstalled computer takes over the backups of the removed agent with
// the same name.
func (s *Server) handleAgentAdopt(w http.ResponseWriter, r *http.Request, user string) {
	id, _ := pathID(r)
	a, err := s.store.GetAgent(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	old, err := s.store.agentAny(r.Context(), formID(r, "removed"))
	l := requestLanguage(r)
	if err != nil || old.RemovedAt == nil || !strings.EqualFold(old.Hostname, a.Hostname) || !old.ownRepo() {
		redirectErr(w, r, "/agents", errors.New(l.T("These backups cannot be connected to this agent.")))
		return
	}
	var jobs adoptedJobs
	moved, err := s.store.adoptBackups(r.Context(), a.ID, old.ID, &jobs)
	if err != nil {
		redirectErr(w, r, "/agents", err)
		return
	}
	var names []string
	for _, j := range jobs.Restored {
		names = append(names, j.Name)
	}
	renamed := ""
	if a.Renamed() {
		renamed = fmt.Sprintf(" (it enrolled as %s)", a.EnrollHostname)
	}
	s.audit(r, "agent.adopt", "%s (agent %d)%s took over the backups of removed agent %d; jobs back: %s; not back: %s", a.Hostname, a.ID, renamed, old.ID, strings.Join(names, ", "), strings.Join(append(jobs.Skipped, jobs.Doubled...), ", "))
	msg := l.T("The backups of the removed agent %s are connected: they appear under it, and its jobs continue in the same repositories.", a.Hostname)
	if !moved {
		msg = l.T("The backups of the removed agent %s are connected: they appear under it. Its jobs keep their own repositories, as it already has backups.", a.Hostname)
	}
	if len(names) > 0 {
		msg += " " + l.T("Its jobs are back on this agent: %s.", listValue(names))
	}
	if len(jobs.Skipped) > 0 {
		msg += " " + l.T("Not brought back (their storage or source job was deleted since): %s.", listValue(jobs.Skipped))
	}
	if len(jobs.Doubled) > 0 {
		msg += " " + l.T("Not brought back, because this agent already has the same job with backups of its own: %s. The older backups can still be restored.", listValue(jobs.Doubled))
	}
	// Jobs that depend on this computer: a disk image job whose disk the new
	// agent does not have (#113) waits for a choice.
	for _, rj := range jobs.Restored {
		j, err := s.store.GetJob(r.Context(), rj.ID)
		if err != nil {
			continue
		}
		if v := s.jobDiskOf(r.Context(), j); v != nil && v.Problem != "" {
			msg += " " + l.T("Check the disk of %s: %s", j.Name, v.Problem)
		}
	}
	redirectMsg(w, r, "/agents", msg)
}

// agentRemoveData is the remove dialog.
type agentRemoveData struct {
	Agent        Agent
	Repos        []agentRepo
	CanUninstall bool
	Pending      bool
	ProxyJobs    []string
	// FurtherProxyOf are the vCenter connections this agent is a further
	// proxy of: its parts stay in their repositories.
	FurtherProxyOf []string
	Immutable      []string
	// SharedWith are the other agents with restore points in its repositories:
	// deleting its backups deletes theirs the same way (HIGH 3).
	SharedWith []string
	// CopyJobs are the copy jobs deleted with the agent although another
	// agent copies for them or they copy another agent's backups (#82).
	CopyJobs []string
}

func (s *Server) handleAgentRemovePage(w http.ResponseWriter, r *http.Request, user string) {
	id, _ := pathID(r)
	a, err := s.store.agentAny(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	repos, err := s.store.agentRepos(r.Context(), id)
	if err != nil {
		s.serverError(w, err)
		return
	}
	d := agentRemoveData{Agent: a, Repos: repos, CanUninstall: canUninstall(a)}
	_, _, _, d.Pending = s.store.agentRemoval(r.Context(), id)
	if jobs, err := s.store.ListJobs(r.Context()); err == nil {
		agentOf := map[int64]int64{}
		for _, j := range jobs {
			agentOf[j.ID] = j.AgentID
		}
		for _, j := range jobs {
			if j.AgentID == id && (j.Kind == JobVM || j.Kind == JobM365 || j.Kind == JobNAS) {
				d.ProxyJobs = append(d.ProxyJobs, j.Name)
			}
			if j.Kind == JobCopy && j.SourceJobID != nil && (j.AgentID == id) != (agentOf[*j.SourceJobID] == id) {
				d.CopyJobs = append(d.CopyJobs, j.Name)
			}
		}
	}
	if hosts, err := s.store.ListVMwareHosts(r.Context()); err == nil {
		for _, h := range hosts {
			if slices.Contains(h.ExtraProxies, id) {
				d.FurtherProxyOf = append(d.FurtherProxyOf, h.Name)
			}
		}
	}
	for _, x := range repos {
		for _, n := range x.OtherAgents {
			if !slices.Contains(d.SharedWith, n) {
				d.SharedWith = append(d.SharedWith, n)
			}
		}
	}
	sort.Strings(d.SharedWith)
	seen := map[int64]bool{}
	for _, x := range repos {
		if seen[x.TargetID] {
			continue
		}
		seen[x.TargetID] = true
		if t, err := s.store.GetTarget(r.Context(), x.TargetID); err == nil && (t.Kind == "hardened" || t.S3LockDays > 0) {
			d.Immutable = append(d.Immutable, t.Name)
		}
	}
	s.render(w, r, "agent_remove", pageData{Title: "Remove agent", Nav: "agents", User: user, Data: d})
}

// handleAgentDelete serves POST /agents/{id}/delete with the choices of the
// remove dialog: uninstall the agent from its computer, and what happens
// to its backups.
func (s *Server) handleAgentDelete(w http.ResponseWriter, r *http.Request, user string) {
	id, _ := pathID(r)
	a, err := s.store.agentAny(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	back := fmt.Sprintf("/agents/remove/%d", id)
	o := removalOpts{Uninstall: r.FormValue("uninstall") == "on", Backups: r.FormValue("backups")}
	if o.Backups == "" {
		o.Backups = removeKeepBackups
	}
	l := requestLanguage(r)
	if !o.valid() || (a.RemovedAt != nil && o.Backups == removeKeepBackups) {
		redirectErr(w, r, back, errors.New(l.T("Choose what happens to the backups.")))
		return
	}
	if o.Backups != removeKeepBackups && !currentUser(r).Can(string(PermStorage)) {
		redirectErr(w, r, back, errors.New(l.T("Deleting an agent's backups needs the right to manage storage targets (administrators).")))
		return
	}
	if o.Backups != removeKeepBackups && !strings.EqualFold(strings.TrimSpace(r.FormValue("confirm")), a.Hostname) {
		redirectErr(w, r, back, errors.New(l.T("Type the name of the computer, %s, to delete its backups.", a.Hostname)))
		return
	}
	if o.Backups != removeKeepBackups {
		if err := s.removalBlocked(r.Context(), a.ID); err != nil {
			redirectErr(w, r, back, errors.New(l.T(err.Error())))
			return
		}
		if err := s.confirmIdentity(r); err != nil {
			redirectErr(w, r, back, errors.New(l.T(err.Error())))
			return
		}
	}
	if s.needsApproval(w, r, "/agents", "agent.delete", id, a.Hostname, o) {
		return
	}
	msg, err := s.startAgentRemoval(r.Context(), a, o, user, s.guard.ClientIP(r))
	if err != nil {
		redirectErr(w, r, "/agents", err)
		return
	}
	redirectMsg(w, r, "/agents", l.T(msg))
}

// startAgentRemoval removes an agent now, or first lets it uninstall
// itself (it is removed when it reports). It returns the message for the
// user (an English catalog key).
func (s *Server) startAgentRemoval(ctx context.Context, a Agent, o removalOpts, by, remote string) (string, error) {
	// Checked here too for an approval carried out later, and before the
	// agent uninstalls itself (U4).
	if o.Backups != removeKeepBackups {
		if err := s.removalBlocked(ctx, a.ID); err != nil {
			return "", err
		}
	}
	if o.Uninstall && canUninstall(a) {
		rid, err := s.store.queueAgentUninstall(ctx, a.ID)
		if err != nil {
			return "", err
		}
		if err := s.store.setAgentRemoval(ctx, a.ID, rid, o.Backups, by); err != nil {
			return "", err
		}
		s.appendAudit(ctx, by, "agent.uninstall", fmt.Sprintf("%s (agent %d), backups: %s", a.Hostname, a.ID, o.Backups), remote)
		return "The agent uninstalls itself from the computer and is then removed here.", nil
	}
	if err := s.completeAgentRemoval(ctx, a, o.Backups, by, remote); err != nil {
		return "", err
	}
	switch {
	case o.Backups != removeKeepBackups:
		return "Agent removed. Its backups are being deleted on the storage; the audit log shows the result.", nil
	case o.Uninstall:
		return "Agent removed. It was not online, so it is still installed on the computer: uninstall it there.", nil
	}
	return "Agent removed. Its backups stay in Activity and can be restored to another agent.", nil
}

// completeAgentRemoval removes the agent and starts the clean-up of its
// backups in the background. An agent whose backups are kept (all or the
// newest) stays as history: its backups remain in Activity, can be
// restored to other agents and connected to a reinstalled computer. Its
// jobs are deleted and it can no longer sign in.
func (s *Server) completeAgentRemoval(ctx context.Context, a Agent, backups, by, remote string) error {
	repos, err := s.store.agentRepos(ctx, a.ID)
	if err != nil {
		return err
	}
	if backups != removeKeepBackups {
		// After an uninstall things may have changed since the request: the
		// agent goes, its backups stay (U4).
		if err := s.removalBlocked(ctx, a.ID); err != nil {
			s.appendAudit(ctx, by, "agent.backups", fmt.Sprintf("%s (agent %d): backups kept: %v", a.Hostname, a.ID, err), remote)
			backups = removeKeepBackups
		}
	}
	// The parts a further VMware proxy backed up belong to the connection
	// and stay restorable: such an agent is always kept as history (runs
	// go with the agent row).
	// Copies it made for copy jobs are kept too, also when it copied for
	// another agent's job (#82): it stays as their history as well.
	if (backups == removeAllBackups || len(repos) == 0) && !s.store.hasConnectionParts(ctx, a.ID) && !s.store.hasCopyPoints(ctx, a.ID) {
		err = s.store.DeleteAgent(ctx, a.ID)
	} else {
		var ended []int64
		ended, err = s.store.softRemoveAgent(ctx, a.ID)
		for _, id := range ended {
			s.chainAfterRun(ctx, id)
		}
	}
	if err != nil {
		return err
	}
	s.appendAudit(ctx, by, "agent.delete", fmt.Sprintf("%s (agent %d), backups: %s", a.Hostname, a.ID, backups), remote)
	if backups == removeKeepBackups || len(repos) == 0 {
		return nil
	}
	var pending []repoCleanup
	for _, x := range repos {
		c := repoCleanup{Repo: x, Agent: a.Hostname, Backups: backups, By: by}
		if err := s.store.db.QueryRow(ctx, `INSERT INTO repo_cleanups(agent, target_id, repo_url, backups, requested_by) VALUES($1,$2,$3,$4,$5) RETURNING id`,
			c.Agent, x.TargetID, x.URL, backups, by).Scan(&c.ID); err != nil { // only a restart would lose it
			s.log.Error("note the backups to delete", "agent", a.Hostname, "repo", x.URL, "err", err)
		}
		pending = append(pending, c)
	}
	s.cleanupRepos(pending, remote)
	return nil
}

// repoCleanup is a repository in which the console deletes the backups of a
// removed agent (table repo_cleanups).
type repoCleanup struct {
	ID      int64
	Repo    agentRepo
	Agent   string
	Backups string // removeKeepLast or removeAllBackups
	By      string
	// Since is when a clean-up that goes on after a restart was asked for
	// (zero: just now).
	Since time.Time
}

// cleanupResumeAfter is how long after its start the console goes on with
// clean-ups: the network and the agents (whose clocks matter) are there by
// then. cleanupResumeWait is how long it waits for the repository: the lock
// of the console that stopped counts for half an hour. Variables for tests.
var (
	cleanupResumeAfter = 2 * time.Minute
	cleanupResumeWait  = 45 * time.Minute
)

// cleanupWanted tells whether the clean-up is still to be done: Connect
// (adoptBackups) takes its entry away.
func (s *Store) cleanupWanted(ctx context.Context, id int64) error {
	if id == 0 { // it could not be noted
		return nil
	}
	var ok bool
	if err := s.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM repo_cleanups WHERE id=$1)`, id).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return errors.New("the backups were connected to another agent meanwhile")
	}
	return nil
}

// usedSince tells whether a current agent works in the repository again:
// then nothing in it is deleted because of what was asked for before.
func (s *Store) usedSince(ctx context.Context, x agentRepo, since time.Time) error {
	var used bool
	if err := s.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM runs r JOIN agents a ON a.id=r.agent_id WHERE r.target_id=$1 AND r.repo_url=$2
		AND r.queued_at > $3 AND a.removed_at IS NULL)`, x.TargetID, x.URL, since).Scan(&used); err != nil {
		return err
	}
	if used {
		return errors.New("the repository is in use again since the console restarted")
	}
	return nil
}

// ResumeCleanups goes on deleting the backups of removed agents where the
// console stopped in the middle of it.
func (s *Server) ResumeCleanups(ctx context.Context) {
	rows, err := s.store.db.Query(ctx, `SELECT c.id, c.agent, c.backups, c.requested_by, c.target_id, t.name, t.kind, c.repo_url, c.created_at
		FROM repo_cleanups c JOIN storage_targets t ON t.id=c.target_id ORDER BY c.id`)
	var list []repoCleanup
	if err == nil {
		list, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (repoCleanup, error) {
			var c repoCleanup
			err := r.Scan(&c.ID, &c.Agent, &c.Backups, &c.By, &c.Repo.TargetID, &c.Repo.TargetName, &c.Repo.TargetKind, &c.Repo.URL, &c.Since)
			return c, err
		})
	}
	if err != nil {
		s.log.Error("read the backups still to delete", "err", err)
		return
	}
	if len(list) > 0 {
		s.log.Info("deleting the backups of removed agents goes on", "repositories", len(list))
		s.cleanupRepos(list, "")
	}
}

// cleanupRepos works through the repositories in the background.
func (s *Server) cleanupRepos(list []repoCleanup, remote string) {
	s.cleanups.Add(1)
	s.background.Add(1)
	go func() { // #nosec G118 -- background work that outlives the request on purpose
		defer s.cleanups.Done()
		defer s.background.Add(-1)
		cctx, cancel := context.WithTimeout(context.Background(), 12*time.Hour)
		defer cancel()
		if len(list) > 0 && !list[0].Since.IsZero() {
			time.Sleep(cleanupResumeAfter)
		}
		for _, c := range list {
			x := c.Repo
			detail, removed, gone := s.cleanupRepo(cctx, c)
			// By repository, not by agent: further proxies of a vCenter
			// connection stored their parts there too, under their own agent
			// (HIGH 3); those restore points are gone just the same.
			switch {
			case gone:
				s.store.expireRepository(cctx, x.TargetID, x.URL)
			case len(removed) > 0:
				s.store.expireTargetSnapshots(cctx, x.TargetID, x.URL, removed)
			}
			s.appendAudit(cctx, c.By, "agent.backups", fmt.Sprintf("%s, %s on %s: %s", c.Agent, x.URL, x.TargetName, detail), remote)
			s.log.Info("backups of a removed agent", "agent", c.Agent, "repo", x.URL, "result", detail)
			if !gone && s.retryCleanup(cctx, c) {
				continue
			}
			_, _ = s.store.db.Exec(cctx, `DELETE FROM repo_cleanups WHERE id=$1`, c.ID)
		}
	}()
}

// cleanupRetryEvery and cleanupGiveUp: a clean-up whose storage does not
// answer is tried again this often and for this long. Variables for tests.
var (
	cleanupRetryEvery = time.Hour
	cleanupGiveUp     = 7 * 24 * time.Hour
)

// retryCleanup keeps a clean-up that failed because its storage does not
// answer (also after a power cut that took both down) and tries it again
// later; without it, backups that are already half deleted would stay listed
// as restore points.
func (s *Server) retryCleanup(ctx context.Context, c repoCleanup) bool {
	if c.ID == 0 || s.store.cleanupWanted(ctx, c.ID) != nil || !s.storageDown(ctx, c.Repo) {
		return false
	}
	if c.Since.IsZero() {
		c.Since = time.Now()
	}
	if time.Since(c.Since) > cleanupGiveUp {
		return false
	}
	time.AfterFunc(cleanupRetryEvery, func() { s.cleanupRepos([]repoCleanup{c}, "") })
	return true
}

// storageDown tells whether the storage of a repository does not answer now.
func (s *Server) storageDown(ctx context.Context, x agentRepo) bool {
	t, err := s.store.GetTarget(ctx, x.TargetID)
	if err != nil || x.Local() || t.SFTPKey != "" || t.AgentsOnly {
		return false
	}
	cctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	be, err := backend.Open(cctx, x.URL, targetOptions(t))
	if err != nil {
		return true
	}
	defer be.Close()
	_, err = be.Size(cctx, "config")
	return err != nil && !errors.Is(err, backend.ErrNotFound)
}

// targetOptions are the credentials of a storage target.
func targetOptions(t Target) backend.Options {
	return backend.Options{
		SFTPPassword: t.SFTPPassword, SFTPHostKey: t.SFTPHostKey,
		S3AccessKey: t.S3AccessKey, S3SecretKey: t.S3SecretKey, S3Region: t.S3Region, S3LockDays: t.S3LockDays,
		SMBPassword: t.SMBPassword, SMBDomain: t.SMBDomain,
		HardenedKey: t.HardenedKey, HardenedFingerprint: t.HardenedFingerprint,
		AzureKey: t.AzureKey, AzureSAS: t.AzureSAS, Uploads: t.Uploads,
	}
}

// removalBlocked says why the agent's backups must not be deleted now (nil:
// they may), for each repository the console would delete in, as on the
// storage page (U4, M-N13).
func (s *Server) removalBlocked(ctx context.Context, agentID int64) error {
	repos, err := s.store.agentRepos(ctx, agentID)
	if err != nil {
		return err
	}
	for _, x := range repos {
		if t, err := s.store.GetTarget(ctx, x.TargetID); err != nil || vmDeleteRefusal(t) != "" {
			continue // the console deletes nothing there
		}
		if err := s.store.deleteBlocked(ctx, x.TargetID, x.URL); err != nil {
			return err
		}
		if err := s.store.lockedIn(ctx, x.TargetID, x.URL, nil); err != nil {
			return err
		}
	}
	return nil
}

// agentUninstalled finishes a pending removal when the agent reported its
// uninstall run.
func (s *Server) agentUninstalled(ctx context.Context, a Agent, runID int64, res api.RunResult) {
	rid, backups, by, ok := s.store.agentRemoval(ctx, a.ID)
	if !ok || rid != runID {
		return
	}
	if res.Status == api.StatusFailed {
		s.store.clearAgentRemoval(ctx, a.ID)
		s.appendAudit(ctx, by, "agent.uninstall", fmt.Sprintf("%s: uninstall failed (%s); the agent was not removed", a.Hostname, res.Message), "")
		return
	}
	if err := s.completeAgentRemoval(ctx, a, backups, by, ""); err != nil {
		s.log.Error("remove uninstalled agent", "agent", a.Hostname, "err", err)
	}
}

// cleanupRepo deletes backups of a removed agent in one repository and
// describes the outcome: the IDs of the backups deleted, or gone when the
// whole repository was deleted.
func (s *Server) cleanupRepo(ctx context.Context, c repoCleanup) (detail string, removed []string, gone bool) {
	x, mode, since := c.Repo, c.Backups, c.Since
	if x.Local() {
		return "not deleted: the storage is a disk of the agent's computer", nil, false
	}
	t, err := s.store.GetTarget(ctx, x.TargetID)
	if err != nil {
		return "not deleted: the storage target was removed", nil, false
	}
	if t.SFTPKey != "" {
		return "not deleted: the console cannot use SSH key sign-in to the storage; delete the folder there", nil, false
	}
	if t.AgentsOnly { // instead of waiting for a connection that times out (#63)
		return "not deleted: the storage is reachable by agents only; delete the folder there", nil, false
	}
	// Once more right before: an instant VM may have started since (U4).
	if err := s.store.deleteBlocked(ctx, x.TargetID, x.URL); err != nil {
		return "not deleted: " + err.Error(), nil, false
	}
	if err := s.store.lockedIn(ctx, x.TargetID, x.URL, nil); err != nil {
		return "not deleted: " + err.Error(), nil, false
	}
	if err := s.writerClockOff(ctx, x.URL); err != nil { // S29
		return "not deleted: " + err.Error(), nil, false
	}
	s.cache.drop(x.URL)
	be, err := backend.Open(ctx, x.URL, targetOptions(t))
	if err != nil {
		return "not deleted: " + err.Error(), nil, false
	}
	defer be.Close()
	// Looked at again once nobody else works in the repository: a restore
	// point may have been locked while it waited.
	wait := 2 * time.Minute
	if !since.IsZero() {
		wait = cleanupResumeWait
	}
	locked := func() error {
		if err := s.store.cleanupWanted(ctx, c.ID); err != nil {
			return err
		}
		if !since.IsZero() {
			if err := s.store.usedSince(ctx, x, since); err != nil {
				return err
			}
		}
		return s.store.lockedIn(ctx, x.TargetID, x.URL, nil)
	}
	if mode == removeAllBackups {
		detail, gone = deleteAllBackups(ctx, be, t.RecoveryKey, wait, locked)
		if gone && backend.ImmutableLocation(x.URL, t.S3LockDays) {
			// Deleting there only hides the files (#86).
			detail += "; the storage frees the space when the locks end"
		}
		return detail, nil, gone
	}
	r, err := repo.Open(ctx, be, repo.Password(t.RecoveryKey))
	if err != nil {
		return "not deleted: " + err.Error(), nil, false
	}
	// Backups of another console, found on this storage, can carry the number
	// of a job here: they are no backups of that job. All of them, or none is
	// deleted.
	foreign, err := s.store.importedSnapshots(ctx, x.TargetID, x.URL, math.MaxInt32)
	if err != nil {
		return "not deleted: " + err.Error(), nil, false
	}
	detail, removed = keepNewestBackups(ctx, r, x.URL, t.S3LockDays, foreign, s.store.tagOrigins, wait, locked, func(id string) {
		s.store.expireTargetSnapshots(ctx, x.TargetID, x.URL, []string{id})
	})
	return detail, removed, false
}

// deleteAllBackups deletes a whole repository with its exclusive lock
// (S17): not while a backup, copy, restore, check or prune still works in
// it (waiting up to wait for them). A repository the console cannot open
// because it is damaged, has no config or opens with another key nobody
// else can work in either: it is deleted without the lock, as before. Any
// other failure to open it (the storage not reachable, a timeout,
// throttling) refuses the deletion: another client may be working in it.
func deleteAllBackups(ctx context.Context, be backend.Backend, recoveryKey string, wait time.Duration, locked func() error) (detail string, gone bool) {
	var lock *repo.Lock
	r, err := repo.Open(ctx, keepOpen{be}, repo.Password(recoveryKey))
	switch {
	case err == nil:
		defer r.Close() // keepOpen: the backend stays open for the caller
		if lock, err = r.Lock(ctx, true, wait); err != nil {
			return "not deleted: " + err.Error(), false
		}
	case !unusableRepo(err) || ctx.Err() != nil:
		return "not deleted: " + err.Error(), false
	}
	if err := locked(); err != nil {
		if lock != nil {
			_ = lock.Unlock()
		}
		return "not deleted: " + err.Error(), false
	}
	return deleteRepository(ctx, be, lock)
}

// unusableRepo tells whether repo.Open failed because of the repository
// itself (no config, damaged config or key files, another key or none),
// not because of the storage.
func unusableRepo(err error) bool {
	for _, e := range []error{repo.ErrNotInitialized, repo.ErrUnreadable, repo.ErrWrongPassword, repo.ErrPasswordRequired, repo.ErrNotEncrypted} {
		if errors.Is(err, e) {
			return true
		}
	}
	return false
}

// keepOpen is a backend whose Close leaves it open, for a repository
// opened on a backend its caller still uses and closes.
type keepOpen struct{ backend.Backend }

func (keepOpen) Close() error { return nil }

// deleteRepository removes every object of a repository (immutable storage
// refuses what is still locked); gone reports that all of them went. With
// lock (the console's exclusive lock of the repository) the lock files
// stay until everything else is deleted; then lock is released and they
// go too.
func deleteRepository(ctx context.Context, be backend.Backend, lock *repo.Lock) (detail string, gone bool) {
	names, err := be.List(ctx, "")
	if err != nil {
		if lock != nil {
			_ = lock.Unlock()
		}
		return "not deleted: " + err.Error(), false
	}
	var failed int
	var first error
	remove := func(n string) {
		if err := be.Remove(ctx, n); err != nil {
			failed++
			if first == nil {
				first = err
			}
		}
	}
	var locks []string
	for _, n := range names {
		if lock != nil && strings.HasPrefix(n, "locks/") {
			locks = append(locks, n)
			continue
		}
		remove(n)
	}
	if lock != nil {
		_ = lock.Unlock() // removes the console's own lock file
		if failed == 0 {
			// Stale lock files of others; the repository is gone, so
			// nobody can lock it again.
			for _, n := range locks {
				if err := be.Remove(ctx, n); err != nil && !errors.Is(err, backend.ErrNotFound) {
					failed++
					if first == nil {
						first = err
					}
				}
			}
		} else {
			names = slices.DeleteFunc(names, func(n string) bool { return slices.Contains(locks, n) })
		}
	}
	if dr, ok := be.(backend.DirRemover); ok && failed == 0 {
		_ = dr.RemoveDirs(ctx)
	}
	if failed > 0 {
		return fmt.Sprintf("deleted %d of %d files; %d could not be deleted (immutable storage keeps them until the lock expires): %v", len(names)-failed, len(names), failed, first), false
	}
	return fmt.Sprintf("repository deleted (%d files)", len(names)), true
}

// keepNewestBackups keeps the newest backup of each job (of each part of a
// split VMware job; with the database logs it needs), frees the space of the others and returns their IDs.
// location and lockDays tell how the storage frees space (backend.FreedText);
// gone is told each backup as soon as it is removed: freeing takes long.
func keepNewestBackups(ctx context.Context, r *repo.Repository, location string, lockDays int, foreign []string, origins func(ctx context.Context, tag string) (*repo.Origins, error), wait time.Duration, locked func() error, gone func(id string)) (string, []string) {
	lock, err := r.Lock(ctx, true, wait)
	if err != nil {
		return "not deleted: " + err.Error(), nil
	}
	defer lock.Unlock()
	if err := locked(); err != nil {
		return "not deleted: " + err.Error(), nil
	}
	// The lock refreshed the index. While a file of it is damaged, prune
	// refuses and nobody knows which backups lost data: the older backups
	// stay until repair has run.
	if bad := r.DamagedIndexFiles(); len(bad) > 0 {
		return fmt.Sprintf("not deleted: the repository has %d damaged index files; the older backups are kept until repair has run", len(bad)), nil
	}
	sns, err := r.ListSnapshots(ctx)
	if err != nil {
		return "not deleted: " + err.Error(), nil
	}
	imported := make(map[string]bool, len(foreign))
	for _, id := range foreign {
		imported[id] = true
	}
	groups := map[string][]*repo.Snapshot{}
	for _, sn := range sns {
		key, part := "", ""
		for _, t := range sn.Tags {
			if strings.HasPrefix(t, "job:") {
				key = t
			}
			if strings.HasPrefix(t, "proxy:") {
				part = t // each part of a split VMware backup holds other VMs
			}
		}
		if key != "" {
			key += "|" + part
		}
		if key == "" { // made without a job (command line)
			key = sn.Hostname + "\x00" + strings.Join(sn.Paths, "\x00")
		}
		if imported[sn.ID.String()] {
			key = "imported|" + sn.Hostname + "|" + key
		}
		groups[key] = append(groups[key], sn)
	}
	var removed int
	var ids []string
	for _, g := range groups {
		// The rules of the agent's retention (0.75 review S1): a restore
		// point recovered from an interrupted backup never counts as the
		// newest one, the newest complete image of a disk with bad sectors
		// and the newest good point of a VM that kept failing stay too.
		// A backup with a false date is not the newest one either (0.83).
		var o *repo.Origins
		if i := slices.IndexFunc(g[0].Tags, func(t string) bool { return strings.HasPrefix(t, "job:") }); i >= 0 && !imported[g[0].ID.String()] {
			if o, err = origins(ctx, g[0].Tags[i]); err != nil {
				return fmt.Sprintf("stopped after %d backups: %v", removed, err), ids
			}
		}
		remove, _, _ := repo.RetentionPlanBy(g, repo.RetentionPolicy{KeepLast: 1}, o, nil)
		for _, sn := range remove {
			if err := r.RemoveSnapshot(ctx, sn.ID); err != nil {
				return fmt.Sprintf("stopped after %d backups: %v", removed, err), ids
			}
			removed++
			ids = append(ids, sn.ID.String())
			gone(sn.ID.String())
		}
	}
	if removed == 0 {
		return "nothing to delete: only the newest backups were left", nil
	}
	st, err := r.Prune(ctx, repo.PruneOptions{})
	if err != nil {
		return fmt.Sprintf("deleted %d older backups; freeing the space failed: %v", removed, err), ids
	}
	return fmt.Sprintf("kept the newest backup of each job, deleted %d older backups, %s", removed, backend.FreedText(location, lockDays, humanBytes(st.BytesFreed))), ids
}

// executeAgentDelete carries out an approved removal.
func (s *Server) executeAgentDelete(ctx context.Context, ap Approval, approver string) error {
	a, err := s.store.agentAny(ctx, ap.ObjectID) // also one removed before, for its backups
	if err != nil {
		return err
	}
	o := removalOpts{Backups: removeKeepBackups}
	if len(ap.Payload) > 0 {
		if err := json.Unmarshal(ap.Payload, &o); err != nil {
			return err
		}
	}
	if !o.valid() {
		o.Backups = removeKeepBackups
	}
	if a.RemovedAt != nil && o.Backups == removeKeepBackups {
		return errors.New("the agent was removed already")
	}
	by := ap.RequestedBy
	if approver != "" {
		by += ", approved by " + approver
	}
	_, err = s.startAgentRemoval(ctx, a, o, by, "")
	return err
}

// handleRevokeEnrollmentTokens removes every enrollment code (B9).
func (s *Server) handleRevokeEnrollmentTokens(w http.ResponseWriter, r *http.Request, _ string) {
	n, err := s.store.RevokeEnrollmentTokens(r.Context())
	if err != nil {
		s.serverError(w, err)
		return
	}
	s.audit(r, "enrollment.revoke", "%d enrollment codes revoked", n)
	redirectMsg(w, r, "/agents", "All enrollment codes were revoked.")
}

// appendAudit writes an audit entry; a failure is logged (the action it
// records has happened already), not dropped silently.
func (s *Server) appendAudit(ctx context.Context, user, action, detail, remote string) {
	if _, err := s.store.AppendAudit(ctx, user, action, detail, remote); err != nil {
		s.log.Error("audit log", "action", action, "err", err)
	}
}
