package server

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/bcrypt"
)

// With four-eyes approval on, a single administrator must not be able to
// get a second approver on their own: creating a user who can approve,
// giving a user such a role (or enabling one), resetting the password or
// two-factor sign-in of such a user and changing LDAP or single sign-on
// (which decide the roles of directory users) all wait for approval.
// Approvers must also have existed before the request, so an account
// created afterwards cannot decide it. Passwords travel in requests only
// as hashes, LDAP and SSO settings sealed with the secrets key.

// approvalPerms are the permissions that let a user decide requests.
var approvalPerms = []Perm{PermJobs, PermAgents, PermStorage, PermSettings, PermUsers}

// canApproveRole reports whether a role can decide some requests.
func canApproveRole(role string) bool {
	r, ok := roleByKey(role)
	if !ok {
		return false
	}
	for _, p := range approvalPerms {
		if r.Has(p) {
			return true
		}
	}
	return false
}

// gainsApproval reports whether changing a user from (oldRole, oldOff) to
// (newRole, newOff) lets it decide requests it could not decide before.
func gainsApproval(oldRole string, oldOff bool, newRole string, newOff bool) bool {
	if newOff {
		return false
	}
	nr, ok := roleByKey(newRole)
	if !ok {
		return false
	}
	or, _ := roleByKey(oldRole)
	for _, p := range approvalPerms {
		if nr.Has(p) && (oldOff || !or.Has(p)) {
			return true
		}
	}
	return false
}

// adminEmails are the e-mail addresses of the enabled administrators by the ID
// of the account.
type adminEmails map[int64]string

// people counts the persons behind the accounts: accounts with the same
// address are one, an account without an address is one of its own.
func (m adminEmails) people() int {
	seen, n := map[string]bool{}, 0
	for _, e := range m {
		e = strings.ToLower(strings.TrimSpace(e))
		if e == "" || !seen[e] {
			n++
		}
		seen[e] = true
	}
	return n
}

func (s *Store) enabledAdmins(ctx context.Context) (adminEmails, error) {
	rows, err := s.db.Query(ctx, `SELECT id, email FROM users WHERE role='admin' AND NOT disabled`)
	if err != nil {
		return nil, err
	}
	m := adminEmails{}
	var id int64
	var email string
	_, err = pgx.ForEachRow(rows, []any{&id, &email}, func() error {
		m[id] = email
		return nil
	})
	return m, err
}

// errTwoAdmins: four-eyes approval keeps two administrators to decide.
var (
	errTwoAdmins      = errors.New("four-eyes approval needs at least two enabled administrators; add another administrator first, or turn four-eyes approval off")
	errOneAdminPerson = errors.New("Four-eyes approval needs two administrators with different email addresses: accounts with the same address count as one person. Enter each administrator's own address under Users (for directory and single sign-on accounts, in the directory).")
)

// keepsTwoAdmins refuses, with four-eyes approval on, a change that leaves
// fewer than two people as enabled administrators (no one could approve then).
// What does not make it worse is allowed: they may have shared one address
// before, and entering their own is the way out.
func (s *Store) keepsTwoAdmins(ctx context.Context, changed User) error {
	if !s.fourEyes(ctx) {
		return nil
	}
	admins, err := s.enabledAdmins(ctx)
	if err != nil {
		return err
	}
	before := admins.people()
	delete(admins, changed.ID)
	stays := changed.Role == "admin" && !changed.Disabled
	if stays {
		admins[changed.ID] = changed.Email
	}
	switch after := admins.people(); {
	case after >= 2 || stays && after >= before:
		return nil
	case len(admins) >= 2:
		return errOneAdminPerson
	}
	return errTwoAdmins
}

// newUserRequest is the payload of "user.create".
type newUserRequest struct {
	User User   `json:"user"`
	Hash string `json:"hash"`
}

// hashNewPassword checks and hashes a password for a request.
func hashNewPassword(password string) (string, error) {
	if err := checkPassword(password); err != nil {
		return "", err
	}
	h, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	return string(h), err
}

