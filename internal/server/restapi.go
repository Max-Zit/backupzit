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
)

// REST API for scripts, RMM and monitoring tools:
//
//	Authorization: Bearer bzt_...
//
// Tokens belong to a user and carry a role no higher than the user's.

// APIToken is a user's API token (the secret is shown only at creation).
type APIToken struct {
	ID        int64
	UserID    int64
	Username  string
	Name      string
	Role      string
	CreatedAt time.Time
	LastUsed  *time.Time
	ExpiresAt *time.Time
	// CreateJobs: the token may create jobs from job templates (0.79); off
	// by default, set by an administrator.
	CreateJobs bool
	// Scope narrows the role: "" or scopeActions (tokenscope.go).
	Scope string
	// OwnerSeen is the owner's last sign-in. StopsAt and Stopped: the token
	// of a single sign-on user stops without a sign-in (tokenStops).
	OwnerSeen   time.Time
	ownerSource string
	StopsAt     *time.Time
	Stopped     bool
	// OtherProvider: it stopped because the identity provider was exchanged.
	OtherProvider bool
}

func (t APIToken) RoleName() string {
	if t.Scope == scopeActions {
		return "Actions for FullZit"
	}
	return roleTitle(t.Role)
}

func (t APIToken) Expired() bool { return t.ExpiresAt != nil && time.Now().After(*t.ExpiresAt) }

var roleRank = map[string]int{"viewer": 1, "restore": 2, "operator": 3, "admin": 4}

// maxDirectoryTokenDays is the longest expiry of an API token of an LDAP or
// single sign-on user.
const maxDirectoryTokenDays = 365

func (s *Store) CreateAPIToken(ctx context.Context, owner User, name, role string, days int) (string, error) {
	return s.createAPIToken(ctx, owner, name, role, days, "", false)
}

// createAPIToken makes a token; createJobs lets it create jobs from job
// templates (the caller checks that an administrator asked for it).
func (s *Store) createAPIToken(ctx context.Context, owner User, name, role string, days int, scope string, createJobs bool) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 100 {
		return "", errors.New("give the token a name (e.g. the tool that uses it)")
	}
	if _, ok := roleByKey(role); !ok {
		return "", errors.New("choose a role")
	}
	if roleRank[role] > roleRank[owner.Role] {
		return "", errors.New("a token cannot have more rights than your own role")
	}
	if days < 0 || days > 3650 {
		return "", errors.New("expiry must be 0 (never) to 3650 days")
	}
	if (owner.Source == "ldap" || owner.Source == "sso") && (days == 0 || days > maxDirectoryTokenDays) {
		// Directory and single sign-on accounts are not checked against
		// the directory when a token is used: the token must end by itself.
		return "", fmt.Errorf("tokens of directory (LDAP) and single sign-on users must expire within %d days", maxDirectoryTokenDays)
	}
	var exp *time.Time
	if days > 0 {
		t := time.Now().AddDate(0, 0, days)
		exp = &t
	}
	tok := "bzt_" + randomToken(30)
	_, err := s.db.Exec(ctx, `INSERT INTO api_tokens(user_id, name, token_hash, role, expires_at, may_create_jobs, scope) VALUES($1,$2,$3,$4,$5,$6,$7)`,
		owner.ID, name, hashToken(tok), role, exp, createJobs, scope)
	return tok, err
}

func (s *Store) ListAPITokens(ctx context.Context, userID int64) ([]APIToken, error) {
	rows, err := s.db.Query(ctx, `SELECT t.id, t.user_id, u.username, t.name, t.role, t.created_at, t.last_used_at, t.expires_at, t.may_create_jobs, t.scope, u.source, GREATEST(u.last_login_at, u.created_at)
		FROM api_tokens t JOIN users u ON u.id=t.user_id WHERE ($1::bigint=0 OR t.user_id=$1) ORDER BY t.created_at DESC`, userID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (APIToken, error) {
		var t APIToken
		err := r.Scan(&t.ID, &t.UserID, &t.Username, &t.Name, &t.Role, &t.CreatedAt, &t.LastUsed, &t.ExpiresAt, &t.CreateJobs, &t.Scope, &t.ownerSource, &t.OwnerSeen)
		return t, err
	})
}

