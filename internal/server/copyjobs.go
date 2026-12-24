package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"path"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/max-zit/backupzit/internal/api"
)

// queueCopy creates a copy run for a copy job: its agent (that of the
// source job, or the one chosen in the job, #82) copies the backups from
// the source job's repository into this job's target.
func (s *Store) queueCopy(ctx context.Context, j Job, a Agent, dst Target, trigger string) (int64, error) {
	if j.SourceJobID == nil {
		return 0, errors.New("copy job without source job")
	}
	src, err := s.GetJob(ctx, *j.SourceJobID)
	if err != nil {
		return 0, errors.New("the source job was deleted")
	}
	st, err := s.GetTarget(ctx, src.TargetID)
	if err != nil {
		return 0, err
	}
	// The copy keeps the repository folder of the source job, which is its
	// agent's also when another agent copies (#82).
	if a.ID != src.AgentID {
		if a, err = s.GetAgent(ctx, src.AgentID); err != nil {
			return 0, errors.New("the agent of the source job was removed")
		}
	}
	dir, err := s.jobRepoDir(ctx, src, a)
	if err != nil {
		return 0, err
	}
	da := Agent{RepoDir: dir}
	if parts := s.copyParts(ctx, src); parts != nil {
		return s.queueCopyParts(ctx, j, trigger, repoURL(dst, da), dst.ID, st.ID, repoURL(st, da), parts)
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockJobRow(ctx, tx, j.ID); err != nil {
		return 0, err
	}
	var id int64
	err = tx.QueryRow(ctx, `INSERT INTO runs(agent_id, job_id, kind, trigger, repo_url, target_id, source_target_id, source_repo_url)
		SELECT $1,$2,'copy',$3,$4,$5,$6,$7
		WHERE NOT EXISTS (SELECT 1 FROM runs WHERE job_id=$2 AND kind='copy' AND status IN ('queued','running'))
		RETURNING id`,
		j.AgentID, j.ID, trigger, repoURL(dst, da), dst.ID, st.ID, repoURL(st, da)).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrRunActive
	}
	if err != nil {
		return 0, err
	}
	if err := markNoChain(ctx, tx, id); err != nil {
		return 0, err
	}
	return id, tx.Commit(ctx)
}

// lockJobRow locks the job's row until the transaction ends (A16): the
// "no run queued or running yet" check and the insert of a new run are
// then one step, so two starts at the same moment (schedule and button,
// a chain and a copy after the backup) cannot both queue a run. Not a
// unique index: split VMware runs queue several runs on purpose.
func lockJobRow(ctx context.Context, tx pgx.Tx, jobID int64) error {
	_, err := tx.Exec(ctx, `SELECT 1 FROM jobs WHERE id=$1 FOR UPDATE`, jobID)
	return err
}

// QueueCopiesAfter queues the copy jobs that run after each backup of
// jobID ("after" schedule). Not while the job's retention is paused after
// a suspicious backup: a ransomware run must not reach the off-site copy
// before someone has checked the machine (copy jobs with their own
// schedule still copy, but remove nothing, see addRetention).
func (s *Store) QueueCopiesAfter(ctx context.Context, jobID int64) ([]int64, error) {
	var hold bool
	if err := s.db.QueryRow(ctx, `SELECT retention_hold FROM jobs WHERE id=$1`, jobID).Scan(&hold); err != nil {
		return nil, err
	}
	if hold {
		slog.Info("copy jobs not started: the job's retention is paused after a suspicious backup", "job", jobID)
		return nil, nil
	}
	rows, err := s.db.Query(ctx, `SELECT id FROM jobs WHERE source_job_id=$1 AND kind='copy' AND enabled
		AND schedule LIKE '%"kind":"after"%'`, jobID)
	if err != nil {
		return nil, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return nil, err
	}
	// One copy job that cannot be queued does not keep the others from
	// running; each error is reported (0.71 S15).
	var queued []int64
	var errs []error
	for _, id := range ids {
		rid, err := s.QueueBackup(ctx, id, "after-backup")
		if errors.Is(err, ErrRunActive) {
			continue
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("copy job %d: %w", id, err))
			continue
		}
		queued = append(queued, rid)
	}
	return queued, errors.Join(errs...)
}

