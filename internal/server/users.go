package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/bcrypt"
)

// ---- roles and permissions

// Perm is something a role allows.
type Perm string

const (
	PermView    Perm = "view"    // dashboards, activity, calendar, reports, docs
	PermRun     Perm = "run"     // start a backup of an existing job
	PermRestore Perm = "restore" // restore files and disk images
	PermJobs    Perm = "jobs"    // create, change, delete jobs; report schedules
	PermAgents  Perm = "agents"  // update and remove agents
	// PermStorage also adds agents, chooses VMware proxies and creates
	// recovery codes: an agent gets the storage credentials and recovery key
	// of its jobs (H-N2, U2).
	PermStorage  Perm = "storage"  // storage targets, credentials, recovery keys
	PermSettings Perm = "settings" // email, sessions, LDAP
	PermUsers    Perm = "users"    // users and the audit log
)

// Role is a fixed set of permissions.
type Role struct {
	Key, Name, Description string
	Perms                  []Perm
}

var Roles = []Role{
	{"admin", "Administrator", "Full access, including users, settings, storage credentials and recovery keys.",
		[]Perm{PermView, PermRun, PermRestore, PermJobs, PermAgents, PermStorage, PermSettings, PermUsers}},
	{"operator", "Backup operator", "Manages jobs and schedules, runs backups and restores, updates and removes agents. Cannot add agents or VMware proxies or create recovery codes (they receive storage credentials), see storage credentials or recovery keys, or change users and settings. The agent that runs a restore receives the credentials of its storage.",
		[]Perm{PermView, PermRun, PermRestore, PermJobs, PermAgents}},
	{"restore", "Restore operator", "Help desk: sees everything, restores files and disks and can start backups, but cannot change jobs.",
		[]Perm{PermView, PermRun, PermRestore}},
	{"viewer", "Viewer", "Read-only: dashboard, activity, calendar, reports and documentation.",
		[]Perm{PermView}},
}

// AllPerms lists permissions for the roles overview.
var AllPerms = []struct {
	Perm Perm
	Name string
}{
	{PermView, "View dashboards, activity, reports"}, {PermRun, "Start backups"}, {PermRestore, "Restore files and disks"},
	{PermJobs, "Manage jobs and report schedules"}, {PermAgents, "Update and remove agents"},
	{PermStorage, "Storage targets, recovery keys, adding agents and VMware proxies, recovery codes"}, {PermSettings, "Settings and LDAP"}, {PermUsers, "Users and audit log"},
}

func roleByKey(k string) (Role, bool) {
	for _, r := range Roles {
		if r.Key == k {
			return r, true
		}
	}
	return Role{}, false
}

func (r Role) Has(p Perm) bool {
	for _, x := range r.Perms {
		if x == p {
			return true
		}
	}
	return false
}

// ---- users

type User struct {
	ID          int64
	Username    string
	DisplayName string
	Email       string
	Role        string
	Source      string // local | ldap
	Disabled    bool
	LastLogin   *time.Time
	TwoFactor   bool
	CreatedAt   time.Time

	// pwHash is the stored password hash the user was authenticated with
	// (userWithPassword): a session is made only while it is still the one.
	pwHash string

	// ConfirmURL is where a single sign-on user confirms, for the pages;
	// "" while a confirmation counts (set by render).
	ConfirmURL string `json:"-"`
}

func (u *User) Can(p string) bool {
	if u == nil || u.Disabled {
		return false
	}
	r, ok := roleByKey(u.Role)
	return ok && r.Has(Perm(p))
}

func (u User) RoleName() string {
	if r, ok := roleByKey(u.Role); ok {
		return r.Name
	}
	return u.Role
}

func (u User) Name() string {
	if u.DisplayName != "" {
		return u.DisplayName
	}
	return u.Username
}

const userCols = `id, username, display_name, email, role, source, disabled, last_login_at, created_at, totp_enabled`

func scanUser(r pgx.Row) (User, error) {
	var u User
	err := r.Scan(&u.ID, &u.Username, &u.DisplayName, &u.Email, &u.Role, &u.Source, &u.Disabled, &u.LastLogin, &u.CreatedAt, &u.TwoFactor)
	return u, notFound(err)
}

func (s *Store) ListUsers(ctx context.Context) ([]User, error) {
	rows, err := s.db.Query(ctx, `SELECT `+userCols+` FROM users ORDER BY lower(username)`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (User, error) { return scanUser(r) })
}

func (s *Store) GetUser(ctx context.Context, id int64) (User, error) {
	return scanUser(s.db.QueryRow(ctx, `SELECT `+userCols+` FROM users WHERE id=$1`, id))
}

func (s *Store) userByName(ctx context.Context, username string) (User, string, error) {
	var hash string
	var u User
	err := s.db.QueryRow(ctx, `SELECT `+userCols+`, password_hash FROM users WHERE lower(username)=lower($1)`, username).
		Scan(&u.ID, &u.Username, &u.DisplayName, &u.Email, &u.Role, &u.Source, &u.Disabled, &u.LastLogin, &u.CreatedAt, &u.TwoFactor, &hash)
	u.pwHash = hash
	return u, hash, notFound(err)
}