func (s *Store) DeleteAPIToken(ctx context.Context, id, userID int64) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := lockConnections(ctx, tx); err != nil {
		return err
	}
	ct, err := tx.Exec(ctx, `DELETE FROM api_tokens WHERE id=$1 AND ($2::bigint=0 OR user_id=$2)`, id, userID)
	if err != nil {
		return err
	}
	if ct.RowsAffected() == 0 {
		return ErrNotFound
	}
	if err := deleteOrphanTokens(ctx, tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// apiCaller is the token of an API request: its ID, the owner's own user
// name and whether it may create jobs from templates.
type apiCaller struct {
	TokenID    int64
	Owner      string
	CreateJobs bool
	// Scope narrows the token (tokenscope.go).
	Scope string
	// Actions: the scope is scopeActions and the owner may use it.
	Actions bool
	// ConnectionID: the token belongs to a FullZit connection (connect.go).
	ConnectionID *int64
	// RestoreFiles, RestoreOther and RestoreAsk: filerestoreapi.go.
	RestoreFiles, RestoreOther, RestoreAsk bool
}

// tokenUser authenticates an API token; the returned user carries the
// token's role.
func (s *Store) tokenUser(ctx context.Context, token string) (User, string, apiCaller, error) {
	if !strings.HasPrefix(token, "bzt_") {
		return User{}, "", apiCaller{}, ErrNotFound
	}
	var role, name string
	var c apiCaller
	u, err := scanUserWith(s.db.QueryRow(ctx, `UPDATE api_tokens t SET last_used_at=now() FROM users u
		WHERE u.id=t.user_id AND t.token_hash=$1 AND NOT u.disabled AND (t.expires_at IS NULL OR t.expires_at > now())
		AND (t.connection_id IS NULL OR u.role='admin' AND EXISTS (SELECT 1 FROM fullzit_connections c WHERE c.id=t.connection_id))
		RETURNING `+prefixed("u.", userCols)+`, t.role, t.name, t.id, t.may_create_jobs, t.scope, t.connection_id, t.restore_files, t.restore_other, t.restore_ask`, hashToken(token)),
		&role, &name, &c.TokenID, &c.CreateJobs, &c.Scope, &c.ConnectionID, &c.RestoreFiles, &c.RestoreOther, &c.RestoreAsk)
	if err != nil {
		return User{}, "", apiCaller{}, err
	}
	c.Owner = u.Username
	// Letting a token create jobs is an administrator's choice: it holds
	// only while the owner still is one.
	c.CreateJobs = c.CreateJobs && roleCan(u.Role, PermUsers)
	c.RestoreFiles = c.RestoreFiles && c.ConnectionID != nil && roleCan(u.Role, PermUsers)
	c.RestoreOther = c.RestoreOther && c.RestoreFiles
	// The token's role, but never more than the user currently has.
	if roleRank[role] < roleRank[u.Role] {
		u.Role = role
	}
	return u, fmt.Sprintf("%s (token %q)", u.Username, name), c, nil
}

func prefixed(p, cols string) string {
	parts := strings.Split(cols, ",")
	for i, c := range parts {
		parts[i] = p + strings.TrimSpace(c)
	}
	return strings.Join(parts, ", ")
}

func scanUserWith(r pgx.Row, extra ...any) (User, error) {
	var u User
	dest := append([]any{&u.ID, &u.Username, &u.DisplayName, &u.Email, &u.Role, &u.Source, &u.Disabled, &u.LastLogin, &u.CreatedAt, &u.TwoFactor}, extra...)
	return u, notFound(r.Scan(dest...))
}

// ---- HTTP

type apiHandler func(w http.ResponseWriter, r *http.Request) (any, error)

type apiError struct {
	code int
	msg  string
	// extra: more fields next to "error", for an answer the client can
	// recover from (the job that already exists); nil for most errors.
	extra map[string]any
}

func (e apiError) Error() string { return e.msg }

func apiErr(code int, format string, a ...any) error {
	return apiError{code: code, msg: fmt.Sprintf(format, a...)}
}

// api authenticates a token and checks perm; responses are JSON.
func (s *Server) api(perm Perm, h apiHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if wait := s.guard.Blocked(r, ""); wait > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too many failed sign-ins from this address"})
			return
		}
		token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		u, who, caller, err := s.store.tokenUser(r.Context(), strings.TrimSpace(token))
		if err != nil {
			s.guard.Fail(r, "", "API token sign-ins")
			time.Sleep(300 * time.Millisecond)
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "missing, invalid or expired API token"})
			return
		}
		if err := s.ssoTokenStopped(r.Context(), u); err != nil {
			// The token itself is right: not a failed sign-in, which would
			// block the address of the tool that uses it.
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": err.Error()})
			return
		}
		if u.Source == "ldap" {
			// Not a sign-in: the directory decides whether the account
			// still exists and which role it has now (B8).
			role, err := s.checkLDAPToken(r.Context(), u)
			if err != nil {
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": err.Error()})
				return
			}
			if caller.ConnectionID != nil && !roleCan(role, PermUsers) {
				// A FullZit connection ends with its approver's role.
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "the administrator who allowed this connection no longer is one"})
				return
			}
			if roleRank[role] < roleRank[u.Role] {
				u.Role = role
			}
			// The directory's role, not the last sign-in's, decides
			// whether the owner still is an administrator.
			caller.CreateJobs = caller.CreateJobs && roleCan(role, PermUsers)
			caller.RestoreFiles = caller.RestoreFiles && roleCan(role, PermUsers)
		}
		if s.tokenNeeds2FA(r.Context(), u) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "two-factor authentication is required for this account: set it up in the console first"})
			return
		}
		caller.Actions = caller.Scope == scopeActions && roleCan(u.Role, PermJobs)
		u, ok := scopedUser(u, caller, perm, r)
		if !ok {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "this token may only read, and run, test, check, enable and disable jobs"})
			return
		}
		if !u.Can(string(perm)) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "the token's role does not allow this"})
			return
		}
		u.Username = who
		ctx := context.WithValue(r.Context(), userCtxKey, &u)
		r = r.WithContext(context.WithValue(ctx, apiCallerKey, caller))
		v, err := h(w, r)
		if err != nil {
			var ae apiError
			switch {
			case errors.As(err, &ae) && ae.extra != nil:
				out := map[string]any{"error": ae.msg}
				for k, v := range ae.extra {
					out[k] = v
				}
				writeJSON(w, ae.code, out)
			case errors.As(err, &ae):
				writeJSON(w, ae.code, map[string]string{"error": ae.msg})
			case errors.Is(err, ErrNotFound):
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
			case errors.Is(err, ErrRunActive):
				writeJSON(w, http.StatusConflict, map[string]string{"error": "a run of this job is already queued or running"})
			default:
				s.log.Error("api", "path", r.URL.Path, "err", err)
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
			}
			return
		}
		if _, done := v.(answered); done {
			return
		}
		code := http.StatusOK
		if r.Method == http.MethodPost {
			code = http.StatusAccepted
		}
		writeJSON(w, code, v)
	}
}