// addCopySource fills the source repository of a copy run.
func (s *Server) addCopySource(ctx context.Context, run *Run, ar *api.Run) error {
	if run.SourceTargetID == nil || run.JobID == nil {
		return errors.New("source storage target was deleted")
	}
	j, err := s.store.GetJob(ctx, *run.JobID)
	if err != nil || j.SourceJobID == nil {
		return errors.New("copy job was deleted")
	}
	t, err := s.store.GetTarget(ctx, *run.SourceTargetID)
	if err != nil {
		return errors.New("source storage target was deleted")
	}
	src := targetRepository(t, run.SourceRepoURL)
	ar.Source = &src
	ar.SourceTag = fmt.Sprintf("job:%d", *j.SourceJobID)
	return nil
}

// targetRepository describes a repository on a storage target for agents.
func targetRepository(t Target, url string) api.Repository {
	return api.Repository{
		URL:                 url,
		SFTPPassword:        t.SFTPPassword,
		SFTPKey:             t.SFTPKey,
		SFTPHostKey:         t.SFTPHostKey,
		S3AccessKey:         t.S3AccessKey,
		S3SecretKey:         t.S3SecretKey,
		S3Region:            t.S3Region,
		S3LockDays:          t.S3LockDays,
		SMBPassword:         t.SMBPassword,
		SMBDomain:           t.SMBDomain,
		HardenedKey:         t.HardenedKey,
		HardenedFingerprint: t.HardenedFingerprint,
		AzureKey:            t.AzureKey,
		AzureSAS:            t.AzureSAS,
		Uploads:             t.Uploads,
		Password:            t.RecoveryKey,
	}
}

// sourceJobs lists jobs whose backups can be copied.
func sourceJobs(jobs []Job) []Job {
	var out []Job
	for _, j := range jobs {
		if j.Kind != JobCopy {
			out = append(out, j)
		}
	}
	return out
}

// CopyRunStats is the statistics of a copy run for the run page.
type CopyRunStats struct {
	Snapshots   int    `json:"snapshots"`
	Skipped     int    `json:"snapshots_skipped"`
	Blobs       int    `json:"blobs"`
	BytesRead   uint64 `json:"bytes_read"`
	BytesStored uint64 `json:"bytes_stored"`
	// 0.62 (#75): see repo.CopyStats.
	First        bool    `json:"first"`
	Packed       uint64  `json:"packed"`
	ReadSeconds  float64 `json:"read_seconds"`
	WriteSeconds float64 `json:"write_seconds"`
}

// ReadSpeed is how fast the source gave its data while it was read, ""
// when not known (agents before 0.62, or too short to tell).
func (c *CopyRunStats) ReadSpeed() string { return speed(c.Packed, c.ReadSeconds) }

// WriteSpeed is how fast the destination took the uploads.
func (c *CopyRunStats) WriteSpeed() string { return speed(c.BytesStored, c.WriteSeconds) }

func speed(bytes uint64, secs float64) string {
	if secs < 1 || bytes == 0 {
		return ""
	}
	return humanBytes(uint64(float64(bytes)/secs)) + "/s"
}

// copySourceJob is the job whose backups a copy run copied.
func (s *Store) copySourceJob(ctx context.Context, run Run) (Job, bool) {
	if run.Kind != api.KindCopy || run.JobID == nil {
		return Job{}, false
	}
	j, err := s.GetJob(ctx, *run.JobID)
	if err != nil || j.SourceJobID == nil {
		return Job{}, false
	}
	src, err := s.GetJob(ctx, *j.SourceJobID)
	return src, err == nil
}