// userWithPassword is GetUser with the stored password hash.
func (s *Store) userWithPassword(ctx context.Context, id int64) (User, error) {
	var hash string
	u, err := scanUserWith(s.db.QueryRow(ctx, `SELECT `+userCols+`, password_hash FROM users WHERE id=$1`, id), &hash)
	u.pwHash = hash
	return u, err
}

var validUsername = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._@-]{0,63}$`)

// MinPasswordLength applies to local accounts.
const MinPasswordLength = 10

func checkPassword(pw string) error {
	if len([]rune(pw)) < MinPasswordLength {
		return fmt.Errorf("the password must have at least %d characters", MinPasswordLength)
	}
	if len(pw) > 72 {
		return errors.New("the password may have at most 72 bytes")
	}
	return nil
}

func (s *Store) CreateUser(ctx context.Context, u User, password string) (int64, error) {
	u.Username = strings.TrimSpace(u.Username)
	if !validUsername.MatchString(u.Username) {
		return 0, errors.New("username may contain letters, digits, '.', '_', '-' and '@' (max. 64)")
	}
	if _, ok := roleByKey(u.Role); !ok {
		return 0, errors.New("choose a role")
	}
	if u.Email = strings.TrimSpace(u.Email); u.Email != "" {
		if !validMailAddress(u.Email) {
			return 0, errors.New("invalid email address")
		}
	}
	if err := checkPassword(password); err != nil {
		return 0, err
	}
	h, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return 0, err
	}
	var id int64
	err = s.db.QueryRow(ctx, `INSERT INTO users(username, password_hash, display_name, email, role, source)
		VALUES($1,$2,$3,$4,$5,'local') RETURNING id`, u.Username, string(h), strings.TrimSpace(u.DisplayName), u.Email, u.Role).Scan(&id)
	if err != nil && strings.Contains(err.Error(), "duplicate key") {
		return 0, errors.New("a user with that name already exists")
	}
	return id, err
}

// UpdateUser changes profile, role and status. Disabling signs the user out
// and revokes their API tokens: enabled again, the account has none.
func (s *Store) UpdateUser(ctx context.Context, u User) error {
	if _, ok := roleByKey(u.Role); !ok {
		return errors.New("choose a role")
	}
	if u.Email = strings.TrimSpace(u.Email); u.Email != "" {
		if !validMailAddress(u.Email) {
			return errors.New("invalid email address")
		}
	}
	_, err := s.db.Exec(ctx, `UPDATE users SET display_name=$2, email=$3, role=$4, disabled=$5,
		email_changed_at=CASE WHEN lower(trim(email))<>lower($3) THEN now() ELSE email_changed_at END,
		directory_id=CASE WHEN NOT $5 AND directory_id LIKE '`+closedAccount+`%' THEN '' ELSE directory_id END WHERE id=$1`,
		u.ID, strings.TrimSpace(u.DisplayName), u.Email, u.Role, u.Disabled)
	if err == nil && u.Disabled {
		_, err = s.db.Exec(ctx, `DELETE FROM sessions WHERE user_id=$1`, u.ID)
	}
	if err == nil && u.Disabled {
		_, err = s.revokeTokens(ctx, u.ID)
	}
	if err == nil && u.Disabled {
		err = s.cancelRequestsOf(ctx, u.ID)
	}
	if err == nil && !roleCan(u.Role, PermUsers) {
		err = s.endConnectionsOf(ctx, u.ID) // only an administrator allows them
	}
	return err
}

// SetUserPassword sets the password a local user chose, signs the user out
// everywhere and revokes the API tokens.
func (s *Store) SetUserPassword(ctx context.Context, id int64, password string) error {
	return s.changeOwnPassword(ctx, id, "", password)
}

// changeOwnPassword sets the password a user chose themselves, if the one
// they confirmed (its hash old, "" for any) still holds: a reset by an
// administrator in between wins.
func (s *Store) changeOwnPassword(ctx context.Context, id int64, old, password string) error {
	if err := checkPassword(password); err != nil {
		return err
	}
	h, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	_, err = s.replacePassword(ctx, id, old, string(h), "")
	return err
}

// setPasswordHash stores a local user's new password hash, signs the user out
// everywhere and revokes the API tokens, all or nothing: whoever knew the old
// password may hold either. by is who set it for the user, "" the user
// themselves. A sign-in with the old password that is still under way makes
// no session any more (newSession).
func (s *Store) setPasswordHash(ctx context.Context, id int64, hash, by string) (tokens int64, err error) {
	return s.replacePassword(ctx, id, "", hash, by)
}

func (s *Store) replacePassword(ctx context.Context, id int64, old, hash, by string) (tokens int64, err error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	if err := lockConnections(ctx, tx); err != nil {
		return 0, err
	}
	tag, err := tx.Exec(ctx, `UPDATE users SET password_hash=$2, password_reset_by=CASE WHEN $3='' THEN password_reset_by ELSE $3 END,
		password_reset_at=CASE WHEN $3='' THEN password_reset_at ELSE now() END, password_own_at=CASE WHEN $3='' THEN now() END
		WHERE id=$1 AND source='local' AND ($4='' OR password_hash=$4)`, id, hash, by, old)
	if err != nil {
		return 0, err
	}
	if tag.RowsAffected() == 0 && old != "" {
		return 0, errors.New("the current password is wrong")
	}
	if tag.RowsAffected() == 0 {
		return 0, errors.New("only local accounts have a password here; LDAP passwords are changed in the directory")
	}
	if _, err := tx.Exec(ctx, `DELETE FROM sessions WHERE user_id=$1`, id); err != nil {
		return 0, err
	}
	if tokens, err = deleteTokensTx(ctx, tx, `user_id=$1`, id); err != nil {
		return 0, err
	}
	return tokens, tx.Commit(ctx)
}

// notePasswordSetBy records who chose the first password of a new user.
func (s *Store) notePasswordSetBy(ctx context.Context, id int64, by string) error {
	_, err := s.db.Exec(ctx, `UPDATE users SET password_reset_at=now(), password_reset_by=$2 WHERE id=$1 AND source='local'`, id, by)
	return err
}

// passwordSetBy tells who else chose a password of a local account last and
// when, and when the account itself changed it since (nil: not). Whoever chose
// it could sign in and make that change, so it takes nothing off the note.
func (s *Store) passwordSetBy(ctx context.Context, id int64) (by string, at time.Time, own *time.Time, err error) {
	var t *time.Time
	err = s.db.QueryRow(ctx, `SELECT password_reset_by, password_reset_at, password_own_at FROM users WHERE id=$1 AND source='local'`, id).Scan(&by, &t, &own)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", at, nil, nil
	}
	if t == nil {
		return "", at, nil, err
	}
	return by, *t, own, err
}

func (s *Store) DeleteUser(ctx context.Context, id int64) error {
	if err := s.cancelRequestsOf(ctx, id); err != nil {
		return err
	}
	if err := s.endConnectionsOf(ctx, id); err != nil {
		return err
	}
	_, err := s.db.Exec(ctx, `DELETE FROM users WHERE id=$1`, id)
	return err
}

// noteRequesterGone is the note of the requests cancelled with their
// requester's account.
const noteRequesterGone = "The requester was disabled or deleted."

// cancelRequestsOf cancels the pending requests of a user who is disabled
// or deleted: disabling or deleting is the answer to a stolen account, whose
// requests must not be approved afterwards (0.78 F1).
func (s *Store) cancelRequestsOf(ctx context.Context, id int64) error {
	_, err := s.db.Exec(ctx, `UPDATE approvals SET status='cancelled', decided_at=now(), note=$2, `+approvalWithoutSecrets+`
		WHERE status='pending' AND lower(requested_by)=(SELECT lower(username) FROM users WHERE id=$1)`, id, noteRequesterGone)
	return err
}

// checkAdminsRemain makes sure a change leaves at least one enabled local
// administrator, so the console cannot be locked out (e.g. if LDAP is down).
func (s *Store) checkAdminsRemain(ctx context.Context, changed User) error {
	var n int
	err := s.db.QueryRow(ctx, `SELECT count(*) FROM users WHERE role='admin' AND source='local' AND NOT disabled AND id<>$1`, changed.ID).Scan(&n)
	if err != nil {
		return err
	}
	if n == 0 && !(changed.Role == "admin" && changed.Source == "local" && !changed.Disabled) {
		return errors.New("at least one enabled local administrator must remain")
	}
	return nil
}

// errSignInOver: the account changed while the sign-in was under way.
var errSignInOver = errors.New("the account was changed during the sign-in; sign in again")

// newSession creates a session for an authenticated user, as long as the
// account is enabled and still has the password it was authenticated with: a
// reset meanwhile ends the sign-ins under way too. The row lock makes the two
// wait for each other.
func (s *Store) newSession(ctx context.Context, u User, ttl time.Duration) (string, error) {
	_, _ = s.db.Exec(ctx, `DELETE FROM sessions WHERE expires_at < now()`)
	tok := randomToken(32)
	tag, err := s.db.Exec(ctx, `INSERT INTO sessions(token_hash, user_id, expires_at)
		SELECT $1, u.id, $3 FROM (SELECT id FROM users WHERE id=$2 AND NOT disabled AND password_hash=$4 FOR SHARE) u`,
		hashToken(tok), u.ID, time.Now().Add(ttl), u.pwHash)
	if err != nil {
		return "", err
	}
	if tag.RowsAffected() == 0 {
		return "", errSignInOver
	}
	_, _ = s.db.Exec(ctx, `UPDATE users SET last_login_at=now() WHERE id=$1`, u.ID)
	return tok, nil
}

// SessionUser returns the user of a valid session and records the
// activity. idle > 0 ends sessions unused for that long.
func (s *Store) SessionUser(ctx context.Context, token string, idle time.Duration) (User, error) {
	u, _, err := s.sessionUserLeft(ctx, token, idle, true)
	return u, err
}

// sessionUserLeft is SessionUser that also says how long the session lasts
// from now without further activity: until the idle timeout or the
// absolute end, whichever comes first (#153: the page signs out by itself
// then).
// With touch false the request does not count as activity: an automatic
// reload of a page with active runs must not keep the session alive
// (0.78 F1).
func (s *Store) sessionUserLeft(ctx context.Context, token string, idle time.Duration, touch bool) (User, time.Duration, error) {
	var secs float64
	if !touch {
		u, err := scanUserWith(s.db.QueryRow(ctx, `SELECT u.id, u.username, u.display_name, u.email, u.role, u.source, u.disabled, u.last_login_at, u.created_at, u.totp_enabled,
			EXTRACT(EPOCH FROM (CASE WHEN $2::bigint = 0 THEN s.expires_at
				ELSE LEAST(s.expires_at, s.last_seen_at + make_interval(secs => $2::bigint)) END) - now())::float8
			FROM sessions s JOIN users u ON u.id=s.user_id
			WHERE s.token_hash=$1 AND s.expires_at > now() AND NOT u.disabled
			AND ($2::bigint = 0 OR s.last_seen_at > now() - make_interval(secs => $2::bigint))`,
			hashToken(token), int64(idle.Seconds())), &secs)
		return u, time.Duration(secs * float64(time.Second)), err
	}
	u, err := scanUserWith(s.db.QueryRow(ctx, `UPDATE sessions s SET last_seen_at=now() FROM users u
		WHERE u.id=s.user_id AND s.token_hash=$1 AND s.expires_at > now() AND NOT u.disabled
		AND ($2::bigint = 0 OR s.last_seen_at > now() - make_interval(secs => $2::bigint))
		RETURNING u.id, u.username, u.display_name, u.email, u.role, u.source, u.disabled, u.last_login_at, u.created_at, u.totp_enabled,
		EXTRACT(EPOCH FROM (CASE WHEN $2::bigint = 0 THEN s.expires_at
			ELSE LEAST(s.expires_at, now() + make_interval(secs => $2::bigint)) END) - now())::float8`,
		hashToken(token), int64(idle.Seconds())), &secs)
	return u, time.Duration(secs * float64(time.Second)), err
}

// sessionLeft says how long a session lasts from now without activity
// (0 when it has ended or does not exist). It only reads: asking does not
// count as activity, so a page that checks does not keep its session alive.
func (s *Store) sessionLeft(ctx context.Context, token string, idle time.Duration) time.Duration {
	var secs float64
	err := s.db.QueryRow(ctx, `SELECT EXTRACT(EPOCH FROM (CASE WHEN $2::bigint = 0 THEN s.expires_at
			ELSE LEAST(s.expires_at, s.last_seen_at + make_interval(secs => $2::bigint)) END) - now())::float8
		FROM sessions s JOIN users u ON u.id=s.user_id
		WHERE s.token_hash=$1 AND s.expires_at > now() AND NOT u.disabled
		AND ($2::bigint = 0 OR s.last_seen_at > now() - make_interval(secs => $2::bigint))`,
		hashToken(token), int64(idle.Seconds())).Scan(&secs)
	if err != nil || secs <= 0 {
		return 0
	}
	return time.Duration(secs * float64(time.Second))
}

var errBadLogin = errors.New("invalid username or password")

// authenticate checks a password against the local account or LDAP.
func (s *Server) authenticate(ctx context.Context, username, password string) (User, error) {
	username = strings.TrimSpace(username)
	if username == "" || password == "" || len(username) > 256 || len(password) > 1024 {
		return User{}, errBadLogin
	}
	u, hash, err := s.store.userByName(ctx, username)
	if err == nil && u.Source == "local" {
		if bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) != nil {
			return User{}, errBadLogin
		}
		if u.Disabled {
			return User{}, errors.New("this account is disabled")
		}
		return u, nil
	}
	if err != nil && !errors.Is(err, ErrNotFound) {
		return User{}, err
	}
	var ls LDAPSettings
	if s.store.GetSetting(ctx, settingLDAP, &ls) == nil && ls.Enabled {
		res, lerr := ls.Authenticate(ctx, username, password)
		if lerr != nil {
			if !errors.Is(lerr, errBadLogin) {
				s.log.Warn("LDAP sign-in failed", "user", username, "err", lerr)
			}
			if errors.Is(lerr, errNoRole) {
				return User{}, lerr
			}
			return User{}, errBadLogin
		}
		lu, err := s.ldapUser(ctx, ls, username, res)
		if err != nil {
			s.log.Warn("LDAP sign-in failed", "user", username, "dn", res.DN, "err", err)
			if errors.Is(err, errDirectoryNameTaken) || errors.Is(err, errDirectoryIsLocal) || errors.Is(err, errDirectoryDuplicates) {
				return User{}, err
			}
			return User{}, errBadLogin
		}
		if lu.Disabled {
			return User{}, errors.New("this account is disabled")
		}
		return lu, nil
	}
	_ = bcrypt.CompareHashAndPassword(dummyHash, []byte(password))
	return User{}, errBadLogin
}

// authenticateSelf checks the password of a signed-in user again. A directory
// user is found by the identifier of the account: the name may be one the
// user filter does not accept, or another person's by now.
func (s *Server) authenticateSelf(ctx context.Context, me *User, password string) error {
	if me.Source != "ldap" {
		_, err := s.authenticate(ctx, me.Username, password)
		return err
	}
	if password == "" || len(password) > 1024 {
		return errBadLogin
	}
	var ls LDAPSettings
	if err := s.store.GetSetting(ctx, settingLDAP, &ls); err != nil || !ls.Enabled {
		return errBadLogin
	}
	var id string
	if err := s.store.db.QueryRow(ctx, `SELECT directory_id FROM users WHERE id=$1 AND NOT disabled`, me.ID).Scan(&id); err != nil || id == "" {
		return errBadLogin
	}
	res, err := ls.AuthenticateID(ctx, id, password)
	if err != nil {
		if !errors.Is(err, errBadLogin) {
			s.log.Warn("LDAP confirmation failed", "user", me.Username, "err", err)
		}
		return errBadLogin
	}
	s.ldapTokens.note(me.ID, res.Role)
	if roleRank[res.Role] < roleRank[me.Role] {
		return errors.New("the directory no longer gives this role")
	}
	return nil
}

// ---- request context

const userCtxKey ctxKey = 2

// sessionLeftKey holds how long the request's session lasts without
// further activity (a time.Duration), for the page's sign-out timer.
const sessionLeftKey ctxKey = 3

// apiCallerKey holds the apiCaller of a REST API request.
const apiCallerKey ctxKey = 4

func currentUser(r *http.Request) *User {
	u, _ := r.Context().Value(userCtxKey).(*User)
	return u
}

// ---- audit log

type AuditEntry struct {
	ID                               int64
	At                               time.Time
	Username, Action, Detail, Remote string
	PrevHash, Hash                   string
}

func (s *Server) audit(r *http.Request, action, format string, args ...any) {
	user := ""
	if u := currentUser(r); u != nil {
		user = u.Username
	}
	s.auditAs(r, user, action, fmt.Sprintf(format, args...))
}

func (s *Server) auditAs(r *http.Request, user, action, detail string) {
	if _, err := s.store.AppendAudit(r.Context(), user, action, detail, s.guard.ClientIP(r)); err != nil {
		s.log.Error("audit log", "err", err)
	}
	s.log.Info("audit", "user", user, "action", action, "detail", detail, "remote", s.guard.ClientIP(r))
}

func (s *Store) ListAudit(ctx context.Context, limit int) ([]AuditEntry, error) {
	rows, err := s.db.Query(ctx, `SELECT at, username, action, detail, remote FROM audit_log ORDER BY at DESC LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (AuditEntry, error) {
		var a AuditEntry
		err := r.Scan(&a.At, &a.Username, &a.Action, &a.Detail, &a.Remote)
		return a, err
	})
}