// JSON shapes (stable field names, independent of internal structs).

type apiAgent struct {
	ID       int64  `json:"id"`
	Hostname string `json:"hostname"`
	// Name is the name shown in the console (display name, else hostname).
	Name        string     `json:"name"`
	DisplayName string     `json:"display_name"`
	Tags        []string   `json:"tags"`
	OS          string     `json:"os"`
	Version     string     `json:"version"`
	Online      bool       `json:"online"`
	LastSeen    *time.Time `json:"last_seen"`
	Recovery    bool       `json:"recovery"`
	LocalIPs    []string   `json:"local_ips"`
	SeenFrom    string     `json:"seen_from"`
	Enrolled    time.Time  `json:"enrolled"`
	MaxRuns     int        `json:"max_runs"`
	// Missing: not seen for longer than MissingAfterMinutes, the agent's
	// own threshold (15 by default, 0 never; #84). Status.ok counts these.
	Missing             bool `json:"missing"`
	MissingAfterMinutes int  `json:"missing_after_minutes"`
	// UserMode: a Linux agent run without root (#161).
	UserMode bool `json:"user_mode"`
}

type apiJob struct {
	ID           int64      `json:"id"`
	Name         string     `json:"name"`
	Kind         string     `json:"kind"`
	AgentID      int64      `json:"agent_id"`
	Agent        string     `json:"agent"`
	TargetID     int64      `json:"target_id"`
	Target       string     `json:"target"`
	Enabled      bool       `json:"enabled"`
	Schedule     string     `json:"schedule"`
	NextRun      *time.Time `json:"next_run"`
	LastStatus   string     `json:"last_status"`
	LastFinished *time.Time `json:"last_finished"`
	Paths        []string   `json:"paths,omitempty"`
	SourceJobID  *int64     `json:"source_job_id,omitempty"`
	// RetentionPaused: retention is paused after a suspicious backup (of a
	// copy job: also while its source job's is); the job's backups remove
	// nothing until someone reviews it in the console.
	RetentionPaused bool `json:"retention_paused"`
	// RPO: the objective in hours, whether it is met and the newest good
	// backup.
	RPOHours       int        `json:"rpo_hours,omitempty"`
	RPOMet         *bool      `json:"rpo_met,omitempty"`
	LastGoodBackup *time.Time `json:"last_good_backup,omitempty"`
	// LastTest is the newest finished restore test of the job (null: never
	// tested), for "restore tested within N days" in FullZit (0.79).
	LastTest *apiLastTest `json:"last_test"`
}

