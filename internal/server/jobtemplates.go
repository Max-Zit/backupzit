package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/max-zit/backupzit/internal/imaging"
	"github.com/max-zit/backupzit/internal/repo"
)

// Job templates (0.79): an administrator saves the settings of a job,
// without its agent, as a template. FullZit, through the REST API with a
// token that may create jobs, makes a job from a template for one agent.
// The caller chooses the template, the agent and the job's name, nothing
// else: a stolen token cannot back up less, keep backups for a shorter
// time, send them to other storage or choose what is read.
//
// Only jobs whose sources mean the same on every machine can be templates:
// files jobs (folders, {users} and wildcards), Linux system jobs and disk
// image jobs of all disks, the kinds a job for several agents has too.
// Virtual machine, SQL, NAS share, Microsoft 365 and copy jobs and image
// jobs of one disk name things of one machine or account (guest IDs,
// databases, a share and its password, a tenant and its secret, a disk's
// serial number, another job), so they are refused. Settings of one
// machine are left out of the others as well (templateOptions).

// JobTemplate is the settings of a job without its agent.
type JobTemplate struct {
	ID          int64
	Name        string
	Description string
	Kind        string // JobFiles, JobSystem or JobImage (all disks)
	TargetID    int64
	TargetName  string
	Paths       []string
	Excludes    []string
	Schedule    string
	Retention   repo.RetentionPolicy
	Options     JobOptions
	CreatedBy   string
	CreatedAt   time.Time
	// Jobs is how many jobs were made from it (Templates page).
	Jobs int
}

// maxAPIJobsPerDay is how many jobs one API token may create (or ask
// approval for) in 24 hours: a stolen token cannot flood the console.
const maxAPIJobsPerDay = 20

// idempotencyWindow is how long a repeated request with the same
// Idempotency-Key gets the first answer.
const idempotencyWindow = 24 * time.Hour

// templateKindErr tells why a job cannot be saved as a template.
func templateKindErr(j Job) error {
	switch {
	case j.Kind == JobFiles, j.Kind == JobSystem:
	case j.Kind == JobImage && j.ImageDisk != nil && *j.ImageDisk == imaging.AllDisks:
	case j.Kind == JobImage:
		return errors.New("an image job of one disk names a disk of that machine: only image jobs of all disks can be templates")
	default:
		return errors.New("only files, Linux system and all-disks image jobs can be templates: the sources of other jobs belong to one machine")
	}
	if j.Options.HasCommands() {
		return errTemplateCommands
	}
	return templateScheduleErr(j.Schedule)
}

// errTemplateCommands: a template never carries commands before or after
// the backup, so a stolen token cannot run an administrator's command as
// root / SYSTEM on any agent it picks.
var errTemplateCommands = errors.New("a job with commands before or after the backup cannot be a template: jobs made from it through the API would run the commands on any agent; remove the commands first")

// templateScheduleErr refuses schedules that name another job.
func templateScheduleErr(schedule string) error {
	sc, err := ParseSchedule(schedule)
	if err != nil {
		return err
	}
	if sc.Kind == SchedChain || sc.Kind == SchedAfter {
		return errors.New("a job that runs after another job cannot be a template: give it its own schedule first")
	}
	return nil
}

// TemplateOK reports whether the job can be saved as a template (job page).
func (j Job) TemplateOK() bool { return templateKindErr(j) == nil }

// templateOptions keeps the options that mean the same on every machine.
// A list of what is kept, not of what is dropped: an option added later
// stays out of templates until it is added here. Commands before and after
// the backup are never kept (errTemplateCommands).
func templateOptions(o JobOptions) JobOptions {
	return JobOptions{
		LimitMBps: o.LimitMBps, FileReaders: o.FileReaders, LimitFrom: o.LimitFrom, LimitTo: o.LimitTo,
		Compression: o.Compression, MaxHours: o.MaxHours, RPOHours: o.RPOHours,
		Window: o.Window, WindowFrom: o.WindowFrom, WindowTo: o.WindowTo,
		CatchUp: o.CatchUp, AttachReport: o.AttachReport, VSSMode: o.VSSMode,
	}
}

