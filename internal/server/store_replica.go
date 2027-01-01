package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/pve"
)

// Replication of Proxmox VM jobs: after each backup the agent on the
// replica node (JobOptions.ReplicaAgentID) brings a stopped copy of every
// guest up to date. The replicas and the backup each holds are recorded in
// the details of the vm-replica runs.

// checkReplica validates the replication settings of a job.
func (s *Store) checkReplica(ctx context.Context, j *Job, agent Agent) error {
	o := &j.Options
	if o.ReplicaAgentID == 0 {
		o.ReplicaStorage = ""
		return nil
	}
	if j.Kind != JobVM || j.VMwareHostID != nil || agent.Platform() != "proxmox" {
		return errors.New("replication is available for Proxmox VE VM jobs")
	}
	ra, err := s.GetAgent(ctx, o.ReplicaAgentID)
	if err != nil {
		return errors.New("unknown agent for the replicas")
	}
	inv := ra.PVE()
	if inv == nil || ra.Platform() != "proxmox" {
		return fmt.Errorf("%s is not a Proxmox VE node", ra.Hostname)
	}
	// Not on an agent without root (user mode, #161).
	if err := userModeRunErr(ra, api.KindVMReplica); err != nil {
		return err
	}
	if o.ReplicaStorage != "" {
		ok := false
		for _, st := range inv.Storage {
			ok = ok || (st == o.ReplicaStorage && st != pve.InstantStorage)
		}
		if !ok {
			return fmt.Errorf("storage %q is not available on %s", o.ReplicaStorage, ra.Hostname)
		}
	}
	return nil
}

// ReplicaView is a replica on the job page.
type ReplicaView struct {
	VMID, ReplicaVMID int
	Name              string
	SnapshotID        string
	Updated           time.Time
	Error             string
	Status            string // of the replica guest: stopped, running, missing
	// AgentID is the agent of the node the replica is on.
	AgentID int64
	// Started: it was started from here since its last update.
	Started bool
	// StatusAt is when the agent reported Status.
	StatusAt *time.Time
}

// minReplicaAgent is the first agent that locks a replica while it writes it
// and says itself that a start has to wait. An older one would start the guest
// in the middle of an update: the console keeps the two apart.
var minReplicaAgent = [3]int{0, 88, 0}

// errReplicaUnsure: the replica may not hold the data of one backup, and the
// user did not say that it is to be started all the same.
var errReplicaUnsure = errors.New("tick that the replica is to be started although it does not hold the data of one backup")

type replicaDetail struct {
	VMID        int    `json:"vmid"`
	ReplicaVMID int    `json:"replica_vmid"`
	Name        string `json:"name"`
	SnapshotID  string `json:"snapshot"`
	Error       string `json:"error"`
	Created     bool   `json:"created"`
}

