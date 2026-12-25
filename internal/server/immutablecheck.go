package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/backend"
)

// Backups missing from immutable storage (#99). The data check verifies the
// snapshots the repository lists; a snapshot that is gone is not noticed
// there. On a hardened repository or an S3 bucket with Object Lock nothing
// may disappear before its lock ends, so the console compares what the
// check saw with the backups it knows: each one that should be there and is
// not fails the check, shows under Needs attention, goes out as a failure
// notification and is recorded in the audit log. Retention is not paused:
// the storage, not the machine, is the problem.

// Immutable reports whether nothing may be deleted on the target before its
// lock ends (hardened repository, S3 Object Lock).
func (t Target) Immutable() bool { return backend.ImmutableLocation(t.URL, t.S3LockDays) }

// checkDetails are the details of a data check of immutable storage that
// was compared with the console's backups.
type checkDetails struct {
	// MissingSnapshots counts the backups that were not there (0: all were).
	MissingSnapshots int `json:"missing_snapshots"`
	// MissingRuns are the runs of those backups.
	MissingRuns []int64 `json:"missing_runs,omitempty"`
}

// maxMissingLines limits the missing backups named in a check's errors.
const maxMissingLines = 50

// missingBackup is a backup the console expects in a repository.
type missingBackup struct {
	RunID    int64
	Snapshot string
	Kind     string
	Host     string
	At       time.Time
}

// line describes the missing backup in the check's errors.
func (m missingBackup) line() string {
	what := "backup"
	if m.Kind == api.KindCopy {
		what = "copy"
	}
	id := m.Snapshot
	if len(id) > 8 {
		id = id[:8]
	}
	return fmt.Sprintf("snapshot %s of %s, %s of %s (run %d), is missing from the storage", id, m.Host, what, m.At.Local().Format("2006-01-02 15:04"), m.RunID)
}

// compareCheckedSnapshots turns the result of a data check of immutable
// storage into a failure when backups the console knows are not in the
// repository. Only agents that list the snapshots (0.64) are compared; for
// other runs and other storage res stays as it is.
func (s *Store) compareCheckedSnapshots(ctx context.Context, agentID, runID int64, res *api.RunResult) {
	var kind, repoURL string
	var targetID *int64
	var started *time.Time
	err := s.db.QueryRow(ctx, `SELECT kind, target_id, repo_url, started_at FROM runs
		WHERE id=$1 AND agent_id=$2 AND (status='running' OR (status='failed' AND stale_failed))`, runID, agentID).Scan(&kind, &targetID, &repoURL, &started)
	if err != nil || kind != api.KindRepoCheck || targetID == nil || started == nil || repoURL == "" {
		return
	}
	t, err := s.GetTarget(ctx, *targetID)
	if err != nil || !t.Immutable() {
		return
	}
	missing, err := s.missingBackups(ctx, *targetID, repoURL, *started, runID, res.CheckedSnapshots)
	if err != nil {
		slog.Error("compare the data check with the backups", "run", runID, "err", err)
		return
	}
	d := checkDetails{MissingSnapshots: len(missing)}
	for _, m := range missing {
		d.MissingRuns = append(d.MissingRuns, m.RunID)
	}
	res.Details, _ = json.Marshal(d)
	if len(missing) == 0 {
		return
	}
	lines := make([]string, 0, min(len(missing), maxMissingLines)+1+len(res.Errors))
	for i, m := range missing {
		if i == maxMissingLines {
			lines = append(lines, fmt.Sprintf("... and %d more missing", len(missing)-maxMissingLines))
			break
		}
		lines = append(lines, m.line())
	}
	res.Errors = append(lines, res.Errors...)
	what := fmt.Sprintf("%d backups are", len(missing))
	if len(missing) == 1 {
		what = "1 backup is"
	}
	msg := what + " missing from the immutable storage: someone with access to the storage deleted or hid them before their lock ended"
	res.Message = strings.TrimSpace(msg + ". " + res.Message)
	res.Status = api.StatusFailed
	ids := make([]string, 0, 5)
	for i, m := range missing {
		if i == 5 {
			ids = append(ids, "…")
			break
		}
		ids = append(ids, fmt.Sprintf("run %d", m.RunID))
	}
	if _, err := s.AppendAudit(ctx, "", "storage.snapshots_missing", fmt.Sprintf("data check %d, %s on %s: %s missing from immutable storage (%s)",
		runID, repoURL, t.Name, what, strings.Join(ids, ", ")), ""); err != nil {
		slog.Error("audit missing backups", "run", runID, "err", err)
	}
	slog.Warn("backups missing from immutable storage", "run", runID, "target", t.Name, "repo", repoURL, "missing", len(missing))
}