// ---- pages

func (s *Server) handleUsers(w http.ResponseWriter, r *http.Request, user string) {
	users, err := s.store.ListUsers(r.Context())
	if err != nil {
		s.serverError(w, err)
		return
	}
	var ls LDAPSettings
	_ = s.store.GetSetting(r.Context(), settingLDAP, &ls)
	tokens, err := s.store.ListAPITokens(r.Context(), 0)
	if err != nil {
		s.serverError(w, err)
		return
	}
	s.tokenStops(r.Context(), tokens)
	s.render(w, r, "users", pageData{Title: "Users", Nav: "users", User: user, Data: map[string]any{
		"Users": users, "Roles": Roles, "Perms": AllPerms, "LDAP": ls.Enabled, "Tokens": tokens}})
}

// handleUserNew serves GET /users/new, the form for a local user.
func (s *Server) handleUserNew(w http.ResponseWriter, r *http.Request, user string) {
	s.render(w, r, "user_new", pageData{Title: "New local user", Nav: "users", User: user, Data: map[string]any{"Roles": Roles, "MinPassword": MinPasswordLength}})
}

func (s *Server) handleUserCreate(w http.ResponseWriter, r *http.Request, _ string) {
	if r.FormValue("password") != r.FormValue("password2") {
		redirectErr(w, r, "/users/new", errors.New("the passwords do not match"))
		return
	}
	if err := s.confirmAdmin(r); err != nil {
		redirectErr(w, r, "/users/new", err)
		return
	}
	u := User{Username: r.FormValue("username"), DisplayName: r.FormValue("display_name"), Email: r.FormValue("email"), Role: r.FormValue("role")}
	if s.store.fourEyes(r.Context()) && canApproveRole(u.Role) {
		// A new approver could decide the requests of its creator.
		hash, err := s.store.checkNewUser(r.Context(), &u, r.FormValue("password"))
		if err != nil {
			redirectErr(w, r, "/users/new", err)
			return
		}
		if s.needsApproval(w, r, "/users", "user.create", 0, u.Username+" ("+u.RoleName()+")", newUserRequest{User: u, Hash: hash}) {
			return
		}
	}
	id, err := s.store.CreateUser(r.Context(), u, r.FormValue("password"))
	if err == nil {
		err = s.store.notePasswordSetBy(r.Context(), id, currentUser(r).Username)
	}
	if err != nil {
		redirectErr(w, r, "/users/new", err)
		return
	}
	s.audit(r, "user.create", "%s (%s)", u.Username, u.Role)
	redirectMsg(w, r, "/users", "User "+u.Username+" created.")
}