// replicas returns the replicas of a job as the vm-replica runs recorded
// them, oldest run first so that later results win. A failover start
// (vm-replica-start, also one that failed) forgets what the replica holds:
// its disks may have changed, so the next update compares every block.
// After a change of the replica node a guest has one on each: every agent
// has its own. A removed agent's are those of the agent its computer has now:
// one that also enrolled under that name, as an agent can report any.
func (s *Store) replicas(ctx context.Context, jobID int64) ([]ReplicaView, error) {
	rows, err := s.db.Query(ctx, `SELECT r.kind, r.status, CASE WHEN r.kind='vm-replica-start' THEN r.vm_restore ELSE r.details END,
			COALESCE(r.details->>'replica_busy', '')='true', coalesce(r.finished_at, r.queued_at),
			COALESCE((SELECT n.id FROM agents n WHERE a.removed_at IS NOT NULL AND n.removed_at IS NULL AND lower(n.hostname)=lower(a.hostname)
				AND lower(n.enroll_hostname)=lower(a.hostname)
				ORDER BY n.enrolled_at DESC LIMIT 1), a.id)
		FROM runs r JOIN agents a ON a.id=r.agent_id WHERE r.job_id=$1
		AND ((r.kind='vm-replica' AND r.status IN ('success','warning','failed') AND r.details IS NOT NULL)
		  OR (r.kind='vm-replica-start' AND r.status IN ('running','success','warning','failed') AND r.vm_restore IS NOT NULL)) ORDER BY r.id`, jobID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type place struct {
		agent int64
		vmid  int
	}
	byVM := map[place]*ReplicaView{}
	for rows.Next() {
		var kind, status string
		var b []byte
		var at time.Time
		var agent int64
		var busy bool
		if err := rows.Scan(&kind, &status, &b, &busy, &at, &agent); err != nil {
			return nil, err
		}
		if kind == api.KindVMReplicaStart {
			if busy {
				continue // refused beside an update: it changed nothing
			}
			var o api.ReplicaRun
			if json.Unmarshal(b, &o) == nil {
				for _, g := range o.Guests {
					// A start that failed before an update (with a lower number)
					// was finished says nothing about what that one wrote.
					if v := byVM[place{agent, g.VMID}]; v != nil && (status != api.StatusFailed || at.After(v.Updated)) {
						v.SnapshotID = ""
						v.Started = v.Started || status != api.StatusFailed
					}
				}
			}
			continue
		}
		var d struct {
			Replicas []replicaDetail `json:"replicas"`
		}
		if json.Unmarshal(b, &d) != nil {
			continue
		}
		for _, e := range d.Replicas {
			v := byVM[place{agent, e.VMID}]
			if v == nil {
				v = &ReplicaView{VMID: e.VMID, AgentID: agent}
				byVM[place{agent, e.VMID}] = v
			}
			v.Error = e.Error
			// A failed update names the original, not the replica (addReplica
			// looks for the replica by its name).
			if e.Error == "" || e.Created || v.Name == "" {
				v.Name = e.Name
			}
			// A failed update only repeats the number the console sent, which
			// before 0.86 could be that of a replica on another node.
			if e.ReplicaVMID != 0 && (e.Error == "" || e.Created) {
				v.ReplicaVMID = e.ReplicaVMID
			}
			if e.Error == "" {
				v.SnapshotID, v.Updated, v.Started = e.SnapshotID, at, false
			} else if e.ReplicaVMID != 0 {
				v.SnapshotID = "" // may be partly written: compare everything next time
			}
		}
	}
	var out []ReplicaView
	for _, v := range byVM {
		out = append(out, *v)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].VMID < out[j].VMID || out[i].VMID == out[j].VMID && out[i].AgentID < out[j].AgentID
	})
	return out, rows.Err()
}

// currentReplicas is one replica per guest: the one on the node of agent
// (the job's replica node), else, while that node has none yet or
// replication is off, the one updated last.
func currentReplicas(all []ReplicaView, agent int64) []ReplicaView {
	better := func(a, b ReplicaView) bool {
		if (a.ReplicaVMID != 0) != (b.ReplicaVMID != 0) {
			return a.ReplicaVMID != 0
		}
		if (a.AgentID == agent) != (b.AgentID == agent) {
			return a.AgentID == agent
		}
		return a.Updated.After(b.Updated)
	}
	var out []ReplicaView
	for _, v := range all { // by guest
		switch last := len(out) - 1; {
		case last < 0 || out[last].VMID != v.VMID:
			out = append(out, v)
		case better(v, out[last]):
			if out[last].AgentID == agent { // why the new node has none yet
				v.Error = out[last].Error
			}
			out[last] = v
		case v.AgentID == agent:
			out[last].Error = v.Error
		}
	}
	return out
}