type apiRun struct {
	ID   int64  `json:"id"`
	Kind string `json:"kind"`
	// Category groups the kinds: backup, restore_test, check, restore or
	// other (0.79).
	Category   string          `json:"category"`
	Status     string          `json:"status"`
	Trigger    string          `json:"trigger"`
	AgentID    int64           `json:"agent_id"`
	Agent      string          `json:"agent"`
	JobID      *int64          `json:"job_id"`
	Job        string          `json:"job"`
	QueuedAt   time.Time       `json:"queued_at"`
	StartedAt  *time.Time      `json:"started_at"`
	FinishedAt *time.Time      `json:"finished_at"`
	DurationS  int             `json:"duration_s"`
	Snapshot   string          `json:"snapshot,omitempty"`
	Message    string          `json:"message,omitempty"`
	Errors     []string        `json:"errors,omitempty"`
	Stats      json.RawMessage `json:"stats,omitempty"`
	Suspicious string          `json:"suspicious,omitempty"`
	Expired    bool            `json:"expired"`
	// Commands: outcome and output of the commands before and after a backup.
	Commands json.RawMessage `json:"commands,omitempty"`
	// RestoredTo is the folder a restore over the API made (0.84).
	RestoredTo string `json:"restored_to,omitempty"`
	// Progress of a running run, once its agent reports it (0.72).
	Progress *apiProgress `json:"progress,omitempty"`
}

// apiProgress is how far a running run is: the same figures as the run page.
type apiProgress struct {
	Stage string `json:"stage"`
	// Unit is what done and total count: bytes, or packs for a data check
	// or repair; total is left out while not known.
	Unit    string `json:"unit"`
	Done    uint64 `json:"done"`
	Total   uint64 `json:"total,omitempty"`
	Percent *int   `json:"percent,omitempty"`
	// Estimated: percent and seconds_left of a file backup are estimated
	// from its previous backup.
	Estimated bool `json:"estimated,omitempty"`
	// Count is the files done so far (items for Microsoft 365, count_unit).
	Count     uint64 `json:"count,omitempty"`
	CountUnit string `json:"count_unit,omitempty"`
	// SpeedPerS is unit per second over the last minutes.
	SpeedPerS   uint64 `json:"speed_per_s,omitempty"`
	SecondsLeft *int64 `json:"seconds_left,omitempty"`
	// Step is the agent's own step name ("locks", "copy-plan", "copy") with
	// its count; vm, vms_done and vms_total for VM backups.
	Step      string `json:"step,omitempty"`
	StepDone  uint64 `json:"step_done,omitempty"`
	StepTotal uint64 `json:"step_total,omitempty"`
	VM        string `json:"vm,omitempty"`
	VMsDone   int    `json:"vms_done,omitempty"`
	VMsTotal  int    `json:"vms_total,omitempty"`
	// StalledMinutes: a copy has moved no data for this long while its
	// agent still reports.
	StalledMinutes int       `json:"stalled_minutes,omitempty"`
	ReportedAt     time.Time `json:"reported_at"`
}