func (s *Server) userFromPath(w http.ResponseWriter, r *http.Request) (User, bool) {
	id, err := pathID(r)
	if err != nil {
		http.NotFound(w, r)
		return User{}, false
	}
	u, err := s.store.GetUser(r.Context(), id)
	if errors.Is(err, ErrNotFound) {
		http.NotFound(w, r)
		return u, false
	} else if err != nil {
		s.serverError(w, err)
		return u, false
	}
	return u, true
}

func (s *Server) handleUser(w http.ResponseWriter, r *http.Request, user string) {
	u, ok := s.userFromPath(w, r)
	if !ok {
		return
	}
	s.render(w, r, "user", pageData{Title: requestLanguage(r).T("User %s", u.Username), Nav: "users", User: user, Data: map[string]any{
		"U": u, "Roles": Roles, "Self": u.ID == currentUser(r).ID, "MinPassword": MinPasswordLength}})
}

func (s *Server) handleUserUpdate(w http.ResponseWriter, r *http.Request, _ string) {
	u, ok := s.userFromPath(w, r)
	if !ok {
		return
	}
	back := fmt.Sprintf("/users/%d", u.ID)
	old := u
	u.DisplayName, u.Email, u.Role = r.FormValue("display_name"), r.FormValue("email"), r.FormValue("role")
	u.Disabled = r.FormValue("disabled") == "on"
	if u.ID == currentUser(r).ID && (u.Disabled || u.Role != old.Role) {
		redirectErr(w, r, back, errors.New("you cannot change your own role or disable yourself"))
		return
	}
	if err := s.store.checkAdminsRemain(r.Context(), u); err != nil && old.Role == "admin" && old.Source == "local" && !old.Disabled {
		redirectErr(w, r, back, err)
		return
	}
	if err := s.store.keepsTwoAdmins(r.Context(), u); err != nil && old.Role == "admin" && !old.Disabled {
		redirectErr(w, r, back, err)
		return
	}
	// More rights for a user (a higher role, or enabling the account) need
	// the current password: a stolen session could raise an account it
	// knows the password of (M-N1). So does taking them away, which ends the
	// sessions, tokens and requests of another administrator, and another
	// e-mail address, where notices about the account go. No second person: a
	// misused account must be stopped at once.
	newEmail := strings.TrimSpace(u.Email) != strings.TrimSpace(old.Email)
	if newEmail && old.Source != "local" {
		redirectErr(w, r, back, errors.New("The email address of this account comes from the directory or the identity provider. Change it there; the console takes it over at the next sign-in."))
		return
	}
	if raisesRights(old, u) || u.Role != old.Role || u.Disabled != old.Disabled || newEmail {
		if err := s.confirmAdmin(r); err != nil {
			redirectErr(w, r, back, err)
			return
		}
	}
	if u.Email = strings.TrimSpace(u.Email); newEmail && u.Email != "" && !validMailAddress(u.Email) {
		redirectErr(w, r, back, errors.New("invalid email address"))
		return
	}
	if s.store.fourEyes(r.Context()) && gainsApproval(old.Role, old.Disabled, u.Role, u.Disabled) {
		p := userRoleRequest{User: User{DisplayName: u.DisplayName, Email: u.Email, Role: u.Role, Disabled: u.Disabled}, BeforeRole: &old.Role, BeforeDisabled: &old.Disabled,
			BeforeEmail: &old.Email, BeforeName: &old.DisplayName}
		if s.needsApproval(w, r, back, "user.role", u.ID, u.Username+" → "+u.RoleName(), p) {
			return
		}
	}
	// Accounts with one address count as one person, so the address of an
	// account that can approve is not changed by one person alone: with a new
	// one it could approve its owner's other requests. What takes rights away
	// is saved at once. When nobody else could approve it (two administrators
	// of whom one changes the other, or all others share the requester's
	// address, where entering each one's own is the way out), it is saved.
	alone := ""
	if !strings.EqualFold(u.Email, strings.TrimSpace(old.Email)) && canApproveRole(old.Role) && s.store.fourEyes(r.Context()) {
		other, err := s.store.otherDecider(r.Context(), currentUser(r), u.ID)
		if err != nil {
			s.serverError(w, err)
			return
		}
		if other {
			s.holdNewEmail(w, r, back, old, u)
			return
		}
		alone = " (nobody else could approve it)"
	}
	if err := s.store.UpdateUser(r.Context(), u); err != nil {
		redirectErr(w, r, back, err)
		return
	}
	detail := ""
	if newEmail {
		detail = fmt.Sprintf(", email %q→%q%s", old.Email, u.Email, alone)
	}
	s.audit(r, "user.update", "%s: role %s→%s, disabled %v%s", u.Username, old.Role, u.Role, u.Disabled, detail)
	redirectMsg(w, r, back, "User saved.")
}