// QueueReplica queues the replication of a successful VM backup run.
func (s *Store) QueueReplica(ctx context.Context, backup Run) (int64, error) {
	if backup.JobID == nil || backup.Kind != api.KindVMBackup || backup.SnapshotID == "" {
		return 0, nil
	}
	j, err := s.GetJob(ctx, *backup.JobID)
	if err != nil || j.Options.ReplicaAgentID == 0 || !j.Enabled {
		return 0, err
	}
	if j.RetentionHold {
		// Paused after a suspicious backup: the replica keeps the last state
		// from before it until someone has checked the machine.
		slog.Info("replication not started: the job's retention is paused after a suspicious backup", "job", j.ID)
		return 0, nil
	}
	// Not on an agent without root (user mode, #161).
	if err := s.refuseUserMode(ctx, j.Options.ReplicaAgentID, api.KindVMReplica); err != nil {
		return 0, err
	}
	var id int64
	err = s.db.QueryRow(ctx, `INSERT INTO runs(agent_id, job_id, kind, trigger, repo_url, target_id, snapshot_id)
		SELECT $1,$2,'vm-replica','after-backup',$3,$4,$5
		WHERE NOT EXISTS (SELECT 1 FROM runs WHERE job_id=$2 AND kind='vm-replica' AND status='queued')
		RETURNING id`, j.Options.ReplicaAgentID, j.ID, backup.RepoURL, backup.TargetID, backup.SnapshotID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		// One is already waiting: let it replicate the newest backup.
		_, err = s.db.Exec(ctx, `UPDATE runs SET snapshot_id=$2, repo_url=$3, target_id=$4 WHERE job_id=$1 AND kind='vm-replica' AND status='queued'`,
			j.ID, backup.SnapshotID, backup.RepoURL, backup.TargetID)
		return 0, err
	}
	return id, err
}

// QueueReplicaStart starts the replica of guest vmid (failover). confirmed: also
// one that may not hold the data of one backup.
func (s *Store) QueueReplicaStart(ctx context.Context, jobID int64, vmid int, confirmed bool) (int64, error) {
	j, err := s.GetJob(ctx, jobID)
	if err != nil {
		return 0, err
	}
	reps, err := s.replicas(ctx, jobID)
	if err != nil {
		return 0, err
	}
	reps = currentReplicas(reps, j.Options.ReplicaAgentID)
	var rep *ReplicaView
	for i := range reps {
		if reps[i].VMID == vmid && reps[i].ReplicaVMID != 0 {
			rep = &reps[i]
		}
	}
	if rep == nil {
		return 0, fmt.Errorf("guest %d has no replica", vmid)
	}
	// Where it is, also after the job got another replica node or none.
	agentID := rep.AgentID
	a, err := s.GetAgent(ctx, agentID)
	if err != nil {
		return 0, fmt.Errorf("the agent of the node with the replica of guest %d was removed; start guest %d there", vmid, rep.ReplicaVMID)
	}
	// Not on an agent without root (user mode, #161).
	if err := s.refuseUserMode(ctx, agentID, api.KindVMReplicaStart); err != nil {
		return 0, err
	}
	if rep.SnapshotID == "" && !confirmed {
		return 0, errReplicaUnsure
	}
	v, ok := parseVersion(a.Version)
	old := !ok || versionLess(v, minReplicaAgent)
	if old {
		var update int64
		err := s.db.QueryRow(ctx, `SELECT id FROM runs WHERE job_id=$1 AND agent_id=$2 AND kind='vm-replica' AND status='running' LIMIT 1`, jobID, agentID).Scan(&update)
		if err == nil {
			return 0, fmt.Errorf("the replicas of this job are being updated now (run #%d): wait until it has ended, or cancel it, then start the replica", update)
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return 0, err
		}
	}
	opts, _ := json.Marshal(api.ReplicaRun{Guests: []api.ReplicaState{{VMID: vmid, ReplicaVMID: rep.ReplicaVMID}}, Ask: true, Confirmed: confirmed, Wait: old})
	var id int64
	err = s.db.QueryRow(ctx, `INSERT INTO runs(agent_id, job_id, kind, trigger, repo_url, vm_restore) VALUES($1,$2,'vm-replica-start','manual','',$3) RETURNING id`,
		agentID, jobID, opts).Scan(&id)
	return id, err
}