// missingBackups lists the backups of a repository that the console keeps
// and the data check did not see (checked: what the repository listed,
// shortened like api.RunResult.CheckedSnapshots). Only backups finished
// before the check started count, and none of a job that has a run in
// progress there now: its retention may have removed a backup whose
// removal the console has not heard of yet (the same for a running repair).
func (s *Store) missingBackups(ctx context.Context, targetID int64, repoURL string, started time.Time, checkRun int64, checked []string) ([]missingBackup, error) {
	seen := make(map[string]bool, len(checked))
	for _, c := range checked {
		seen[strings.ToLower(c)] = true
	}
	rows, err := s.db.Query(ctx, `SELECT r.id, r.snapshot_id, r.kind, COALESCE(r.started_at, r.queued_at),
			CASE WHEN r.kind='copy' THEN COALESCE((SELECT COALESCE(NULLIF(sa.display_name,''), sa.hostname) FROM jobs cj
				JOIN jobs sj ON sj.id=cj.source_job_id JOIN agents sa ON sa.id=sj.agent_id WHERE cj.id=r.job_id), `+agentNameSQL+`)
			ELSE `+agentNameSQL+` END
		FROM runs r JOIN agents a ON a.id=r.agent_id
		WHERE r.target_id=$1 AND r.repo_url=$2 AND r.kind IN ('backup','image-backup','vm-backup','system-backup','copy','sql-backup','sql-log')
		AND r.status IN ('success','warning') AND r.snapshot_id<>'' AND NOT r.expired AND r.finished_at < $3
		AND NOT EXISTS (SELECT 1 FROM runs o WHERE o.target_id=r.target_id AND o.repo_url=r.repo_url AND o.status='running' AND o.id<>$4
			AND (o.job_id=r.job_id OR o.kind='repo-repair'))
		ORDER BY r.finished_at, r.id`, targetID, repoURL, started, checkRun)
	if err != nil {
		return nil, err
	}
	all, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (missingBackup, error) {
		var m missingBackup
		return m, r.Scan(&m.RunID, &m.Snapshot, &m.Kind, &m.At, &m.Host)
	})
	if err != nil {
		return nil, err
	}
	var out []missingBackup
	for _, m := range all {
		id := strings.ToLower(m.Snapshot)
		if len(id) > api.CheckedSnapshotDigits {
			id = id[:api.CheckedSnapshotDigits]
		}
		if !seen[id] {
			out = append(out, m)
		}
	}
	return out, nil
}