// holdNewEmail saves an edit of a user without its new address, which waits
// for a second person.
func (s *Server) holdNewEmail(w http.ResponseWriter, r *http.Request, back string, old, u User) {
	ctx := r.Context()
	// Refused as a whole, not after the rest was saved.
	if s.store.approvalPending(ctx, "user.email", u.ID) {
		redirectErr(w, r, back, errAlreadyRequested)
		return
	}
	email := u.Email
	if u.Email = old.Email; u.Role != old.Role || u.Disabled != old.Disabled || u.DisplayName != old.DisplayName {
		if err := s.store.UpdateUser(ctx, u); err != nil {
			redirectErr(w, r, back, err)
			return
		}
		s.audit(r, "user.update", "%s: role %s→%s, disabled %v", u.Username, old.Role, u.Role, u.Disabled)
	}
	if !s.needsApproval(w, r, back, "user.email", u.ID, u.Username, userEmailRequest{Email: email, Before: old.Email}) {
		// Four-eyes approval was switched off at this moment.
		redirectErr(w, r, back, errUserChangedMeanwhile)
	}
}

func (s *Server) handleUserPassword(w http.ResponseWriter, r *http.Request, _ string) {
	u, ok := s.userFromPath(w, r)
	if !ok {
		return
	}
	back := fmt.Sprintf("/users/%d", u.ID)
	if u.ID == currentUser(r).ID {
		// Without the current password: a stolen session could take over the account.
		redirectErr(w, r, back, errOwnPassword)
		return
	}
	if r.FormValue("password") != r.FormValue("password2") {
		redirectErr(w, r, back, errors.New("the passwords do not match"))
		return
	}
	if err := s.confirmAdmin(r); err != nil {
		redirectErr(w, r, back, err)
		return
	}
	if u.ID != currentUser(r).ID && u.Source == "local" && s.store.fourEyes(r.Context()) && canApproveRole(u.Role) {
		// Whoever sets the password could sign in as this approver. Also
		// for a disabled one: enabling it later looks like a routine role
		// change to the approver (0.70 review C3).
		hash, err := hashNewPassword(r.FormValue("password"))
		if err != nil {
			redirectErr(w, r, back, err)
			return
		}
		if s.needsApproval(w, r, back, "user.password", u.ID, u.Username, hash) {
			return
		}
	}
	hash, err := hashNewPassword(r.FormValue("password"))
	if err != nil {
		redirectErr(w, r, back, err)
		return
	}
	n, err := s.store.setPasswordHash(r.Context(), u.ID, hash, currentUser(r).Username)
	if err != nil {
		redirectErr(w, r, back, err)
		return
	}
	s.initialPasswordUsed(u.Username)
	if n > 0 {
		s.audit(r, "token.revoke", "%d API tokens of %s revoked with the password reset", n, u.Username)
	}
	s.audit(r, "user.password", "password of %s reset", u.Username)
	redirectMsg(w, r, back, "Password changed; the user was signed out everywhere and their API tokens were revoked.")
}