// templateFromJob is the template of a job.
func templateFromJob(j Job, name, description string) (JobTemplate, error) {
	if err := templateKindErr(j); err != nil {
		return JobTemplate{}, err
	}
	t := JobTemplate{Name: name, Description: description, Kind: j.Kind, TargetID: j.TargetID, Paths: slices.Clone(j.Paths),
		Excludes: slices.Clone(j.Excludes), Schedule: j.Schedule, Retention: j.Retention, Options: j.Options}
	return t, t.check()
}

// noControlChars reports text without control or format characters (names
// shown in the console, the audit log and approval mails): format characters
// such as U+202E or U+200B can make a name read as something else.
func noControlChars(s string) bool {
	return !strings.ContainsFunc(s, func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) })
}

func (t *JobTemplate) check() error {
	t.Name, t.Description = strings.TrimSpace(t.Name), strings.TrimSpace(t.Description)
	if t.Name == "" || len(t.Name) > 100 || !noControlChars(t.Name) {
		return errors.New("give the template a name of at most 100 characters")
	}
	if len(t.Description) > 500 || strings.ContainsRune(t.Description, 0) {
		return errors.New("the description has at most 500 characters")
	}
	switch t.Kind {
	case JobFiles:
		if len(t.Paths) == 0 {
			return errors.New("at least one folder or file is required")
		}
	case JobSystem:
		t.Paths = []string{"/"}
	case JobImage:
		t.Paths, t.Excludes = []string{}, []string{}
	default:
		return errors.New("only files, Linux system and all-disks image jobs can be templates: the sources of other jobs belong to one machine")
	}
	if t.Excludes == nil {
		t.Excludes = []string{}
	}
	if err := templateScheduleErr(t.Schedule); err != nil {
		return err
	}
	if t.Options.HasCommands() {
		return errTemplateCommands
	}
	t.Options = templateOptions(t.Options)
	return t.Options.Validate()
}

// job is the job of the template for one agent.
func (t JobTemplate) job(agentID int64, name string) Job {
	id := t.ID
	j := Job{Kind: t.Kind, AgentID: agentID, TargetID: t.TargetID, Name: name, Paths: slices.Clone(t.Paths), Excludes: slices.Clone(t.Excludes),
		Schedule: t.Schedule, Retention: t.Retention, Options: t.Options, Enabled: true, TemplateID: &id}
	if t.Kind == JobImage {
		all := imaging.AllDisks
		j.ImageDisk = &all
	}
	return j
}

// ---- store

func (s *Store) CreateJobTemplate(ctx context.Context, t JobTemplate) (int64, error) {
	if err := t.check(); err != nil {
		return 0, err
	}
	if _, err := s.GetTarget(ctx, t.TargetID); err != nil {
		return 0, errors.New("unknown storage target")
	}
	var id int64
	err := s.db.QueryRow(ctx, `INSERT INTO job_templates(name, description, kind, target_id, paths, excludes, schedule, retention, options, created_by)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10) RETURNING id`,
		t.Name, t.Description, t.Kind, t.TargetID, t.Paths, t.Excludes, t.Schedule, t.Retention, t.Options, t.CreatedBy).Scan(&id)
	return id, err
}

const templateCols = `t.id, t.name, t.description, t.kind, t.target_id, st.name, t.paths, t.excludes, t.schedule, t.retention, t.options,
	t.created_by, t.created_at, (SELECT count(*) FROM jobs j WHERE j.template_id=t.id)`

const templateFrom = ` FROM job_templates t JOIN storage_targets st ON st.id=t.target_id`

func scanTemplate(r pgx.Row) (JobTemplate, error) {
	var t JobTemplate
	err := r.Scan(&t.ID, &t.Name, &t.Description, &t.Kind, &t.TargetID, &t.TargetName, &t.Paths, &t.Excludes, &t.Schedule, &t.Retention, &t.Options,
		&t.CreatedBy, &t.CreatedAt, &t.Jobs)
	return t, err
}