// apiProgressOf is the progress of a running run for the REST API, nil
// while there is none.
func (s *Server) apiProgressOf(ctx context.Context, r Run) *apiProgress {
	f, ok := s.progressFigures(ctx, r)
	if !ok {
		return nil
	}
	p := &apiProgress{Stage: f.Stage, Unit: f.Unit, Done: f.Done, Total: f.Total, Estimated: f.Estimated,
		Count: f.Count, Step: f.Step, StepDone: f.StepDone, StepTotal: f.StepTotal,
		VM: f.VM, VMsDone: f.VMsDone, VMsTotal: f.VMsTotal, StalledMinutes: int(f.Stalled.Minutes()), ReportedAt: f.Reported}
	if f.Count > 0 {
		p.CountUnit = f.CountUnit
	}
	if f.Percent >= 0 {
		pc := f.Percent
		p.Percent = &pc
	}
	if f.Rate > 0 {
		p.SpeedPerS = uint64(f.Rate)
	}
	if f.HasLeft {
		left := int64(f.Left.Seconds())
		p.SecondsLeft = &left
	}
	return p
}

func toAPIAgent(a Agent) apiAgent {
	tags := a.Tags
	if tags == nil {
		tags = []string{}
	}
	return apiAgent{ID: a.ID, Hostname: a.Hostname, Name: a.Name(), DisplayName: a.DisplayName, Tags: tags, OS: a.OS + "/" + a.Arch, Version: a.Version, Online: a.Online(),
		LastSeen: a.LastSeen, Recovery: a.Recovery, LocalIPs: a.LocalIPs, SeenFrom: a.RemoteAddr, Enrolled: a.EnrolledAt, MaxRuns: max(a.MaxRuns, 1),
		Missing: a.Missing(time.Now()), MissingAfterMinutes: int(a.MissingThreshold() / time.Minute), UserMode: a.UserMode}
}

func toAPIJob(j Job) apiJob {
	x := apiJob{ID: j.ID, Name: j.Name, Kind: j.Kind, AgentID: j.AgentID, Agent: j.Hostname, TargetID: j.TargetID, Target: j.TargetName,
		Enabled: j.Enabled, Schedule: DescribeSchedule(j.Schedule), LastStatus: deref(j.LastStatus), LastFinished: j.LastFinished,
		Paths: j.Paths, SourceJobID: j.SourceJobID, RetentionPaused: j.RetentionHold}
	if j.Enabled {
		if n := NextRun(j.Schedule, time.Now()); !n.IsZero() {
			x.NextRun = &n
		}
	}
	return x
}

// toAPIRunJSON is a run for the REST API; without withCommands (a token
// whose role may not see the commands) without their output (S22).
func toAPIRunJSON(r Run, withCommands bool) apiRun {
	if !withCommands {
		r = r.withoutCommandOutput()
	}
	return apiRun{ID: r.ID, Kind: r.Kind, RestoredTo: r.RestoredTo(), Category: runCategory(r.Kind), Status: r.Status, Trigger: r.Trigger, AgentID: r.AgentID, Agent: r.Hostname,
		JobID: r.JobID, Job: deref(r.JobName), QueuedAt: r.QueuedAt, StartedAt: r.StartedAt, FinishedAt: r.FinishedAt,
		DurationS: int(r.Duration().Seconds()), Snapshot: r.SnapshotID, Message: r.Message, Errors: r.Errors,
		Stats: r.Stats, Suspicious: r.Anomaly, Expired: r.Expired, Commands: r.Commands}
}

func pathInt(r *http.Request, name string) (int64, error) {
	id, err := strconv.ParseInt(r.PathValue(name), 10, 64)
	if err != nil {
		return 0, apiErr(http.StatusBadRequest, "invalid %s", name)
	}
	return id, nil
}