// checkUserDeletable keeps the last enabled local administrator.
func (s *Store) checkUserDeletable(ctx context.Context, u User) error {
	gone := u
	gone.Disabled = true
	if err := s.checkAdminsRemain(ctx, gone); err != nil && u.Role == "admin" && u.Source == "local" && !u.Disabled {
		return err
	}
	return nil
}

// deleteUserChecked deletes a user unless it is the last enabled local
// administrator.
func (s *Store) deleteUserChecked(ctx context.Context, u User) error {
	if err := s.checkUserDeletable(ctx, u); err != nil {
		return err
	}
	return s.DeleteUser(ctx, u.ID)
}

func (s *Server) handleUserDelete(w http.ResponseWriter, r *http.Request, _ string) {
	u, ok := s.userFromPath(w, r)
	if !ok {
		return
	}
	if u.ID == currentUser(r).ID {
		redirectErr(w, r, fmt.Sprintf("/users/%d", u.ID), errors.New("you cannot delete yourself"))
		return
	}
	if err := s.store.checkUserDeletable(r.Context(), u); err != nil {
		redirectErr(w, r, fmt.Sprintf("/users/%d", u.ID), err)
		return
	}
	gone := u
	gone.Disabled = true
	if err := s.store.keepsTwoAdmins(r.Context(), gone); err != nil && u.Role == "admin" && !u.Disabled {
		redirectErr(w, r, fmt.Sprintf("/users/%d", u.ID), err)
		return
	}
	if err := s.confirmAdmin(r); err != nil {
		redirectErr(w, r, fmt.Sprintf("/users/%d", u.ID), err)
		return
	}
	if s.needsApproval(w, r, "/users", "user.delete", u.ID, u.Username, nil) {
		return
	}
	if err := s.store.DeleteUser(r.Context(), u.ID); err != nil {
		s.serverError(w, err)
		return
	}
	s.audit(r, "user.delete", "%s", u.Username)
	redirectMsg(w, r, "/users", "User "+u.Username+" deleted.")
}

