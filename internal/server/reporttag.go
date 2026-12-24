package server

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"
	"github.com/max-zit/backupzit/internal/api"
)

// Reports by agent tag (#199). Such a report may be mailed to one customer,
// so nothing of an agent without the tag may be in it:
//   - a job belongs to the agent it is assigned to, also when another agent
//     does the work (further VMware proxies, a restore on another computer).
//     Those runs are listed under the job's agent;
//   - a copy job must have the tag on both sides: its own agent and the
//     agent whose backups it copies;
//   - the tag is looked up each time. When no agent has it, the report is
//     empty and says so; it never falls back to all agents.

// ReportFilter narrows a report; what is set must all match.
type ReportFilter struct {
	AgentID, JobID int64
	Tag            string
}

// taggedRunsSQL keeps the runs of the agents in $5. An empty or missing list
// keeps none. Runs whose job was deleted no longer say whose data they
// worked on: a backup ran on the job's own agent (except the parts of a
// split VMware job), an import was given to the agent by an administrator,
// and for the rest the repository must be the agent's own folder. Runs
// without job and repository (agent updates, storage tests, clean-ups) are
// the console's own work and can name what belongs to others: left out.
const taggedRunsSQL = ` AND CASE WHEN j.id IS NOT NULL THEN
		j.agent_id = ANY($5::bigint[]) AND (j.source_job_id IS NULL
			OR EXISTS (SELECT 1 FROM jobs sj WHERE sj.id=j.source_job_id AND sj.agent_id = ANY($5::bigint[])))
	ELSE
		r.agent_id = ANY($5::bigint[]) AND r.repo_url <> '' AND (r.trigger='imported'
			OR (r.kind IN ('backup','image-backup','vm-backup','system-backup','sql-backup','sql-log') AND r.part='')
			OR (a.repo_dir <> '' AND right(rtrim(split_part(r.repo_url,'?',1),'/'), length(a.repo_dir)+1) = '/'||a.repo_dir))
	END`

// listTaggedRuns is ListRunsBetween for the agents of a tag.
func (s *Store) listTaggedRuns(ctx context.Context, from, to time.Time, agentID, jobID int64, tagged []int64) ([]Run, error) {
	rows, err := s.db.Query(ctx, `SELECT `+runCols+runFrom+` WHERE r.finished_at >= $1 AND r.finished_at < $2 AND r.kind <> 'vmware-probe'
		AND ($3::bigint=0 OR r.agent_id=$3) AND ($4::bigint=0 OR r.job_id=$4)`+taggedRunsSQL+` ORDER BY r.finished_at DESC, r.id DESC LIMIT 50000`, from, to, agentID, jobID, tagged)
	if err != nil {
		return nil, err
	}
	runs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Run, error) { return scanRun(r) })
	if err != nil {
		return nil, err
	}
	var owner map[int64]string // job → name of its agent
	for i := range runs {
		r := &runs[i]
		if slices.Contains(tagged, r.AgentID) {
			continue
		}
		// Another agent did the work: its name is not for this report, nor
		// what it wrote about its own computer (a restore, a replica).
		if owner == nil {
			jobs, err := s.ListJobs(ctx)
			if err != nil {
				return nil, err
			}
			owner = make(map[int64]string, len(jobs))
			for _, j := range jobs {
				owner[j.ID] = j.Hostname
			}
		}
		r.Hostname, r.ReportedHost = "", ""
		if r.JobID != nil {
			r.Hostname = owner[*r.JobID]
		}
		if !isBackupKind(r.Kind) && r.Kind != api.KindVerify {
			r.Message = ""
		}
	}
	return runs, nil
}

// buildTagReport is BuildReport for a filter with a tag.
func (s *Store) buildTagReport(ctx context.Context, p Period, f ReportFilter) (*Report, error) {
	agents, err := s.ListAgents(ctx)
	if err != nil {
		return nil, err
	}
	name := f.Tag
	tagged := []int64{}
	for _, a := range agents {
		if !a.HasTag(f.Tag) {
			continue
		}
		if len(tagged) == 0 { // as written on the agent
			name = a.Tags[slices.IndexFunc(a.Tags, func(t string) bool { return strings.EqualFold(t, f.Tag) })]
		}
		tagged = append(tagged, a.ID)
	}
	has := func(id int64) bool { return slices.Contains(tagged, id) }
	empty := func() *Report {
		rep := reportOf(p, nil)
		rep.Tag = name
		return rep
	}
	if len(tagged) == 0 {
		rep := empty()
		rep.TagUnused = true
		return rep, nil
	}
	// An agent or job without the tag: empty, and not even its name.
	outside := f.AgentID != 0 && !has(f.AgentID)
	var job Job
	if f.JobID != 0 && !outside {
		job, err = s.GetJob(ctx, f.JobID)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return nil, err
		}
		outside = err != nil || !has(job.AgentID)
		if !outside && job.SourceJobID != nil {
			src, err := s.GetJob(ctx, *job.SourceJobID)
			if err != nil && !errors.Is(err, ErrNotFound) {
				return nil, err
			}
			outside = err != nil || !has(src.AgentID)
		}
	}
	if outside {
		rep := empty()
		rep.TagOutside = true
		return rep, nil
	}
	runs, err := s.listTaggedRuns(ctx, p.From, p.To, f.AgentID, f.JobID, tagged)
	if err != nil {
		return nil, err
	}
	rep := reportOf(p, runs)
	rep.Tag, rep.JobName = name, job.Name
	for _, a := range agents {
		if a.ID == f.AgentID {
			rep.AgentName = a.Name()
		}
	}
	return rep, nil
}

// NoteIn says why a report by tag is empty; "" when there is nothing to say.
func (rep *Report) NoteIn(l *language) string {
	switch {
	case rep.TagUnused:
		return l.T("No computer has the tag %s, so this report is empty.", rep.Tag)
	case rep.TagOutside:
		return l.T("The chosen agent or job does not belong to the tag %s, so this report is empty.", rep.Tag)
	}
	return ""
}

// tagFilePart is a tag as part of a file name: letters and digits of any
// script, everything else becomes a hyphen.
func tagFilePart(tag string) string {
	s := strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r) {
			return r
		}
		return '-'
	}, tag)
	parts := strings.FieldsFunc(s, func(r rune) bool { return r == '-' })
	if len(parts) == 0 {
		return "tag"
	}
	return strings.Join(parts, "-")
}

// tagChoices are the tags to choose from, and the chosen one as it is
// written there. A chosen tag that no agent has any more stays in the list,
// so the form still shows what the report was made for.
func tagChoices(agents []Agent, chosen string) ([]string, string) {
	tags := agentTags(agents)
	chosen = strings.TrimSpace(chosen)
	if chosen == "" {
		return tags, ""
	}
	if i := slices.IndexFunc(tags, func(t string) bool { return strings.EqualFold(t, chosen) }); i >= 0 {
		return tags, tags[i]
	}
	return append(tags, chosen), chosen
}