func (s *Store) ListJobTemplates(ctx context.Context) ([]JobTemplate, error) {
	rows, err := s.db.Query(ctx, `SELECT `+templateCols+templateFrom+` ORDER BY t.name, t.id`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (JobTemplate, error) { return scanTemplate(r) })
}

func (s *Store) GetJobTemplate(ctx context.Context, id int64) (JobTemplate, error) {
	t, err := scanTemplate(s.db.QueryRow(ctx, `SELECT `+templateCols+templateFrom+` WHERE t.id=$1`, id))
	return t, notFound(err)
}

// DeleteJobTemplate deletes a template; the jobs made from it stay.
func (s *Store) DeleteJobTemplate(ctx context.Context, id int64) error {
	ct, err := s.db.Exec(ctx, `DELETE FROM job_templates WHERE id=$1`, id)
	if err == nil && ct.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

// errTemplateJobExists: an agent gets one job from a template, so a
// repeated or replayed request cannot add copies of it.
var errTemplateJobExists = errors.New("the agent already has a job from this template")

// createJobFromTemplate makes the job of template t for an agent, checked
// like a job from the console's form (CreateJob).
func (s *Store) createJobFromTemplate(ctx context.Context, t JobTemplate, agentID int64, name string) (int64, error) {
	var exists bool
	if err := s.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM jobs WHERE agent_id=$1 AND template_id=$2)`, agentID, t.ID).Scan(&exists); err != nil {
		return 0, err
	}
	if exists {
		return 0, errTemplateJobExists
	}
	id, err := s.CreateJob(ctx, t.job(agentID, name))
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "23505" { // jobs_one_per_template: made at the same time
		return 0, errTemplateJobExists
	}
	return id, err
}

// tokenMayCreateJobs tells whether an API token still exists, has not
// expired, may create jobs from templates, manages jobs and its owner is
// still an administrator (only they can give the right); it returns the
// owner for the checks of the API's sign-in (directory, 2FA).
func (s *Store) tokenMayCreateJobs(ctx context.Context, tokenID int64) (User, bool) {
	var tokenRole string
	u, err := scanUserWith(s.db.QueryRow(ctx, `SELECT `+prefixed("u.", userCols)+`, t.role FROM api_tokens t JOIN users u ON u.id=t.user_id
		WHERE t.id=$1 AND t.may_create_jobs AND NOT u.disabled AND (t.expires_at IS NULL OR t.expires_at > now())`, tokenID), &tokenRole)
	return u, err == nil && roleCan(tokenRole, PermJobs) && roleCan(u.Role, PermJobs) && roleCan(u.Role, PermUsers)
}

// templateJobID is the job an agent already has from a template, or 0.
func (s *Store) templateJobID(ctx context.Context, agentID, templateID int64) (int64, error) {
	var id int64
	err := s.db.QueryRow(ctx, `SELECT id FROM jobs WHERE agent_id=$1 AND template_id=$2 ORDER BY id LIMIT 1`, agentID, templateID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	return id, err
}

// errTemplateJobExistsAPI is the 409 for a job that already exists, with
// its id so a client without an Idempotency-Key can carry on with it.
func errTemplateJobExistsAPI(jobID int64) error {
	e := apiError{code: http.StatusConflict, msg: errTemplateJobExists.Error()}
	if jobID != 0 {
		e.extra = map[string]any{"job_id": jobID}
	}
	return e
}

// roleCan reports whether a role has permission p.
func roleCan(role string, p Perm) bool {
	r, ok := roleByKey(role)
	return ok && r.Has(p)
}

// SetTokenCreateJobsOff stops a token from creating jobs (owner 0: any
// user's token).
func (s *Store) SetTokenCreateJobsOff(ctx context.Context, id, owner int64) error {
	ct, err := s.db.Exec(ctx, `UPDATE api_tokens SET may_create_jobs=false WHERE id=$1 AND ($2::bigint=0 OR user_id=$2)`, id, owner)
	if err == nil && ct.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

// apiJobRequest is one call of POST /api/v1/jobs that created a job or
// asked for approval.
type apiJobRequest struct {
	TemplateID int64
	AgentID    int64
	Name       string
	JobID      *int64
	ApprovalID *int64
}

func (s *Store) apiJobRequestByKey(ctx context.Context, tokenID int64, key string) (*apiJobRequest, error) {
	var q apiJobRequest
	err := s.db.QueryRow(ctx, `SELECT template_id, agent_id, name, job_id, approval_id FROM api_job_requests
		WHERE token_id=$1 AND idem_key=$2 AND created_at > $3 ORDER BY id DESC LIMIT 1`, tokenID, key, time.Now().Add(-idempotencyWindow)).
		Scan(&q.TemplateID, &q.AgentID, &q.Name, &q.JobID, &q.ApprovalID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &q, err
}

func (s *Store) apiJobRequestsToday(ctx context.Context, tokenID int64) (int, error) {
	var n int
	err := s.db.QueryRow(ctx, `SELECT count(*) FROM api_job_requests WHERE token_id=$1 AND created_at > $2`, tokenID, time.Now().Add(-24*time.Hour)).Scan(&n)
	return n, err
}

func (s *Store) addAPIJobRequest(ctx context.Context, tokenID int64, key string, q apiJobRequest) error {
	_, err := s.db.Exec(ctx, `INSERT INTO api_job_requests(token_id, idem_key, template_id, agent_id, name, job_id, approval_id) VALUES($1,$2,$3,$4,$5,$6,$7)`,
		tokenID, key, q.TemplateID, q.AgentID, q.Name, q.JobID, q.ApprovalID)
	return err
}

// ---- REST API

// apiJobPayload is the payload of a job.from_template approval request.
type apiJobPayload struct {
	TemplateID int64  `json:"template_id"`
	AgentID    int64  `json:"agent_id"`
	Name       string `json:"name"`
	TokenID    int64  `json:"token_id"`
}

type apiJobTemplate struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Kind        string `json:"kind"`
}

func (s *Server) registerAPIJobTemplates(mux *http.ServeMux) {
	// Names and kinds only: no storage, paths, commands or keys.
	mux.HandleFunc("GET /api/v1/job-templates", s.api(PermView, func(w http.ResponseWriter, r *http.Request) (any, error) {
		list, err := s.store.ListJobTemplates(r.Context())
		out := []apiJobTemplate{}
		for _, t := range list {
			out = append(out, apiJobTemplate{ID: t.ID, Name: t.Name, Description: t.Description, Kind: t.Kind})
		}
		return out, err
	}))
	mux.HandleFunc("POST /api/v1/jobs", s.api(PermJobs, s.handleAPIJobCreate))
}

// handleAPIJobCreate serves POST /api/v1/jobs: a job from a template for
// one agent. Every call is in the audit log, refused ones too.
// apiJobCreateBody is the body of POST /api/v1/jobs: nothing else is
// accepted.
type apiJobCreateBody struct {
	TemplateID int64  `json:"template_id"`
	Name       string `json:"name"`
	AgentID    int64  `json:"agent_id"`
}

func (s *Server) handleAPIJobCreate(w http.ResponseWriter, r *http.Request) (any, error) {
	var in apiJobCreateBody
	out, mail, err := s.apiJobCreate(r, &in)
	result := ""
	switch {
	case err != nil:
		result = "refused: " + err.Error()
	case out["job_id"] != nil:
		result = fmt.Sprintf("job %v", out["job_id"])
	default:
		result = fmt.Sprintf("waits for approval %v", out["approval_id"])
	}
	if out["repeated"] != nil {
		result += " (repeated request, nothing new)"
		delete(out, "repeated")
	}
	name := in.Name
	if len(name) > 100 {
		name = name[:100] + "…"
	}
	s.audit(r, "api.job_create", "template %d, agent %d, name %q: %s", in.TemplateID, in.AgentID, name, result)
	if mail != nil {
		// After apiJobsMu is released: a slow mail server must not hold up
		// every token's requests.
		s.audit(r, "approval.request", "%s: %s", mail.Title(), mail.ObjectName)
		s.mailApproval(r.Context(), *mail)
	}
	if err != nil {
		return nil, err
	}
	return out, nil
}

// apiJobCreate checks and carries out one request; with four-eyes approval
// it returns the approval to announce.
func (s *Server) apiJobCreate(r *http.Request, in *apiJobCreateBody) (map[string]any, *Approval, error) {
	ctx := r.Context()
	// Read first, so a refused call is audited with what it asked for.
	dec := json.NewDecoder(io.LimitReader(r.Body, 64<<10))
	dec.DisallowUnknownFields() // the template decides everything else
	decodeErr := dec.Decode(in)
	c, ok := ctx.Value(apiCallerKey).(apiCaller)
	if !ok || !c.CreateJobs {
		return nil, nil, apiErr(http.StatusForbidden, "this API token may not create jobs: an administrator creates a token with \"May create jobs from job templates\" in the console")
	}
	if decodeErr != nil {
		return nil, nil, apiErr(http.StatusBadRequest, "send {\"template_id\": N, \"agent_id\": N, \"name\": \"...\"} and nothing else")
	}
	in.Name = strings.TrimSpace(in.Name)
	if in.TemplateID <= 0 || in.AgentID <= 0 {
		return nil, nil, apiErr(http.StatusBadRequest, "template_id and agent_id are required")
	}
	if in.Name == "" || len(in.Name) > 100 || !noControlChars(in.Name) {
		return nil, nil, apiErr(http.StatusBadRequest, "name is required: at most 100 characters, no control or invisible formatting characters")
	}
	key := r.Header.Get("Idempotency-Key")
	if len(key) > 200 || strings.ContainsFunc(key, func(r rune) bool { return r < 0x21 || r > 0x7e }) {
		return nil, nil, apiErr(http.StatusBadRequest, "the Idempotency-Key has at most 200 visible ASCII characters")
	}
	// One request at a time: the daily limit, the key and the one job per
	// agent and template are checked and recorded together.
	s.apiJobsMu.Lock()
	defer s.apiJobsMu.Unlock()
	if key != "" {
		q, err := s.store.apiJobRequestByKey(ctx, c.TokenID, key)
		if err != nil {
			return nil, nil, err
		}
		if q != nil {
			if q.TemplateID != in.TemplateID || q.AgentID != in.AgentID || q.Name != in.Name {
				return nil, nil, apiErr(http.StatusConflict, "this Idempotency-Key was used for a different request in the last 24 hours")
			}
			out := map[string]any{"repeated": true}
			if q.JobID != nil {
				out["job_id"] = *q.JobID
			}
			if q.ApprovalID != nil {
				out["approval_id"] = *q.ApprovalID
			}
			return out, nil, nil
		}
	}
	n, err := s.store.apiJobRequestsToday(ctx, c.TokenID)
	if err != nil {
		return nil, nil, err
	}
	if n >= maxAPIJobsPerDay {
		return nil, nil, apiErr(http.StatusTooManyRequests, "this token created %d jobs in the last 24 hours, the most it may", maxAPIJobsPerDay)
	}
	t, err := s.store.GetJobTemplate(ctx, in.TemplateID)
	if errors.Is(err, ErrNotFound) {
		return nil, nil, apiErr(http.StatusNotFound, "job template %d not found", in.TemplateID)
	} else if err != nil {
		return nil, nil, err
	}
	agent, err := s.store.GetAgent(ctx, in.AgentID)
	if errors.Is(err, ErrNotFound) {
		return nil, nil, apiErr(http.StatusNotFound, "agent %d not found", in.AgentID)
	} else if err != nil {
		return nil, nil, err
	}
	if agent.Recovery {
		return nil, nil, apiErr(http.StatusConflict, "%s is a recovery agent: it restores, it gets no backup jobs", agent.Name())
	}
	// The same checks as a job from the console's form, before anything
	// waits for approval.
	j := t.job(agent.ID, in.Name)
	if err := s.store.checkJob(ctx, &j); err != nil {
		return nil, nil, apiErr(http.StatusBadRequest, "%s", err.Error())
	}
	existing, err := s.store.templateJobID(ctx, agent.ID, t.ID)
	if err != nil {
		return nil, nil, err
	}
	if existing != 0 {
		return nil, nil, errTemplateJobExistsAPI(existing)
	}
	q := apiJobRequest{TemplateID: t.ID, AgentID: agent.ID, Name: in.Name}
	if s.store.fourEyes(ctx) {
		// The owner's own name: the owner cannot approve their token's
		// request, and a disabled owner's request cannot be approved.
		b, _ := json.Marshal(apiJobPayload{TemplateID: t.ID, AgentID: agent.ID, Name: in.Name, TokenID: c.TokenID})
		a := Approval{Action: "job.from_template", ObjectID: t.ID, RequestedBy: c.Owner, Payload: b,
			ObjectName: fmt.Sprintf("%s for %s from template %s (%s)", in.Name, agent.Name(), t.Name, currentUser(r).Username)}
		id, err := s.store.requestApproval(ctx, a)
		if errors.Is(err, errAlreadyRequested) {
			return nil, nil, apiErr(http.StatusConflict, "a job from this template for this agent already waits for approval")
		} else if err != nil {
			return nil, nil, err
		}
		q.ApprovalID = &id
		if err := s.store.addAPIJobRequest(ctx, c.TokenID, key, q); err != nil {
			return nil, nil, err
		}
		return map[string]any{"approval_id": id}, &a, nil
	}
	id, err := s.store.createJobFromTemplate(ctx, t, agent.ID, in.Name)
	if errors.Is(err, errTemplateJobExists) {
		existing, _ := s.store.templateJobID(ctx, agent.ID, t.ID)
		return nil, nil, errTemplateJobExistsAPI(existing)
	} else if err != nil {
		return nil, nil, err
	}
	q.JobID = &id
	if err := s.store.addAPIJobRequest(ctx, c.TokenID, key, q); err != nil {
		// The job exists: answer with it. A retry finds it through the
		// job_id of the 409.
		s.log.Error("api: record of a job from a template", "job", id, "err", err)
	}
	return map[string]any{"job_id": id}, nil, nil
}

// executeJobFromTemplate creates the job of an approved job.from_template
// request.
func (s *Server) executeJobFromTemplate(ctx context.Context, a Approval) error {
	var p apiJobPayload
	if err := json.Unmarshal(a.Payload, &p); err != nil {
		return err
	}
	// A token revoked (or no longer allowed) while its request waited
	// creates nothing.
	owner, ok := s.store.tokenMayCreateJobs(ctx, p.TokenID)
	if !ok {
		return errors.New("the API token that asked for the job was revoked or may no longer create jobs")
	}
	if err := s.tokenOwnerFit(ctx, owner); err != nil {
		return err
	}
	t, err := s.store.GetJobTemplate(ctx, a.ObjectID)
	if errors.Is(err, ErrNotFound) {
		return errors.New("the template was deleted")
	} else if err != nil {
		return err
	}
	return s.finishJobFromTemplate(ctx, a, p, t)
}

// tokenOwnerFit checks the owner of a token whose request was approved.
func (s *Server) tokenOwnerFit(ctx context.Context, owner User) error {
	if err := s.ssoTokenStopped(ctx, owner); err != nil {
		return err
	}
	// The same checks as the API's sign-in at request time (api()): the
	// directory, not the last sign-in, decides an LDAP owner's role.
	if owner.Source == "ldap" {
		role, err := s.checkLDAPToken(ctx, owner)
		if err != nil {
			return err
		}
		if !roleCan(role, PermJobs) || !roleCan(role, PermUsers) {
			return errors.New("the API token's owner is no longer an administrator in the directory")
		}
	}
	if s.tokenNeeds2FA(ctx, owner) {
		return errors.New("the API token's owner must set up two-factor authentication first")
	}
	return nil
}

func (s *Server) finishJobFromTemplate(ctx context.Context, a Approval, p apiJobPayload, t JobTemplate) error {
	if agent, err := s.store.GetAgent(ctx, p.AgentID); err != nil || agent.Recovery {
		return errors.New("the agent was removed")
	}
	id, err := s.store.createJobFromTemplate(ctx, t, p.AgentID, p.Name)
	if err != nil {
		return err
	}
	// The job exists: a failed link must not mark the approval failed.
	if _, err := s.store.db.Exec(ctx, `UPDATE api_job_requests SET job_id=$1 WHERE approval_id=$2`, id, a.ID); err != nil {
		s.log.Error("approval: link the job from a template", "approval", a.ID, "job", id, "err", err)
	}
	return nil
}

// ---- console pages

// handleJobTemplates serves GET /job-templates.
func (s *Server) handleJobTemplates(w http.ResponseWriter, r *http.Request, user string) {
	list, err := s.store.ListJobTemplates(r.Context())
	if err != nil {
		s.serverError(w, err)
		return
	}
	s.render(w, r, "jobtemplates", pageData{Title: "Job templates", Nav: "jobs", User: user, Data: map[string]any{"Templates": list}})
}

// handleJobTemplateCreate serves POST /jobs/{id}/template: "Save as
// template" on the job page. Jobs made from the template through the API
// get its storage and retention, so it is confirmed like creating a user.
func (s *Server) handleJobTemplateCreate(w http.ResponseWriter, r *http.Request, _ string) {
	id, _ := pathID(r)
	back := fmt.Sprintf("/jobs/%d", id)
	j, err := s.store.GetJob(r.Context(), id)
	if err != nil {
		redirectErr(w, r, "/jobs", errors.New("job not found"))
		return
	}
	t, err := templateFromJob(j, r.FormValue("name"), r.FormValue("description"))
	if err != nil {
		redirectErr(w, r, back, err)
		return
	}
	if err := s.confirmAdmin(r); err != nil {
		redirectErr(w, r, back, err)
		return
	}
	t.CreatedBy = currentUser(r).Username
	tid, err := s.store.CreateJobTemplate(r.Context(), t)
	if err != nil {
		redirectErr(w, r, back, err)
		return
	}
	s.audit(r, "job_template.create", "#%d %q from job #%d %s", tid, t.Name, j.ID, j.Name)
	redirectMsg(w, r, "/job-templates", "Template saved.")
}

// handleJobTemplateDelete serves POST /job-templates/{id}/delete; the jobs
// made from it stay.
func (s *Server) handleJobTemplateDelete(w http.ResponseWriter, r *http.Request, _ string) {
	id, _ := pathID(r)
	t, err := s.store.GetJobTemplate(r.Context(), id)
	if err == nil {
		err = s.store.DeleteJobTemplate(r.Context(), id)
	}
	if err != nil {
		redirectErr(w, r, "/job-templates", errors.New("template not found"))
		return
	}
	s.audit(r, "job_template.delete", "#%d %q", id, t.Name)
	redirectMsg(w, r, "/job-templates", "Template deleted.")
}

// handleTokenCreateJobsOff serves POST /account/tokens/{id}/create-jobs-off:
// the owner or an administrator stops a token from creating jobs (turning
// it on is only possible when an administrator creates a token).
func (s *Server) handleTokenCreateJobsOff(w http.ResponseWriter, r *http.Request, _ string) {
	me := currentUser(r)
	id, _ := pathID(r)
	owner := me.ID
	if me.Can(string(PermUsers)) {
		owner = 0
	}
	back := "/account#tokens"
	if strings.HasPrefix(r.FormValue("back"), "/users") {
		back = "/users"
	}
	if err := s.store.SetTokenCreateJobsOff(r.Context(), id, owner); err != nil {
		redirectErr(w, r, back, errors.New("token not found"))
		return
	}
	s.audit(r, "api_token.create_jobs_off", "token %d", id)
	redirectMsg(w, r, back, "The token can no longer create jobs.")
}