func (s *Server) registerAPI(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/zit/info", s.handleZitInfo)
	mux.HandleFunc("GET /api/v1/connect", s.handleConnectVersion)
	mux.HandleFunc("POST /api/v1/connect/token", s.handleConnectToken)
	mux.HandleFunc("DELETE /api/v1/connect", s.api(PermView, s.handleConnectEnd))
	mux.HandleFunc("GET /api/v1/status", s.api(PermView, func(w http.ResponseWriter, r *http.Request) (any, error) {
		sum, err := s.store.Summary(r.Context())
		if err != nil {
			return nil, err
		}
		// agents_online stays the factual count; ok depends on the agents
		// that count as missing, each by its own threshold (#84).
		agents, err := s.store.ListAgents(r.Context())
		missing := missingAgents(agents, s.clock())
		return map[string]any{"version": s.Version, "agents": sum.Agents, "agents_online": sum.AgentsOnline, "agents_missing": missing, "jobs": sum.Jobs,
			"storage_targets": sum.Targets, "runs_24h": sum.Runs24h, "failed_24h": sum.Failed24h, "warnings_24h": sum.Warning24h,
			"active_runs": sum.Running, "suspicious_unreviewed": sum.Suspicious,
			"ok": sum.Failed24h == 0 && sum.Suspicious == 0 && missing == 0}, err
	}))
	mux.HandleFunc("GET /api/v1/agents", s.api(PermView, func(w http.ResponseWriter, r *http.Request) (any, error) {
		list, err := s.store.ListAgents(r.Context())
		out := []apiAgent{}
		for _, a := range list {
			out = append(out, toAPIAgent(a))
		}
		return out, err
	}))
	mux.HandleFunc("GET /api/v1/jobs", s.api(PermView, func(w http.ResponseWriter, r *http.Request) (any, error) {
		list, err := s.store.ListJobs(r.Context())
		cov := s.coverageMap(r.Context())
		tests, terr := s.store.lastRestoreTests(r.Context(), 0)
		if terr != nil {
			return nil, terr
		}
		held := map[int64]bool{}
		for _, j := range list {
			held[j.ID] = j.RetentionHold
		}
		out := []apiJob{}
		for _, j := range list {
			x := toAPIJob(j)
			x.RetentionPaused = x.RetentionPaused || j.Kind == JobCopy && j.SourceJobID != nil && held[*j.SourceJobID]
			x.LastTest = tests[j.ID]
			out = append(out, withRPO(x, j, cov[j.ID]))
		}
		return out, err
	}))
	mux.HandleFunc("GET /api/v1/jobs/{id}", s.api(PermView, func(w http.ResponseWriter, r *http.Request) (any, error) {
		id, err := pathInt(r, "id")
		if err != nil {
			return nil, err
		}
		j, err := s.store.GetJob(r.Context(), id)
		if err != nil {
			return nil, err
		}
		x := toAPIJob(j)
		if j.Kind == JobCopy && j.SourceJobID != nil {
			if src, err := s.store.GetJob(r.Context(), *j.SourceJobID); err == nil && src.RetentionHold {
				x.RetentionPaused = true
			}
		}
		tests, err := s.store.lastRestoreTests(r.Context(), j.ID)
		if err != nil {
			return nil, err
		}
		x.LastTest = tests[j.ID]
		return withRPO(x, j, s.coverageMap(r.Context())[j.ID]), nil
	}))
	mux.HandleFunc("POST /api/v1/jobs/{id}/run", s.api(PermRun, func(w http.ResponseWriter, r *http.Request) (any, error) {
		id, err := pathInt(r, "id")
		if err != nil {
			return nil, err
		}
		if _, err := s.store.GetJob(r.Context(), id); err != nil {
			return nil, err
		}
		// chain=false runs the job only: the jobs chained after it do not
		// follow this backup (#165).
		queue, note := s.store.QueueBackup, ""
		if v := r.URL.Query().Get("chain"); v != "" {
			chain, err := strconv.ParseBool(v)
			if err != nil {
				return nil, apiErr(http.StatusBadRequest, "chain must be true or false")
			}
			if !chain {
				queue, note = s.store.QueueBackupOnly, ", without the chained jobs"
			}
		}
		rid, err := queue(r.Context(), id, "api")
		if err != nil {
			return nil, err
		}
		s.audit(r, "api.job_run", "job %d, run %d%s", id, rid, note)
		return map[string]int64{"run_id": rid}, nil
	}))
	mux.HandleFunc("POST /api/v1/jobs/{id}/test", s.api(PermRun, func(w http.ResponseWriter, r *http.Request) (any, error) {
		id, err := pathInt(r, "id")
		if err != nil {
			return nil, err
		}
		rid, err := s.store.QueueRestoreTest(r.Context(), id, "api")
		if err != nil && !errors.Is(err, ErrRunActive) && !errors.Is(err, ErrNotFound) {
			return nil, apiErr(http.StatusConflict, "%s", err.Error())
		}
		if err != nil {
			return nil, err
		}
		s.audit(r, "api.job_test", "job %d, run %d", id, rid)
		return map[string]int64{"run_id": rid}, nil
	}))
	// A data check of the storage with the job's backups, as "Check data"
	// on the job page.
	mux.HandleFunc("POST /api/v1/jobs/{id}/check", s.api(PermRun, func(w http.ResponseWriter, r *http.Request) (any, error) {
		id, err := pathInt(r, "id")
		if err != nil {
			return nil, err
		}
		if _, err := s.store.GetJob(r.Context(), id); err != nil {
			return nil, err
		}
		rid, err := s.store.QueueRepoCheck(r.Context(), id, "api")
		if err != nil {
			return nil, apiErr(http.StatusConflict, "%s", err.Error())
		}
		s.audit(r, "api.job_check", "job %d, run %d", id, rid)
		return map[string]int64{"run_id": rid}, nil
	}))
	mux.HandleFunc("GET /api/v1/runs", s.api(PermView, func(w http.ResponseWriter, r *http.Request) (any, error) {
		q := r.URL.Query()
		job, _ := strconv.ParseInt(q.Get("job"), 10, 64)
		agent, _ := strconv.ParseInt(q.Get("agent"), 10, 64)
		limit := 100
		if v := q.Get("limit"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 {
				return nil, apiErr(http.StatusBadRequest, "limit must be a number from 1 to 1000")
			}
			limit = min(n, 1000)
		}
		st := q.Get("status")
		if st != "" && !slices.Contains(runStatuses, st) {
			return nil, apiErr(http.StatusBadRequest, "unknown status %q", st)
		}
		list, err := s.store.ListRuns(r.Context(), RunFilter{JobID: job, AgentID: agent, Status: st, Limit: limit})
		out := []apiRun{}
		for _, x := range list {
			a := toAPIRunJSON(x, canCommands(r))
			a.Progress = s.apiProgressOf(r.Context(), x)
			out = append(out, a)
		}
		return out, err
	}))
	mux.HandleFunc("GET /api/v1/runs/{id}", s.api(PermView, func(w http.ResponseWriter, r *http.Request) (any, error) {
		id, err := pathInt(r, "id")
		if err != nil {
			return nil, err
		}
		x, err := s.store.GetRun(r.Context(), id)
		if err != nil {
			return nil, err
		}
		a := toAPIRunJSON(x, canCommands(r))
		a.Progress = s.apiProgressOf(r.Context(), x)
		return a, nil
	}))
	mux.HandleFunc("POST /api/v1/runs/{id}/cancel", s.api(PermRun, func(w http.ResponseWriter, r *http.Request) (any, error) {
		id, err := pathInt(r, "id")
		if err != nil {
			return nil, err
		}
		queued, err := s.cancelRun(r, id)
		if errors.Is(err, errNotCancellable) {
			return nil, apiErr(http.StatusConflict, "%s", err.Error())
		} else if err != nil {
			return nil, err
		}
		state := "stopping"
		if queued {
			state = "cancelled"
		}
		return map[string]any{"run_id": id, "state": state}, nil
	}))
	mux.HandleFunc("GET /api/v1/report", s.api(PermView, func(w http.ResponseWriter, r *http.Request) (any, error) {
		rep, err := s.reportFromRequest(r)
		if err != nil {
			return nil, apiErr(http.StatusBadRequest, "%s", err.Error())
		}
		jobs := []map[string]any{}
		for _, j := range rep.Jobs {
			jobs = append(jobs, map[string]any{"job_id": j.JobID, "job": j.Name, "agent": j.Hostname, "runs": j.Runs,
				"success": j.Success, "warning": j.Warning, "failed": j.Failed, "success_rate": j.SuccessRate,
				"last_status": j.LastStatus, "last_good_backup": j.LastSuccess, "uploaded_bytes": j.BytesStored,
				"restore_test": j.LastTest, "restore_test_at": j.LastTestAt})
		}
		return map[string]any{"from": rep.Period.From, "to": rep.Period.To, "label": rep.Period.Label, "scope": rep.Scope(),
			"tag": rep.Tag, "note": rep.NoteIn(languages[0]),
			"backups": rep.Backups, "success": rep.Success, "warning": rep.Warning, "failed": rep.Failed,
			"success_rate": rep.SuccessRate, "read_bytes": rep.BytesRead, "uploaded_bytes": rep.BytesStored,
			"restores": rep.Restores, "restore_tests": rep.Tests, "restore_tests_failed": rep.TestsFailed,
			"suspicious": rep.Suspicious, "jobs": jobs}, nil
	}))
	mux.HandleFunc("GET /api/v1/targets", s.api(PermView, func(w http.ResponseWriter, r *http.Request) (any, error) {
		list, err := s.store.ListTargets(r.Context())
		out := []map[string]any{}
		for _, t := range list { // no credentials
			out = append(out, map[string]any{"id": t.ID, "name": t.Name, "kind": t.Kind, "location": t.URL,
				"encrypted": t.Encrypted, "immutable_days": t.S3LockDays, "agents_only": t.AgentsOnly, "uploads": t.UploadCount()})
		}
		return out, err
	}))
	s.registerAPIMore(mux)
	s.registerAPIJobTemplates(mux)
}