// addReplica fills the replica options of a replication or failover run.
func (s *Server) addReplica(ctx context.Context, run *Run, ar *api.Run) error {
	if run.Kind == api.KindVMReplicaStart {
		var o api.ReplicaRun
		if err := json.Unmarshal(run.VMRestore, &o); err != nil {
			return err
		}
		ar.Replica = &o
		return nil
	}
	ar.SnapshotID = run.SnapshotID
	if run.JobID == nil {
		return errors.New("replication run without job")
	}
	j, err := s.store.GetJob(ctx, *run.JobID)
	if err != nil {
		return err
	}
	ar.JobID = j.ID
	reps, err := s.store.replicas(ctx, j.ID)
	if err != nil {
		return err
	}
	o := &api.ReplicaRun{Storage: j.Options.ReplicaStorage}
	own := map[int]bool{}
	for _, r := range reps {
		if r.ReplicaVMID != 0 && r.AgentID == run.AgentID {
			own[r.VMID] = true
			o.Guests = append(o.Guests, api.ReplicaState{VMID: r.VMID, ReplicaVMID: r.ReplicaVMID, SnapshotID: r.SnapshotID})
		}
	}
	// A replica of the node before that was moved here in Proxmox VE (the
	// agent looks into its configuration before it writes to it).
	if a, err := s.store.GetAgent(ctx, run.AgentID); err == nil {
		for _, r := range reps {
			if r.ReplicaVMID != 0 && !own[r.VMID] && slices.ContainsFunc(a.LocalGuests(), func(g pve.Guest) bool { return g.VMID == r.ReplicaVMID && g.Name == r.Name }) {
				own[r.VMID] = true
				o.Guests = append(o.Guests, api.ReplicaState{VMID: r.VMID, ReplicaVMID: r.ReplicaVMID})
			}
		}
	}
	ar.Replica = o
	return nil
}

// jobReplicas are the replicas of a job with the state of each replica
// guest, for the job page.
func (s *Server) jobReplicas(ctx context.Context, j Job) []ReplicaView {
	reps, err := s.store.replicas(ctx, j.ID)
	if err != nil || len(reps) == 0 {
		return nil
	}
	guests, at := map[int64][]pve.Guest{}, map[int64]*time.Time{}
	var out []ReplicaView
	for _, rep := range currentReplicas(reps, j.Options.ReplicaAgentID) {
		if _, ok := guests[rep.AgentID]; !ok {
			guests[rep.AgentID] = nil
			if a, err := s.store.GetAgent(ctx, rep.AgentID); err == nil {
				guests[rep.AgentID], at[rep.AgentID] = a.LocalGuests(), a.HypervisorAt
			}
		}
		rep.Status, rep.StatusAt = "missing", at[rep.AgentID]
		for _, g := range guests[rep.AgentID] {
			if g.VMID == rep.ReplicaVMID {
				rep.Status = g.Status
			}
		}
		// With replication off, only replicas that still exist matter.
		if j.Options.ReplicaAgentID != 0 || rep.Status != "missing" {
			out = append(out, rep)
		}
	}
	return out
}

// handleReplicaStart serves POST /jobs/{id}/replica-start.
func (s *Server) handleReplicaStart(w http.ResponseWriter, r *http.Request, _ string) {
	id, _ := pathID(r)
	back := fmt.Sprintf("/jobs/%d", id)
	vmid := atoiDefault(r.FormValue("vmid"))
	confirmed := r.FormValue("anyway") == "on"
	rid, err := s.store.QueueReplicaStart(r.Context(), id, vmid, confirmed)
	if errors.Is(err, errReplicaUnsure) {
		redirectFlash(w, r, back+"#replicas", "err", requestLanguage(r).T("Tick that the replica is to be started although it does not hold the data of one backup."))
		return
	}
	if err != nil {
		redirectErr(w, r, back, err)
		return
	}
	how := ""
	if confirmed {
		how = " (confirmed: it may not hold the data of one backup)"
	}
	s.audit(r, "replica.start", "run #%d: replica of guest %d of job %d%s", rid, vmid, id, how)
	redirectMsg(w, r, fmt.Sprintf("/runs/%d", rid), "Starting the replica.")
}