// missingBackupAttention lists, for the dashboard, the repositories whose
// newest compared data check found backups missing from immutable storage
// that the console still lists.
func (s *Server) missingBackupAttention(ctx context.Context, l *language) []Attention {
	rows, err := s.store.db.Query(ctx, `SELECT c.id, COALESCE(j.name, t.name), n.n FROM (
			SELECT DISTINCT ON (r.target_id, r.repo_url) r.id, r.job_id, r.target_id, r.details->'missing_runs' AS missing
			FROM runs r WHERE r.kind='repo-check' AND r.finished_at IS NOT NULL AND r.details->'missing_snapshots' IS NOT NULL
			ORDER BY r.target_id, r.repo_url, r.finished_at DESC) c
		JOIN storage_targets t ON t.id=c.target_id LEFT JOIN jobs j ON j.id=c.job_id
		CROSS JOIN LATERAL (SELECT count(*) AS n FROM runs m WHERE NOT m.expired AND m.id = ANY(ARRAY(
			SELECT CASE WHEN x ~ '^[0-9]{1,18}$' THEN x::bigint END
			FROM jsonb_array_elements_text(CASE WHEN jsonb_typeof(c.missing)='array' THEN c.missing ELSE '[]'::jsonb END) x))) n
		WHERE n.n > 0 ORDER BY c.id`)
	if err != nil {
		s.log.Error("dashboard: read the data checks", "err", err)
		return nil
	}
	type found struct {
		Run  int64
		Name string
		N    int
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (found, error) {
		var f found
		return f, r.Scan(&f.Run, &f.Name, &f.N)
	})
	if err != nil {
		s.log.Error("dashboard: read the data checks", "err", err)
		return nil
	}
	var out []Attention
	for _, f := range list {
		out = append(out, Attention{"failed", f.Name, l.T("backups missing from the immutable storage: %d (data check)", f.N), fmt.Sprintf("/runs/%d", f.Run), "", "", "", "", ""})
	}
	return out
}

// immutableRepoVanished raises the alarm for a repository that is no longer
// on immutable storage, found when its restore points were to be deleted
// (0.63 removed such points from the console; here they stay): an audit
// line, an error in the console log and a notice like a failure.
func (s *Server) immutableRepoVanished(ctx context.Context, t Target, url, vms, page string) {
	if _, err := s.store.AppendAudit(ctx, "", "storage.repository_missing", fmt.Sprintf("%s on %s: the repository is no longer on the immutable storage; restore points of %s kept", url, t.Name, vms), ""); err != nil {
		s.log.Error("audit a repository missing from immutable storage", "err", err)
	}
	s.log.Error("repository missing from immutable storage", "target", t.Name, "repo", url)
	if s.Notifier != nil {
		s.Notifier.alarm(ctx, func(l *language) (string, string) {
			return l.T("Backups missing from immutable storage: %s", t.Name),
				l.T("The repository %s is no longer on the immutable storage %s, although its backups should still be locked there: someone with access to the storage removed or hid it. Its restore points stay in the console. On a hardened repository, backupzit-repo undelete brings hidden files back; on S3 with Object Lock, the locked versions may still be in the bucket behind delete markers.", url, t.Name)
		}, fmt.Sprintf("/targets/%d/%s", t.ID, page), map[string]any{"event": "storage.repository_missing", "target": t.Name, "repository": url})
	}
}

// alarm sends a notice that belongs to no run like a failure: by email when
// failures are mailed, and to the chat channels and webhooks that get
// failures. text gives the subject and the text in the notification
// language; path is the console page to link.
func (n *Notifier) alarm(ctx context.Context, text func(l *language) (string, string), path string, event map[string]any) {
	var e EmailSettings
	if err := n.store.GetSetting(ctx, settingEmail, &e); err != nil {
		n.log.Error("load email settings", "err", err)
		return
	}
	l := notifyLanguage(e)
	title, body := text(l)
	if e.Enabled && e.OnFailure && e.Host != "" && len(e.To) > 0 {
		var b strings.Builder
		b.WriteString(body + "\n")
		if u := n.publicURL(); u != "" {
			fmt.Fprintf(&b, "\n%s %s%s\n", l.T("Details:"), u, path)
		}
		if err := n.send(ctx, e, "[BackupZit] "+title, b.String()); err != nil {
			n.log.Warn("send alarm", "event", event["event"], "err", err)
		}
	}
	for _, c := range n.store.chatSettings(ctx).Channels {
		if !c.OnFailure {
			continue
		}
		if err := n.sendChatText(ctx, l, c, title, body, path, event); err != nil {
			n.log.Warn("send alarm to chat", "event", event["event"], "channel", c.Name, "err", err)
		}
	}
}