func (s *Server) handleAccount(w http.ResponseWriter, r *http.Request, user string) {
	s.renderAccount(w, r, user, "")
}

func (s *Server) renderAccount(w http.ResponseWriter, r *http.Request, user, newToken string) {
	me := currentUser(r)
	role, _ := roleByKey(me.Role)
	tokens, err := s.store.ListAPITokens(r.Context(), me.ID)
	if err != nil {
		s.serverError(w, err)
		return
	}
	s.tokenStops(r.Context(), tokens)
	var roles []Role
	for _, x := range Roles {
		if roleRank[x.Key] <= roleRank[me.Role] {
			roles = append(roles, x)
		}
	}
	s.render(w, r, "account", pageData{Title: "My account", Nav: "account", User: user, Data: map[string]any{
		"U": me, "Role": role, "Perms": AllPerms, "MinPassword": MinPasswordLength, "Tokens": tokens, "TokenRoles": roles,
		"NewToken": newToken, "APIURL": s.ConsoleURL()}})
}

func (s *Server) handleAccountPassword(w http.ResponseWriter, r *http.Request, _ string) {
	me := currentUser(r)
	release, wait := s.guard.Begin(r, me.Username)
	defer release()
	if wait > 0 {
		redirectErr(w, r, "/account", fmt.Errorf("Too many failed sign-ins. Try again in %d minutes.", int(wait.Minutes())+1))
		return
	}
	u, err := s.authenticate(r.Context(), me.Username, r.FormValue("current"))
	if err != nil || me.Source != "local" || u.ID != me.ID {
		s.guard.Fail(r, me.Username, "confirmations")
		redirectErr(w, r, "/account", errors.New("the current password is wrong"))
		return
	}
	if !me.TwoFactor { // a password alone forgives no wrong codes (M2)
		s.guard.Success(r, me.Username)
	}
	if r.FormValue("password") != r.FormValue("password2") {
		redirectErr(w, r, "/account", errors.New("the new passwords do not match"))
		return
	}
	if err := s.store.changeOwnPassword(r.Context(), me.ID, u.pwHash, r.FormValue("password")); err != nil {
		redirectErr(w, r, "/account", err)
		return
	}
	s.initialPasswordUsed(me.Username)
	s.audit(r, "account.password", "changed own password")
	http.Redirect(w, r, "/login", http.StatusSeeOther) // all sessions ended
}