// checkNewUser validates a user to create, before it is requested.
func (s *Store) checkNewUser(ctx context.Context, u *User, password string) (string, error) {
	u.Username = strings.TrimSpace(u.Username)
	if !validUsername.MatchString(u.Username) {
		return "", errors.New("username may contain letters, digits, '.', '_', '-' and '@' (max. 64)")
	}
	if _, ok := roleByKey(u.Role); !ok {
		return "", errors.New("choose a role")
	}
	if u.Email = strings.TrimSpace(u.Email); u.Email != "" && !validMailAddress(u.Email) {
		return "", errors.New("invalid email address")
	}
	var exists bool
	_ = s.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM users WHERE lower(username)=lower($1))`, u.Username).Scan(&exists)
	if exists {
		return "", errors.New("a user with that name already exists")
	}
	return hashNewPassword(password)
}

// createUserHashed creates a local user with a hashed password.
func (s *Store) createUserHashed(ctx context.Context, u User, hash string) (int64, error) {
	var id int64
	err := s.db.QueryRow(ctx, `INSERT INTO users(username, password_hash, display_name, email, role, source)
		VALUES($1,$2,$3,$4,$5,'local') RETURNING id`, u.Username, hash, strings.TrimSpace(u.DisplayName), strings.TrimSpace(u.Email), u.Role).Scan(&id)
	if err != nil && strings.Contains(err.Error(), "duplicate key") {
		return 0, errors.New("a user with that name already exists")
	}
	return id, err
}

const ctxApprovalPayload = "approvals.payload"

// sealedPayload wraps settings with secrets for a request.
type sealedPayload struct {
	Sealed string `json:"sealed"`
}

func (s *Store) sealPayload(v any) (sealedPayload, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return sealedPayload{}, err
	}
	return sealedPayload{Sealed: s.seal(ctxApprovalPayload, string(b))}, nil
}

func (s *Store) openPayload(raw json.RawMessage, v any) error {
	var p sealedPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return err
	}
	plain := p.Sealed
	if s.box != nil {
		var err error
		if plain, err = s.box.open(ctxApprovalPayload, p.Sealed); err != nil {
			return err
		}
	}
	return json.Unmarshal([]byte(plain), v)
}

// executeUserApproval carries out approved user and sign-in changes; ok is
// false for other actions.
func (s *Server) executeUserApproval(ctx context.Context, a Approval) (ok bool, err error) {
	switch a.Action {
	case "user.create":
		var p newUserRequest
		if err := json.Unmarshal(a.Payload, &p); err != nil {
			return true, err
		}
		id, err := s.store.createUserHashed(ctx, p.User, p.Hash)
		if err == nil {
			err = s.store.notePasswordSetBy(ctx, id, a.RequestedBy)
		}
		return true, err
	case "user.role":
		var u userRoleRequest
		if err := json.Unmarshal(a.Payload, &u); err != nil {
			return true, err
		}
		cur, err := s.store.GetUser(ctx, a.ObjectID)
		if err != nil {
			return true, err
		}
		if u.changedMeanwhile(cur) {
			return true, errUserChangedMeanwhile
		}
		// The approver must have seen who knows the password of the account.
		if by, at, own, err := s.store.passwordSetBy(ctx, cur.ID); err != nil {
			return true, err
		} else if by != "" && (at.After(a.RequestedAt) || own != nil && own.After(a.RequestedAt)) {
			return true, errUserChangedMeanwhile
		}
		cur.DisplayName, cur.Email, cur.Role, cur.Disabled = u.DisplayName, u.Email, u.Role, u.Disabled
		return true, s.store.UpdateUser(ctx, cur)
	case "user.email":
		return true, s.executeUserEmail(ctx, a)
	case "user.password":
		var hash string
		if err := json.Unmarshal(a.Payload, &hash); err != nil {
			return true, err
		}
		if _, err := s.store.setPasswordHash(ctx, a.ObjectID, hash, a.RequestedBy); err != nil {
			return true, err
		}
		s.initialPasswordUsed(a.ObjectName)
		return true, nil
	case "user.2fa_reset":
		u, err := s.store.GetUser(ctx, a.ObjectID)
		if err != nil {
			return true, err
		}
		if err := s.store.resetTwoFactorFor(ctx, a.ObjectID); err != nil {
			return true, err
		}
		if u.TwoFactor {
			s.mailFactorNoticeTo(&u, "-", noticeOff, "")
		}
		return true, nil
	case "settings.ldap", "settings.sso":
		_, save, err := s.signInChange(ctx, a)
		if err != nil {
			return true, err
		}
		return true, save()
	case "job.disable":
		return true, s.store.SetJobEnabled(ctx, a.ObjectID, false)
	}
	return false, nil
}

// approverStatus describes who can decide requests, for the settings page.
type approverStatus struct {
	Admins int
	People int // accounts with the same e-mail address are one
}

func (s *Server) approvers(ctx context.Context) approverStatus {
	admins, _ := s.store.enabledAdmins(ctx)
	return approverStatus{Admins: len(admins), People: admins.people()}
}

// raisesRights tells whether saving u gives the account a permission it
// does not have now (a higher role, or enabling it again).
func raisesRights(old, u User) bool {
	if u.Disabled {
		return false
	}
	nr, ok := roleByKey(u.Role)
	if !ok {
		return false
	}
	or, _ := roleByKey(old.Role)
	for _, p := range nr.Perms {
		if old.Disabled || !or.Has(p) {
			return true
		}
	}
	return false
}

// userRoleRequest is the payload of a user.role request: the user's new
// name, e-mail, role and state, and the role and state when it was
// requested (0.78 F1; nil in requests from before 0.78), since 0.88 also the
// e-mail and the name.
type userRoleRequest struct {
	User
	BeforeRole     *string `json:",omitempty"`
	BeforeDisabled *bool   `json:",omitempty"`
	BeforeEmail    *string `json:",omitempty"`
	BeforeName     *string `json:",omitempty"`
}

// userEmailRequest is the payload of a user.email request.
type userEmailRequest struct {
	Email  string `json:"email"`
	Before string `json:"before"`
}

// executeUserEmail carries out an approved change of an address.
func (s *Server) executeUserEmail(ctx context.Context, a Approval) error {
	var p userEmailRequest
	if err := json.Unmarshal(a.Payload, &p); err != nil {
		return err
	}
	u, err := s.store.GetUser(ctx, a.ObjectID)
	if err != nil {
		return err
	}
	if u.Source != "local" || u.Email != p.Before {
		return errUserChangedMeanwhile
	}
	u.Email = p.Email
	if u.Role == "admin" && !u.Disabled {
		if err := s.store.keepsTwoAdmins(ctx, u); err != nil {
			return err
		}
	}
	return s.store.UpdateUser(ctx, u)
}

// otherDecider tells whether an administrator could decide a request of me
// about the account target: somebody else than either, and not the same person
// as me. Without one a request could only expire.
func (s *Store) otherDecider(ctx context.Context, me *User, target int64) (bool, error) {
	admins, err := s.enabledAdmins(ctx)
	if err != nil {
		return false, err
	}
	for id, email := range admins {
		if id != me.ID && id != target && !sameEmail(email, me.Email) {
			return true, nil
		}
	}
	return false, nil
}

// errUserChangedMeanwhile: an approved change of a user would overwrite a
// newer change, e.g. re-enable a user who was disabled after the request.
var errUserChangedMeanwhile = errors.New("the user was changed after the request; request the change again")

// changedMeanwhile tells whether the role, state, address or name of the user
// is no longer the one the request started from. A request from before 0.78
// does not know it: it is refused for a disabled user, whom it could
// re-enable.
func (u userRoleRequest) changedMeanwhile(cur User) bool {
	if u.BeforeRole == nil || u.BeforeDisabled == nil {
		return cur.Disabled
	}
	return cur.Role != *u.BeforeRole || cur.Disabled != *u.BeforeDisabled ||
		u.BeforeEmail != nil && cur.Email != *u.BeforeEmail || u.BeforeName != nil && cur.DisplayName != *u.BeforeName
}