// missingRuns are the runs whose backups a compared data check did not find
// (none for other runs).
func missingRuns(run Run) []int64 {
	if run.Kind != api.KindRepoCheck || len(run.Details) == 0 {
		return nil
	}
	var d checkDetails
	if json.Unmarshal(run.Details, &d) != nil {
		return nil
	}
	return d.MissingRuns
}

// stillMissing counts the backups a data check did not find that the
// console still lists.
func (s *Store) stillMissing(ctx context.Context, run Run) int {
	ids := missingRuns(run)
	if len(ids) == 0 || run.TargetID == nil {
		return 0
	}
	var n int
	if err := s.db.QueryRow(ctx, `SELECT count(*) FROM runs WHERE id = ANY($1) AND target_id=$2 AND repo_url=$3 AND NOT expired`,
		ids, *run.TargetID, run.RepoURL).Scan(&n); err != nil {
		return 0
	}
	return n
}

// forgetMissing removes the backups a data check did not find on immutable
// storage from the console, when they cannot be brought back there: their
// restore points go, and later checks no longer report them.
func (s *Store) forgetMissing(ctx context.Context, run Run, by, remote string) (int64, error) {
	ids := missingRuns(run)
	if len(ids) == 0 || run.TargetID == nil {
		return 0, nil
	}
	tag, err := s.db.Exec(ctx, `UPDATE runs SET expired=true WHERE id = ANY($1) AND target_id=$2 AND repo_url=$3 AND NOT expired`,
		ids, *run.TargetID, run.RepoURL)
	if err != nil {
		return 0, err
	}
	n := tag.RowsAffected()
	if _, err := s.AppendAudit(ctx, by, "storage.snapshots_missing_removed", fmt.Sprintf("data check %d, %s: %d restore points missing from immutable storage removed from the console",
		run.ID, run.RepoURL, n), remote); err != nil {
		return n, err
	}
	return n, nil
}

// handleForgetMissing serves POST /runs/{id}/forget-missing: after a data
// check that found backups missing from immutable storage, their restore
// points leave the console. It needs the password or two-factor code
// again and waits for a second user with four-eyes approval on.
func (s *Server) handleForgetMissing(w http.ResponseWriter, r *http.Request, user string) {
	id, _ := pathID(r)
	back := fmt.Sprintf("/runs/%d", id)
	run, err := s.store.GetRun(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if s.store.stillMissing(r.Context(), run) == 0 {
		redirectErr(w, r, back, errors.New("The console lists no backup that this data check found missing."))
		return
	}
	if err := s.confirmIdentity(r); err != nil {
		redirectErr(w, r, back, err)
		return
	}
	name := fmt.Sprintf("data check %d", id)
	if run.JobName != nil {
		name = fmt.Sprintf("%s (data check %d)", *run.JobName, id)
	}
	if s.needsApproval(w, r, back, "missing.forget", id, name, nil) {
		return
	}
	if _, err := s.store.forgetMissing(r.Context(), run, user, s.guard.ClientIP(r)); err != nil {
		redirectErr(w, r, back, err)
		return
	}
	s.forgetNoJobCache()
	redirectMsg(w, r, back, "The missing backups were removed from the console.")
}

// executeForgetMissing carries out the approved removal
// ("missing.forget").
func (s *Server) executeForgetMissing(ctx context.Context, a Approval) error {
	run, err := s.store.GetRun(ctx, a.ObjectID)
	if err != nil {
		return err
	}
	if _, err := s.store.forgetMissing(ctx, run, a.RequestedBy, ""); err != nil {
		return err
	}
	s.forgetNoJobCache()
	return nil
}