// copyOfFiles reports whether a copy run copied file backups (not images).
// A copy on tape whose jobs were deleted counts as one unless the agent
// reported guests or a disk layout: its tape set outlives the job, and the
// agent refuses to restore a disk image from it (#124).
func (s *Store) copyOfFiles(ctx context.Context, run Run) bool {
	src, ok := s.copySourceJob(ctx, run)
	if !ok && run.Kind == api.KindCopy && run.TargetID != nil && s.isTapeTarget(ctx, *run.TargetID) {
		gone := run.JobID == nil
		if !gone {
			_, err := s.GetJob(ctx, *run.JobID)
			gone = errors.Is(err, ErrNotFound)
		}
		return gone && vmDetails(run) == nil && sysDetails(run) == nil
	}
	return ok && (src.Kind == JobFiles || src.Kind == JobNAS || src.Kind == JobM365)
}

// copyOfSystem reports whether a copy run copied Linux system backups
// (#167): the copies hold the files and the disk layout like the
// originals, so they are browsed and restored like them. Agents 0.75 and
// newer report the layout of the copy, which tells it when the jobs are
// gone. While the copy job is there, only the source job's kind counts: a
// copy of a VM or image job is never taken for a system copy because its
// agent reports a layout.
func (s *Store) copyOfSystem(ctx context.Context, run Run) bool {
	if run.Kind != api.KindCopy {
		return false
	}
	if run.JobID != nil {
		if _, err := s.GetJob(ctx, *run.JobID); !errors.Is(err, ErrNotFound) {
			src, ok := s.copySourceJob(ctx, run)
			return ok && src.Kind == JobSystem
		}
	}
	// The jobs are gone: the agent's report is all there is, and a copy
	// that lists guests is a VM copy. Image copies report no details and
	// cannot be told apart once the jobs are gone; one that claims a layout
	// still fails the restore, which reads the layout from the copied
	// backup itself.
	return sysDetails(run) != nil && vmDetails(run) == nil
}

// runSystem is the disk layout of a system backup run, or of a copy of
// one. Copies made by agents before 0.75 do not report it: they take that
// of the source job's newest system backup that had finished when the copy
// started, the newest backup the copy holds. The page shows it; the
// restore reads the layout from the copied backup itself.
func (s *Store) runSystem(ctx context.Context, run Run) *systemDetails {
	if run.Kind == api.KindCopy && !s.copyOfSystem(ctx, run) {
		return nil
	}
	if d := sysDetails(run); d != nil || run.Kind != api.KindCopy {
		return d
	}
	src, ok := s.copySourceJob(ctx, run)
	if !ok || src.Kind != JobSystem {
		return nil
	}
	at := run.QueuedAt
	if run.StartedAt != nil {
		at = *run.StartedAt
	}
	var details []byte
	if err := s.db.QueryRow(ctx, `SELECT details FROM runs WHERE job_id=$1 AND kind='system-backup' AND status IN ('success','warning')
		AND COALESCE(snapshot_id,'') <> '' AND details IS NOT NULL AND finished_at <= $2 ORDER BY finished_at DESC LIMIT 1`,
		src.ID, at).Scan(&details); err != nil {
		return nil
	}
	return sysDetails(Run{Kind: api.KindSystemBackup, Details: details})
}

// dataAgent is the agent whose data a run holds: for a copy, that of the
// source job (another agent may copy, #82).
func (s *Store) dataAgent(ctx context.Context, run Run) int64 {
	if src, ok := s.copySourceJob(ctx, run); ok {
		return src.AgentID
	}
	return run.AgentID
}

// recordUSBDisk stores which rotating disk a backup went to, so restores
// ask for that disk. The agent may only narrow a usb:// pattern to a disk
// with the same path, never point the run elsewhere.
func (s *Store) recordUSBDisk(ctx context.Context, runID int64, actual string) {
	r, err := s.GetRun(ctx, runID)
	if err != nil || !strings.HasPrefix(r.RepoURL, "usb://") || !strings.HasPrefix(actual, "usb://") {
		return
	}
	want, err1 := url.Parse(r.RepoURL)
	got, err2 := url.Parse(actual)
	if err1 != nil || err2 != nil || want.Path != got.Path || got.Host == "" {
		return
	}
	if ok, _ := path.Match(strings.ToUpper(want.Host), strings.ToUpper(got.Host)); !ok {
		return
	}
	_, _ = s.db.Exec(ctx, `UPDATE runs SET repo_url=$2 WHERE id=$1`, runID, got.String())
}