// ---- token management pages (My account)

func (s *Server) handleTokenCreate(w http.ResponseWriter, r *http.Request, user string) {
	me := currentUser(r)
	// A lasting token is like a new sign-in: a stolen session must not
	// mint one (same confirmation as creating a user).
	if err := s.confirmAdmin(r); err != nil {
		redirectErr(w, r, "/account#tokens", err)
		return
	}
	// A token must not get around required two-factor authentication
	// (security review B2): set it up first.
	if !me.TwoFactor && s.sessionSettings(r.Context()).mustUse2FA(me) {
		redirectErr(w, r, "/account/2fa", errors.New("set up two-factor authentication first: it is required for your account"))
		return
	}
	// Creating jobs from templates (0.79) is an administrator's choice, for
	// a token whose role manages jobs; confirmed above with the token.
	createJobs := r.FormValue("create_jobs") == "on"
	if createJobs && !me.Can(string(PermUsers)) {
		redirectErr(w, r, "/account#tokens", errors.New("only an administrator can let a token create jobs"))
		return
	}
	role, scope := r.FormValue("role"), ""
	if role == roleChoiceActions {
		role, scope = "operator", scopeActions
	}
	if createJobs && !roleCan(role, PermJobs) {
		redirectErr(w, r, "/account#tokens", errors.New("a token that creates jobs needs the operator or administrator role"))
		return
	}
	days, _ := strconv.Atoi(r.FormValue("days"))
	tok, err := s.store.createAPIToken(r.Context(), *me, r.FormValue("name"), role, days, scope, createJobs)
	if err != nil {
		redirectErr(w, r, "/account#tokens", err)
		return
	}
	note := ""
	if scope != "" {
		note = ", only " + scope
	}
	if createJobs {
		note += ", may create jobs from templates"
	}
	s.audit(r, "api_token.create", "%q, role %s%s", r.FormValue("name"), role, note)
	s.renderAccount(w, r, user, tok)
}

