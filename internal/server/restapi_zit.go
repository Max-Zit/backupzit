package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/max-zit/backupzit/internal/api"
)

// The shared "Zit API" additions FullZit reads (0.79): instance identity
// with feature flags, the last restore test per job, and a category for
// runs. All read only; nothing here returns a secret.

// zitFeatures are the optional API features this console has; FullZit uses
// only what is listed. "jobs.create" is added for a token that may create
// jobs from templates (jobtemplates.go).
var zitFeatures = []string{"runs.read", "tests.read"}

const settingInstanceID = "instance_id"

// instanceID is a UUID made once per console; it lives in the settings, so
// a console backup and restore keep it and a reinstalled console has a new
// one.
func (s *Store) instanceID(ctx context.Context) (string, error) {
	b, _ := json.Marshal(newUUID())
	if _, err := s.db.Exec(ctx, `INSERT INTO settings(key, value, updated_at) VALUES($1,$2,now()) ON CONFLICT (key) DO NOTHING`, settingInstanceID, b); err != nil {
		return "", err
	}
	var id string
	if err := s.GetSetting(ctx, settingInstanceID, &id); err != nil {
		return "", err
	}
	return id, nil
}

// apiTokenInfo is what a token may learn about itself.
type apiTokenInfo struct {
	Name      string     `json:"name"`
	Role      string     `json:"role"`
	Scopes    []string   `json:"scopes"`
	ExpiresAt *time.Time `json:"expires_at"`
}

func (s *Store) tokenInfo(ctx context.Context, token string) (apiTokenInfo, error) {
	var t apiTokenInfo
	err := s.db.QueryRow(ctx, `SELECT name, role, expires_at FROM api_tokens WHERE token_hash=$1`, hashToken(token)).Scan(&t.Name, &t.Role, &t.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return t, ErrNotFound
	}
	return t, err
}

// tokenScopes are the API areas a role opens: a token's rights are its role,
// capped by its owner's role.
func tokenScopes(role string) []string {
	out := []string{"read"}
	u := User{Role: role}
	for _, p := range []struct {
		perm  Perm
		scope string
	}{{PermRun, "run"}, {PermRestore, "restore"}, {PermJobs, "jobs.write"}, {PermAgents, "agents.write"}} {
		if u.Can(string(p.perm)) {
			out = append(out, p.scope)
		}
	}
	return out
}

func (s *Server) handleZitInfo(w http.ResponseWriter, r *http.Request) {
	base := map[string]any{"product": "backupzit", "version": s.Version, "api_version": 1, "features": zitFeatures}
	if strings.TrimSpace(r.Header.Get("Authorization")) == "" {
		w.Header().Set("Cache-Control", "no-store")
		if wait := s.guard.Blocked(r, ""); wait > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too many failed sign-ins from this address"})
			return
		}
		writeJSON(w, http.StatusOK, base)
		return
	}
	// With a token: checked like every API call (a wrong one counts as a
	// failed sign-in), then the instance and the token's own rights.
	s.api(PermView, func(w http.ResponseWriter, r *http.Request) (any, error) {
		id, err := s.store.instanceID(r.Context())
		if err != nil {
			return nil, err
		}
		token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		t, err := s.store.tokenInfo(r.Context(), strings.TrimSpace(token))
		if err != nil {
			return nil, err
		}
		if me := currentUser(r); me != nil {
			t.Role = me.Role // never more than the owner has now
		}
		t.Scopes = tokenScopes(t.Role)
		c, _ := r.Context().Value(apiCallerKey).(apiCaller)
		if c.Actions {
			t.Scopes = append(t.Scopes, scopeActions)
		}
		// jobs.create only for a token that may create jobs from templates
		// and whose role may manage jobs: never in the answer without a
		// token.
		if c.CreateJobs && (c.Actions || currentUser(r).Can(string(PermJobs))) {
			base["features"] = append(slices.Clone(zitFeatures), "jobs.create")
		}
		if c.RestoreFiles {
			f := append(slices.Clone(base["features"].([]string)), "files.restore")
			if c.RestoreOther {
				f = append(f, "files.restore_other")
			}
			base["features"] = f
		}
		base["instance_id"] = id
		base["token"] = t
		return base, nil
	})(w, r)
}

// apiLastTest is the newest finished restore test of a job.
type apiLastTest struct {
	RunID      int64      `json:"run_id"`
	Status     string     `json:"status"`
	FinishedAt *time.Time `json:"finished_at"`
	Detail     string     `json:"detail"`
}

// lastRestoreTests are the newest finished restore tests by job.
func (s *Store) lastRestoreTests(ctx context.Context, jobID int64) (map[int64]*apiLastTest, error) {
	// kind and finished_at as literals and no "$2=0 OR": the planner then
	// uses the partial index runs_last_test (migration 091).
	const q = `SELECT DISTINCT ON (job_id) job_id, id, status, finished_at, message FROM runs
		WHERE kind='` + api.KindVerify + `' AND finished_at IS NOT NULL AND job_id IS NOT NULL AND status IN ('success','warning','failed')`
	const order = ` ORDER BY job_id, finished_at DESC`
	var rows pgx.Rows
	var err error
	if jobID == 0 {
		rows, err = s.db.Query(ctx, q+order)
	} else {
		rows, err = s.db.Query(ctx, q+` AND job_id=$1::bigint`+order, jobID)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]*apiLastTest{}
	for rows.Next() {
		var job int64
		t := &apiLastTest{}
		if err := rows.Scan(&job, &t.RunID, &t.Status, &t.FinishedAt, &t.Detail); err != nil {
			return nil, err
		}
		out[job] = t
	}
	return out, rows.Err()
}

// runCategory groups run kinds for API clients: "backup", "restore_test",
// "check", "restore" or "other".
func runCategory(kind string) string {
	switch kind {
	case api.KindBackup, api.KindImageBackup, api.KindVMBackup, api.KindSystemBackup, api.KindSQLBackup, api.KindSQLLog, api.KindCopy:
		return "backup"
	case api.KindVerify:
		return "restore_test"
	case api.KindRepoCheck:
		return "check"
	case api.KindRestore, api.KindImageRestore, api.KindImageFileRestore, api.KindVMRestore, api.KindVMFileRestore, api.KindSystemRestore, api.KindSQLRestore, api.KindM365Restore:
		return "restore"
	}
	return "other"
}