// setCopyAgent sets the agent that runs copy job j of source job src
// (#82): the source job's agent, or the one chosen in the job's options.
// Another agent gets, for each run, the source storage's credentials and
// recovery key, so it must be an installed agent (no recovery system), and
// it cannot read backups on a disk of the source agent's computer.
func (s *Store) setCopyAgent(ctx context.Context, j *Job, src Job) error {
	id := j.Options.CopyAgentID
	if id < 0 {
		return errors.New("unknown agent that copies")
	}
	if id == 0 || id == src.AgentID {
		j.Options.CopyAgentID = 0 // the source job's agent, also when it changes
		j.AgentID = src.AgentID
		return nil
	}
	a, err := s.GetAgent(ctx, id)
	if err != nil {
		return errors.New("unknown agent that copies")
	}
	if a.Recovery {
		return errors.New("a recovery system cannot copy backups: choose an installed agent")
	}
	st, err := s.GetTarget(ctx, src.TargetID)
	if err != nil {
		return errors.New("unknown storage target")
	}
	if localTarget(st) {
		return errors.New("the backups of the source job are on a disk of its agent's computer: only that agent can copy them")
	}
	j.AgentID = id
	return nil
}

// copyAgentFixed tells why the agent that copies job j cannot be changed
// ("" when it can): a copy on a disk of the agent's computer stays there,
// so another agent would start a second, separate set of copies.
func (s *Store) copyAgentFixed(ctx context.Context, j Job) string {
	if j.Kind != JobCopy {
		return ""
	}
	if t, err := s.GetTarget(ctx, j.TargetID); err == nil && localTarget(t) {
		return "the copies are on a disk of the agent's computer, so the agent that copies cannot be changed; create a new copy job for another agent"
	}
	if j.SourceJobID != nil {
		if src, err := s.GetJob(ctx, *j.SourceJobID); err == nil {
			if t, err := s.GetTarget(ctx, src.TargetID); err == nil && localTarget(t) {
				return "the backups of the source job are on a disk of its agent's computer: only that agent can copy them"
			}
		}
	}
	return ""
}

// copyAgentAudit notes the agent that copies in the audit log when it is
// another than the source job's, and a change of it.
func (s *Store) copyAgentAudit(ctx context.Context, old *Job, cur Job) string {
	if cur.Kind != JobCopy {
		return ""
	}
	name := func(j Job) string {
		if j.Options.CopyAgentID == 0 {
			return "the agent of the source job"
		}
		if a, err := s.GetAgent(ctx, j.Options.CopyAgentID); err == nil {
			return a.Hostname
		}
		return fmt.Sprintf("agent %d", j.Options.CopyAgentID)
	}
	switch {
	case old == nil && cur.Options.CopyAgentID != 0:
		return "; copied by " + name(cur) + ", which gets the source storage's credentials"
	case old != nil && old.Options.CopyAgentID != cur.Options.CopyAgentID:
		return "; agent that copies: " + name(*old) + " → " + name(cur)
	}
	return ""
}

// restoreAgent is the agent the restore forms of run preselect: the one
// that made it. A copy made by another agent than its source job's (#82)
// preselects the source job's agent, the computer the data came from,
// unless the copy is on a disk of the copying agent's computer.
func (s *Store) restoreAgent(ctx context.Context, run Run) int64 {
	if run.Kind != api.KindCopy || run.JobID == nil || run.TargetID == nil {
		return run.AgentID
	}
	j, err := s.GetJob(ctx, *run.JobID)
	if err != nil || j.SourceJobID == nil {
		return run.AgentID
	}
	src, err := s.GetJob(ctx, *j.SourceJobID)
	if err != nil || src.AgentID == run.AgentID {
		return run.AgentID
	}
	if t, err := s.GetTarget(ctx, *run.TargetID); err != nil || localTarget(t) {
		return run.AgentID
	}
	return src.AgentID
}