func (s *Server) handleTokenDelete(w http.ResponseWriter, r *http.Request, _ string) {
	me := currentUser(r)
	id, _ := pathID(r)
	owner := me.ID
	if me.Can(string(PermUsers)) {
		owner = 0 // administrators may revoke any token
	}
	if err := s.store.DeleteAPIToken(r.Context(), id, owner); err != nil {
		redirectErr(w, r, "/account#tokens", errors.New("token not found"))
		return
	}
	s.audit(r, "api_token.delete", "token %d", id)
	back := "/account#tokens"
	if strings.HasPrefix(r.FormValue("back"), "/users") {
		back = "/users"
	}
	redirectMsg(w, r, back, "API token revoked.")
}

// withRPO adds the RPO standing of a job.
func withRPO(x apiJob, j Job, c *JobCoverage) apiJob {
	st := rpoState(j, c, time.Now())
	x.LastGoodBackup = st.LastGood
	if st.Hours > 0 {
		met := !st.Missed
		x.RPOHours, x.RPOMet = st.Hours, &met
	}
	return x
}

// tokenNeeds2FA reports a token of an account that must use two-factor
// authentication but has not set it up (B2): such tokens answer 403 until it
// is set up. The account's own role decides, not the token's.
func (s *Server) tokenNeeds2FA(ctx context.Context, u User) bool {
	if u.TwoFactor {
		return false
	}
	set := s.sessionSettings(ctx)
	if set.Require2FA == "" {
		return false
	}
	acct := u
	if err := s.store.db.QueryRow(ctx, `SELECT role FROM users WHERE id=$1`, u.ID).Scan(&acct.Role); err != nil {
		return true // unknown: refuse rather than let the token through
	}
	return set.mustUse2FA(&acct)
}