func (s *Server) handleAudit(w http.ResponseWriter, r *http.Request, user string) {
	list, err := s.store.ListAudit(r.Context(), 500)
	if err != nil {
		s.serverError(w, err)
		return
	}
	s.render(w, r, "audit", pageData{Title: "Audit log", Nav: "audit", User: user, Data: map[string]any{"Entries": list, "Integrity": s.auditState.Load()}})
}

// initialPasswordUsed forgets the generated first password of "admin" once
// it was changed: the file goes, and the appliance screen stops showing it.
func (s *Server) initialPasswordUsed(username string) {
	if username != "admin" || s.InitialPasswordFile == "" {
		return
	}
	if err := os.Remove(s.InitialPasswordFile); err == nil {
		s.log.Info("initial admin password file removed", "file", s.InitialPasswordFile)
	}
}

// InitialPasswordInUse tells whether admin still has the generated password.
func (s *Server) InitialPasswordInUse() bool {
	if s.InitialPasswordFile == "" {
		return false
	}
	_, err := os.Stat(s.InitialPasswordFile)
	return err == nil
}

// LocalPasswordMatches tells whether password is the current password of
// the local user (false for unknown or directory users).
func (s *Store) LocalPasswordMatches(ctx context.Context, username, password string) bool {
	u, hash, err := s.userByName(ctx, username)
	return err == nil && u.Source == "local" && bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) == nil
}
