package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/max-zit/backupzit/internal/repo"
)

// Four-eyes approval (optional, off by default): with it on, deleting
// jobs, agents, ESXi hosts, storage targets and users, adding a storage target
// or a VMware host (and what hands out its password: another proxy, certificate
// or SSH host key),
// shortening a job's retention, resuming retention after a suspicious backup, turning off or
// reducing the console backup and turning the approval off again only take
// effect when a second user approves them.
// Jobs an API token creates from a template (0.79) wait for one too.
// A single stolen or misused account then cannot remove the backups'
// configuration or let retention delete them.

const settingFourEyes = "four_eyes"

// approvalTTL is how long a request waits for a decision.
const approvalTTL = 7 * 24 * time.Hour

// approvalAction describes a change that needs approval.
type approvalAction struct {
	Title string // English, translated in the console
	Perm  Perm   // the approver needs it too
}

var approvalActions = map[string]approvalAction{
	"job.delete":              {"Delete backup job", PermJobs},
	"job.retention":           {"Shorten retention", PermJobs},
	"job.update":              {"Change backup job so that it protects less", PermJobs},
	"job.release_hold":        {"Resume retention after a suspicious backup", PermJobs},
	"job.release_hold_volume": {"Resume retention after a suspicious backup and accept its amount of new data as usual", PermJobs},
	"job.release_hold_files":  {"Resume retention after a suspicious backup and accept its number of new and changed files as usual", PermJobs},
	"job.release_hold_both":   {"Resume retention after a suspicious backup and accept its amount of new data and its number of files as usual", PermJobs},
	"job.anomaly_mode":        {"Reduce the check for suspicious backups of a job", PermSettings},
	"agent.delete":            {"Remove agent", PermAgents},
	"vmware.delete":           {"Remove ESXi host", PermAgents},
	"vmware.create":           {"Add ESXi host or vCenter", PermStorage},
	"vmware.proxy":            {"Change the proxy agent of a VMware host", PermStorage},
	"vmware.proxies":          {"Change the further proxies of a vCenter", PermStorage},
	"vmware.certificate":      {"Accept the new certificate of a VMware host", PermStorage},
	"vmware.ssh_key":          {"Accept the SSH host key of a VMware host", PermStorage},
	"storage.create":          {"Add storage target", PermStorage},
	"storage.delete":          {"Remove storage target", PermStorage},
	"user.delete":             {"Delete user", PermUsers},
	"four_eyes.off":           {"Turn off four-eyes approval", PermSettings},
	"user.create":             {"Create a user who can approve", PermUsers},
	"user.role":               {"Give a user more rights", PermUsers},
	"user.email":              {"Change the email address of a user who can approve", PermUsers},
	"user.password":           {"Reset the password of a user who can approve", PermUsers},
	"user.2fa_reset":          {"Reset the two-factor sign-in of a user who can approve", PermUsers},
	"settings.ldap":           {"Change LDAP sign-in", PermSettings},
	"settings.sso":            {"Change single sign-on", PermSettings},
	"settings.console":        {"Turn off or reduce the backup of the console", PermSettings},
	"job.disable":             {"Disable backup job", PermJobs},
	"group.delete":            {"Delete backup job for several agents", PermJobs},
	"group.disable":           {"Disable backup job for several agents", PermJobs},
	"group.update":            {"Change backup job for several agents so that it protects less", PermJobs},
	"repair.forget":           {"Repair and remove the backups that need the lost data", PermJobs},
	"storage.vm_delete":       {"Delete restore points of a VM", PermStorage},
	"storage.backup_delete":   {"Delete restore points of a backup job", PermStorage},
	"storage.free_versions":   {"Delete hidden old versions", PermStorage},
	"backup.unlock":           {"Unlock a restore point", PermStorage},
	"storage.repo_delete":     {"Delete a repository without restore points", PermStorage},
	"missing.forget":          {"Remove backups missing from immutable storage from the console", PermJobs},
	"job.m365_ignore":         {"Ignore a Microsoft 365 item on later runs", PermJobs},
	"job.m365_remove":         {"Remove an account that is no longer in Microsoft 365 from the backups", PermStorage},
	"files.restore":           {"Restore files into a new folder (FullZit)", PermUsers},
	"job.from_template":       {"Create backup job from template (API)", PermJobs},
}

// Approval is a change waiting for (or decided by) a second user.
// DeletesBackups reports whether carrying out the request deletes backups
// (the approver then confirms their identity, like the requester).
func (a Approval) DeletesBackups() bool {
	if a.Action == "repair.forget" || a.Action == "storage.vm_delete" || a.Action == "storage.backup_delete" || a.Action == "missing.forget" ||
		a.Action == "storage.free_versions" || a.Action == "backup.unlock" || a.Action == "job.m365_remove" || a.Action == "storage.repo_delete" {
		return true
	}
	if a.Action != "agent.delete" {
		return false
	}
	var o removalOpts
	return json.Unmarshal(a.Payload, &o) == nil && o.Backups != "" && o.Backups != removeKeepBackups
}

type Approval struct {
	ID          int64
	Action      string
	ObjectID    int64
	ObjectName  string
	Payload     json.RawMessage
	RequestedBy string
	RequestedAt time.Time
	Status      string // pending, approved, rejected, cancelled, expired, failed
	DecidedBy   *string
	DecidedAt   *time.Time
	Note        string

	// PasswordBy is who else chose the password of the account that would get
	// more rights: they could sign in as it (shown to the approver).
	PasswordBy string
	PasswordAt time.Time
	// PasswordOwnAt is when the account itself changed it after that.
	PasswordOwnAt *time.Time
	// FourEyes: a second user must decide (see canDecide).
	FourEyes bool
	// Changes is what a request to change LDAP or single sign-on changes, for
	// who may see these settings; ChangesErr says why that cannot be told.
	Changes    []settingChange
	ChangesErr string
	// Details are more facts for the approver, as text in their language
	// (approvalDetails); Retention is how an edit shortens it.
	Details   []string
	Retention *retentionChange
	// RequesterEmail is the address of the requester's account now, "" = none.
	// RequestEmail is the one it had when the request was made.
	RequesterEmail, RequestEmail string
	// DeciderEmailAt is when the address of the account that looks at the
	// request was changed on the user page (nil: never).
	DeciderEmailAt *time.Time
}

// perm is what who approves the request may do too: who deletes an agent's
// backups with it manages storage, not only agents (0.82).
func (a Approval) perm() Perm {
	if a.Action == "agent.delete" && a.DeletesBackups() {
		return PermStorage
	}
	return approvalActions[a.Action].Perm
}

// Title is the action's English title.
func (a Approval) Title() string { return approvalActions[a.Action].Title }

// Expires is when a pending request lapses.
func (a Approval) Expires() time.Time { return a.RequestedAt.Add(approvalTTL) }

// Policy is the requested retention of a job.retention request.
func (a Approval) Policy() repo.RetentionPolicy {
	var p repo.RetentionPolicy
	_ = json.Unmarshal(a.Payload, &p)
	return p
}

// fourEyes reports whether four-eyes approval is on. When the setting
// cannot be read, it counts as on: a change that needs approval must not go
// through because the database or the stored value failed.
func (s *Store) fourEyes(ctx context.Context) bool {
	var on bool
	if err := s.GetSetting(ctx, settingFourEyes, &on); err != nil {
		return true
	}
	return on
}

const approvalCols = `id, action, object_id, object_name, payload, requested_by, requested_at, status, decided_by, decided_at, note,
	COALESCE((SELECT u.email FROM users u WHERE lower(u.username)=lower(requested_by)), ''), requester_email`

func scanApproval(r pgx.CollectableRow) (Approval, error) {
	var a Approval
	err := r.Scan(&a.ID, &a.Action, &a.ObjectID, &a.ObjectName, &a.Payload, &a.RequestedBy, &a.RequestedAt, &a.Status, &a.DecidedBy, &a.DecidedAt, &a.Note, &a.RequesterEmail, &a.RequestEmail)
	return a, err
}

// approvalWithoutSecrets drops the secrets of a request that is decided: the
// new secret of a Microsoft 365 job, the access data and key of a storage
// target, the password of a VMware host.
const approvalWithoutSecrets = `payload=CASE WHEN action='job.update' THEN payload-'m365_secret'-'pre_command_sealed' WHEN action='group.update' THEN payload #- '{group,Options,pre_command}' WHEN action IN ('storage.create','vmware.create','settings.ldap','settings.sso') THEN payload-'sealed' WHEN action='user.create' THEN payload-'hash' WHEN action='user.password' THEN '{}'::jsonb ELSE payload END` // #nosec G101 -- SQL that removes the secrets of a request

// expireApprovals marks requests older than approvalTTL as expired.
func (s *Store) expireApprovals(ctx context.Context) {
	_, _ = s.db.Exec(ctx, `UPDATE approvals SET status='expired', decided_at=now(), `+approvalWithoutSecrets+` WHERE status='pending' AND requested_at < $1`, time.Now().Add(-approvalTTL))
}

// ListApprovals returns the pending requests and the newest 50 decided ones.
func (s *Store) ListApprovals(ctx context.Context) (pending, decided []Approval, err error) {
	s.expireApprovals(ctx)
	rows, err := s.db.Query(ctx, `SELECT `+approvalCols+` FROM approvals WHERE status='pending' ORDER BY requested_at`)
	if err != nil {
		return nil, nil, err
	}
	if pending, err = pgx.CollectRows(rows, scanApproval); err != nil {
		return nil, nil, err
	}
	rows, err = s.db.Query(ctx, `SELECT `+approvalCols+` FROM approvals WHERE status<>'pending' ORDER BY decided_at DESC NULLS LAST, id DESC LIMIT 50`)
	if err != nil {
		return nil, nil, err
	}
	decided, err = pgx.CollectRows(rows, scanApproval)
	return pending, decided, err
}

// PendingApprovals counts the requests waiting for a decision.
func (s *Store) PendingApprovals(ctx context.Context) int {
	var n int
	_ = s.db.QueryRow(ctx, `SELECT count(*) FROM approvals WHERE status='pending' AND requested_at >= $1`, time.Now().Add(-approvalTTL)).Scan(&n)
	return n
}

func (s *Store) getApproval(ctx context.Context, id int64) (Approval, error) {
	rows, err := s.db.Query(ctx, `SELECT `+approvalCols+` FROM approvals WHERE id=$1`, id)
	if err != nil {
		return Approval{}, err
	}
	return pgx.CollectExactlyOneRow(rows, scanApproval)
}

// errAlreadyRequested reports a request for the same change that is still
// pending.
var errAlreadyRequested = errors.New("this change is already waiting for approval")

// requestApproval records a request and returns its ID. It fails when the
// same change is already pending.
func (s *Store) requestApproval(ctx context.Context, a Approval) (int64, error) {
	s.expireApprovals(ctx)
	if a.Payload == nil {
		a.Payload = json.RawMessage(`{}`)
	}
	var id int64
	err := s.db.QueryRow(ctx, `INSERT INTO approvals(action, object_id, object_name, payload, requested_by, change_key, requester_email)
		VALUES($1,$2,$3,$4,$5,$6,COALESCE((SELECT u.email FROM users u WHERE lower(u.username)=lower($5)), '')) ON CONFLICT (action, object_id, change_key) WHERE status='pending' DO NOTHING RETURNING id`,
		a.Action, a.ObjectID, a.ObjectName, a.Payload, a.RequestedBy, approvalChangeKey(a)).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, errAlreadyRequested
	}
	return id, err
}

// approvalChangeKey tells requests of one action and object apart when the
// object does not name the change (0.72 review R2-3): restore points or an
// empty repository of a storage target (named by the payload: the runs or
// the repository) and new users (object 0, named by user and role). Every
// other action keeps one pending request per object.
func approvalChangeKey(a Approval) string {
	switch a.Action {
	case "storage.backup_delete", "storage.vm_delete", "storage.repo_delete":
		h := sha256.Sum256(a.Payload)
		return hex.EncodeToString(h[:])
	case "user.create", "storage.create", "vmware.create":
		return strings.ToLower(a.ObjectName)
	case "job.from_template":
		// One pending request per template and agent (the object is the
		// template).
		var p apiJobPayload
		_ = json.Unmarshal(a.Payload, &p)
		return strconv.FormatInt(p.AgentID, 10)
	}
	return ""
}

// approvalPending tells whether a request of action for the object waits.
func (s *Store) approvalPending(ctx context.Context, action string, objectID int64) bool {
	var n int
	_ = s.db.QueryRow(ctx, `SELECT count(*) FROM approvals WHERE status='pending' AND action=$1 AND object_id=$2 AND requested_at >= $3`,
		action, objectID, time.Now().Add(-approvalTTL)).Scan(&n)
	return n > 0
}

// decideApproval moves a pending request to a final status; it fails when
// another user decided it first. The secret of a request goes with it (K2).
func (s *Store) decideApproval(ctx context.Context, id int64, status, by, note string) error {
	ct, err := s.db.Exec(ctx, `UPDATE approvals SET status=$2, decided_by=$3, decided_at=now(), note=$4, `+approvalWithoutSecrets+` WHERE id=$1 AND status='pending'`, id, status, by, note)
	if err != nil {
		return err
	}
	if ct.RowsAffected() == 0 {
		return errors.New("this request was already decided")
	}
	return nil
}

// needsApproval is called by the handlers of the protected changes. With
// four-eyes approval on it records the request, tells the administrators and
// answers the browser, and returns true: the handler then stops.
func (s *Server) needsApproval(w http.ResponseWriter, r *http.Request, back, action string, objectID int64, objectName string, payload any) bool {
	ctx := r.Context()
	if !s.store.fourEyes(ctx) {
		return false
	}
	me := currentUser(r)
	a := Approval{Action: action, ObjectID: objectID, ObjectName: objectName, RequestedBy: me.Username}
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			s.serverError(w, err)
			return true
		}
		a.Payload = b
	}
	if _, err := s.store.requestApproval(ctx, a); err != nil {
		redirectErr(w, r, back, err)
		return true
	}
	s.audit(r, "approval.request", "%s: %s%s", a.Title(), objectName, s.auditDetails(ctx, a))
	s.mailApproval(ctx, a)
	redirectMsg(w, r, back, "Waiting for approval: another user must approve this change under Approvals.")
	return true
}

// mailApproval tells the administrators that a request waits for them.
func (s *Server) mailApproval(ctx context.Context, a Approval) {
	s.mailAdmins(ctx, func(l *language) (string, string) {
		details, err := s.approvalDetails(ctx, l, a)
		if err != nil {
			s.log.Warn("approval request not described in full in the mail", "action", a.Action, "object", a.ObjectID, "err", err)
		}
		more := ""
		for _, d := range details {
			more += "- " + d + "\n"
		}
		if more != "" {
			more += "\n"
		}
		return "BackupZit: " + l.T("approval needed — %s", l.T(a.Title())),
			l.T("%s requested: %s (%s).", a.RequestedBy, l.T(a.Title()), a.ObjectName) + "\n\n" + more +
				l.T("Another user must approve or reject it in the console under Approvals:") + "\n" + s.ConsoleURL() + "/approvals\n\n" +
				l.T("The request expires after 7 days.")
	})
}

// executeApproval carries out an approved change.
func (s *Server) executeApproval(ctx context.Context, a Approval) error {
	if ok, err := s.executeUserApproval(ctx, a); ok {
		return err
	}
	id := a.ObjectID
	switch a.Action {
	case "job.delete":
		return s.store.DeleteJob(ctx, id)
	case "job.retention":
		var p repo.RetentionPolicy
		if err := json.Unmarshal(a.Payload, &p); err != nil {
			return err
		}
		j, err := s.store.GetJob(ctx, id)
		if err != nil {
			return err
		}
		j.Retention = p
		return s.store.UpdateJob(ctx, j)
	case "job.update":
		var c jobChange
		if err := json.Unmarshal(a.Payload, &c); err != nil {
			return err
		}
		if err := s.m365AppRefusal(ctx, c); err != nil {
			return err
		}
		return s.store.applyJobChange(ctx, id, c)
	case "job.anomaly_mode":
		return s.executeAnomalyMode(ctx, a)
	case "job.release_hold", "job.release_hold_volume", "job.release_hold_files", "job.release_hold_both":
		var o holdRelease // a request from before 0.81 names no backups
		if err := json.Unmarshal(a.Payload, &o); err != nil {
			return err
		}
		return s.store.releaseRetentionHold(ctx, id, o)
	case "group.delete":
		return s.store.DeleteJobGroup(ctx, id)
	case "group.disable":
		return s.store.SetJobGroupEnabled(ctx, id, false)
	case "group.update":
		var c groupUpdate
		if err := json.Unmarshal(a.Payload, &c); err != nil {
			return err
		}
		g := c.Group
		if c.Before == "" {
			// A request from before 0.62: the payload is the group itself.
			if err := json.Unmarshal(a.Payload, &g); err != nil {
				return err
			}
		} else if cur, err := s.store.GetJobGroup(ctx, id); err != nil {
			return err
		} else if groupFingerprint(cur) != c.Before {
			return errJobChangedMeanwhile
		}
		g.ID = id
		if err := s.store.UpdateJobGroup(ctx, g); err != nil {
			return err
		}
		return s.store.syncGroups(ctx)
	case "agent.delete":
		return s.executeAgentDelete(ctx, a, "")
	case "vmware.delete":
		return s.store.DeleteVMwareHost(ctx, id)
	case "vmware.create", "vmware.proxy", "vmware.proxies", "vmware.certificate", "vmware.ssh_key":
		return s.executeVMwareApproval(ctx, a)
	case "storage.create":
		return s.executeTargetCreate(ctx, a)
	case "storage.delete":
		if err := s.consoleBackupUsesTarget(ctx, id); err != nil {
			return err
		}
		return s.store.DeleteTarget(ctx, id)
	case "repair.forget":
		return s.executeRepoRepairForget(ctx, id)
	case "storage.backup_delete":
		return s.executeBackupDelete(ctx, a)
	case "backup.unlock":
		return s.executeUnlock(ctx, a)
	case "storage.vm_delete":
		return s.executeVMDelete(ctx, a, "")
	case "storage.free_versions":
		return s.executeFreeHidden(ctx, a)
	case "storage.repo_delete":
		return s.executeEmptyRepoDelete(ctx, a)
	case "files.restore":
		return s.executeFileRestore(ctx, a)
	case "job.m365_remove":
		return s.executeM365GoneRemove(ctx, a)
	case "job.m365_ignore":
		return s.executeM365Ignore(ctx, a)
	case "job.from_template":
		return s.executeJobFromTemplate(ctx, a)
	case "missing.forget":
		return s.executeForgetMissing(ctx, a)
	case "user.delete":
		u, err := s.store.GetUser(ctx, id)
		if err != nil {
			return err
		}
		// Checked again now: two deletions requested while three admins
		// were left and approved one after the other would leave one, and
		// four-eyes approval could then never be passed again (0.70 review
		// C2).
		if u.Role == "admin" && !u.Disabled {
			gone := u
			gone.Disabled = true
			if err := s.store.keepsTwoAdmins(ctx, gone); err != nil {
				return err
			}
		}
		return s.store.deleteUserChecked(ctx, u)
	case "settings.console":
		return s.executeConsoleBackupChange(ctx, a)
	case "four_eyes.off":
		return s.store.SetSetting(ctx, settingFourEyes, false)
	}
	return fmt.Errorf("unknown action %q", a.Action)
}

// groupApprovalNote is the audit entry of an approved edit of a job for
// several agents, with its changed commands like that of an edit saved at
// once ("" for other requests). Read before the change is carried out.
func (s *Server) groupApprovalNote(ctx context.Context, a Approval) string {
	c := a.GroupUpdate()
	if a.Action != "group.update" || c.Before == "" {
		return ""
	}
	old, err := s.store.GetJobGroup(ctx, a.ObjectID)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("#%d %s (%s)%s%s", a.ObjectID, c.Group.Name, c.Group.Scope, commandsAudit(old.Options, c.Group.Options), retentionAudit(old.Retention, c.Group.Retention))
}

// canDecide reports whether user u may approve or reject a.
// Accounts created after the request cannot decide it, so an account made
// for the purpose does not help.
func canDecide(u *User, a Approval) bool {
	// Nobody approves a request about their own account (deleting it,
	// changing its role or password; 0.70 review C2).
	if u != nil && strings.HasPrefix(a.Action, "user.") && a.ObjectID == u.ID {
		return false
	}
	if u != nil && a.Action == "files.restore" {
		var p fileRestorePayload
		if json.Unmarshal(a.Payload, &p) == nil && p.OwnerMay && !a.FourEyes {
			return u.Can(string(a.perm()))
		}
	}
	return u != nil && u.Username != a.RequestedBy && !samePerson(u, a) && !a.DeciderMoved() && u.Can(string(a.perm())) && u.CreatedAt.Before(a.RequestedAt)
}

// samePerson tells whether u is another account of the requester: one person
// can have an account of the directory, one of single sign-on and a local one.
// What they have in common is the e-mail address.
func samePerson(u *User, a Approval) bool {
	return u != nil && u.Username != a.RequestedBy && (sameEmail(u.Email, a.RequesterEmail) || sameEmail(u.Email, a.RequestEmail))
}

// DeciderMoved tells whether the account that looks at the request got another
// address after it was made: with the old one it may have been the requester's.
func (a Approval) DeciderMoved() bool {
	return a.DeciderEmailAt != nil && !a.DeciderEmailAt.Before(a.RequestedAt)
}

func (s *Store) emailChangedAt(ctx context.Context, userID int64) (at *time.Time, err error) {
	err = s.db.QueryRow(ctx, `SELECT email_changed_at FROM users WHERE id=$1`, userID).Scan(&at)
	return at, err
}

func sameEmail(a, b string) bool {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	return a != "" && strings.EqualFold(a, b)
}

// decideError says why u may not decide a (nil: they may).
func decideError(u *User, a Approval) error {
	if canDecide(u, a) {
		return nil
	}
	if samePerson(u, a) {
		return errSamePerson
	}
	if u != nil && u.Username != a.RequestedBy && a.DeciderMoved() {
		return errDeciderMoved
	}
	return errors.New("a different user with the right role, whose account existed before the request, must decide")
}

// errDeciderMoved refuses a decision by an account with a new address.
var errDeciderMoved = errors.New("The email address of your account was changed after this request, so your account cannot decide it. Another person must decide, or the request must be made again.")

// errSamePerson refuses a decision by an account with the requester's address.
var errSamePerson = errors.New("Your account has the same email address as the requester's, so both count as one person. Another person must decide. If you are two people, enter each one's own address under Users (for directory and single sign-on accounts, in the directory), and make the request again.")

func (s *Server) handleApprovals(w http.ResponseWriter, r *http.Request, user string) {
	pending, decided, err := s.store.ListApprovals(r.Context())
	if err != nil {
		s.serverError(w, err)
		return
	}
	four := s.store.fourEyes(r.Context())
	moved, err := s.store.emailChangedAt(r.Context(), currentUser(r).ID)
	if err != nil {
		s.serverError(w, err)
		return
	}
	for i := range pending {
		pending[i].DeciderEmailAt = moved
		pending[i].FourEyes = four
		if a := &pending[i]; a.Action == "user.role" {
			if a.PasswordBy, a.PasswordAt, a.PasswordOwnAt, err = s.store.passwordSetBy(r.Context(), a.ObjectID); err != nil {
				s.serverError(w, err)
				return
			}
		}
		// The address of an account only for who manages users.
		a := &pending[i]
		a.Retention = s.retentionOf(r.Context(), *a)
		if strings.HasPrefix(a.Action, "user.") && !currentUser(r).Can(string(PermUsers)) {
			continue
		}
		if a.Details, err = s.approvalDetails(r.Context(), requestLanguage(r), *a); err != nil {
			// An approver must not decide without knowing that.
			s.log.Warn("approval request not shown in full", "id", a.ID, "err", err)
			a.ChangesErr = errRequestUnreadable.Error()
		}
		// Commands only for who sees them on the job page: never in the mail
		// or the audit log, as they may hold a password.
		if canCommands(r) {
			line, err := s.commandChange(r.Context(), requestLanguage(r), *a)
			if err != nil {
				s.log.Warn("approval request not shown in full", "id", a.ID, "err", err)
				a.ChangesErr = errRequestUnreadable.Error()
			} else if line != "" {
				a.Details = append(a.Details, line)
			}
		}
	}
	if currentUser(r).Can(string(PermSettings)) {
		for i := range pending {
			a := &pending[i]
			if a.Action != "settings.ldap" && a.Action != "settings.sso" {
				continue
			}
			if a.Changes, _, err = s.signInChange(r.Context(), *a); err != nil {
				s.log.Warn("approval request not shown in full", "id", a.ID, "err", err)
				a.ChangesErr = errRequestUnreadable.Error()
				if errors.Is(err, errSettingsChanged) {
					a.ChangesErr = err.Error()
				}
			}
		}
	}
	s.render(w, r, "approvals", pageData{Title: "Approvals", Nav: "approvals", User: user, Data: map[string]any{
		"Pending": pending, "Decided": decided, "On": four}})
}

// handleApprovalDecision serves POST /approvals/{id}/{approve|reject|cancel}.
func (s *Server) handleApprovalDecision(w http.ResponseWriter, r *http.Request, _ string) {
	ctx := r.Context()
	id, _ := pathID(r)
	s.store.expireApprovals(ctx)
	a, err := s.store.getApproval(ctx, id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	a.FourEyes = s.store.fourEyes(ctx) // turned on since the request?
	me := currentUser(r)
	if a.DeciderEmailAt, err = s.store.emailChangedAt(ctx, me.ID); err != nil {
		s.serverError(w, err)
		return
	}
	switch r.PathValue("decision") {
	case "cancel":
		if me.Username != a.RequestedBy {
			redirectErr(w, r, "/approvals", errors.New("only the user who requested the change can cancel it"))
			return
		}
		if err := s.store.decideApproval(ctx, id, "cancelled", me.Username, ""); err != nil {
			redirectErr(w, r, "/approvals", err)
			return
		}
		s.audit(r, "approval.cancel", "%s: %s", a.Title(), a.ObjectName)
		redirectMsg(w, r, "/approvals", "Request cancelled.")
	case "reject":
		if err := decideError(me, a); err != nil {
			redirectErr(w, r, "/approvals", err)
			return
		}
		if err := s.store.decideApproval(ctx, id, "rejected", me.Username, ""); err != nil {
			redirectErr(w, r, "/approvals", err)
			return
		}
		s.audit(r, "approval.reject", "%s: %s (requested by %s)", a.Title(), a.ObjectName, a.RequestedBy)
		redirectMsg(w, r, "/approvals", "Request rejected; nothing was changed.")
	case "approve":
		if err := decideError(me, a); err != nil {
			redirectErr(w, r, "/approvals", err)
			return
		}
		if !s.store.requesterActive(ctx, a.RequestedBy) {
			redirectErr(w, r, "/approvals", errRequesterGone)
			return
		}
		// Always confirmed, like the change itself without four eyes: a
		// second person's session alone (a stolen cookie, an unlocked
		// computer) must not count as the second person (0.82).
		// Deleting backups keeps its stricter rule for single sign-on users.
		confirm := s.confirmAdmin
		if a.DeletesBackups() {
			confirm = s.confirmIdentity
		}
		if err := confirm(r); err != nil {
			redirectErr(w, r, "/approvals", err)
			return
		}
		// What it changes, before it is changed. A request that cannot be
		// carried out any more stays, to be rejected or cancelled.
		changes, _, err := s.signInChange(ctx, a)
		if err != nil {
			if !errors.Is(err, errSettingsChanged) {
				s.log.Warn("approval request not readable", "id", a.ID, "err", err)
				err = errRequestUnreadable
			}
			redirectErr(w, r, "/approvals", err)
			return
		}
		since, err := s.store.ssoProviderSince(ctx)
		if err != nil {
			s.serverError(w, err)
			return
		}
		// Claim the request first so two approvers cannot run it twice.
		if err := s.store.decideApproval(ctx, id, "approved", me.Username, ""); err != nil {
			redirectErr(w, r, "/approvals", err)
			return
		}
		groupNote, userNote := s.groupApprovalNote(ctx, a), ""
		if a.Action == "user.role" || a.Action == "user.email" {
			userNote = a.ObjectName + s.auditDetails(ctx, a)
		}
		a.DecidedBy = &me.Username
		if err := s.executeApproval(ctx, a); err != nil {
			_, _ = s.store.db.Exec(ctx, `UPDATE approvals SET status='failed', note=$2 WHERE id=$1`, id, err.Error())
			s.audit(r, "approval.failed", "%s: %s: %v", a.Title(), a.ObjectName, err)
			if errors.Is(err, errUserChangedMeanwhile) || errors.Is(err, errSettingsChanged) || errors.Is(err, errNewerSuspicious) || errors.Is(err, errAnomalyModeChanged) || errors.Is(err, errM365NoSecret) {
				// Fixed texts: translated (X9); they say what to do.
				redirectErr(w, r, "/approvals", err)
				return
			}
			redirectErr(w, r, "/approvals", fmt.Errorf("approved, but the change failed: %w", err))
			return
		}
		if t := a.StorageRequest(); t != nil {
			s.audit(r, "storage.create", "%s (%s) %s (requested by %s)", t.Name, t.Kind, t.URL, a.RequestedBy)
		}
		if groupNote != "" {
			s.audit(r, "group.update", "%s (requested by %s)", groupNote, a.RequestedBy)
		}
		if a.Action == "job.update" {
			if note := a.JobChange().preCommandAudit(); note != "" {
				s.audit(r, "job.update", "#%d %s: %s (requested by %s)", a.ObjectID, a.ObjectName, note, a.RequestedBy)
			}
		}
		if userNote != "" {
			s.audit(r, "user.update", "%s (requested by %s)", userNote, a.RequestedBy)
		}
		if p := a.VMwareRequest(); p != nil {
			s.audit(r, a.Action, "%s (requested by %s)", p.auditText(a.ObjectName), a.RequestedBy)
		}
		if a.Action == "settings.ldap" || a.Action == "settings.sso" {
			s.audit(r, a.Action, "%s (requested by %s)", changesText(changes), a.RequestedBy)
		}
		s.audit(r, "approval.approve", "%s: %s (requested by %s)", a.Title(), a.ObjectName, a.RequestedBy)
		msg := "Approved and carried out."
		if a.Action == "settings.sso" {
			msg = s.ssoSavedMsg(r, msg, since)
		}
		if t := a.StorageRequest(); t != nil && t.Encrypted {
			msg = requestLanguage(r).T("Approved and carried out.") + " " + requestLanguage(r).T("Save its recovery key now: click Recovery key in the list. Without it, nobody can read the backups if this console is lost.")
		}
		redirectMsg(w, r, "/approvals", msg)
	default:
		http.NotFound(w, r)
	}
}

// handleSettingsFourEyes serves POST /settings/four-eyes. Turning it on
// needs two enabled administrators; turning it off needs approval.
func (s *Server) handleSettingsFourEyes(w http.ResponseWriter, r *http.Request, _ string) {
	ctx := r.Context()
	on := r.FormValue("four_eyes") == "on"
	cur := s.store.fourEyes(ctx)
	switch {
	case on == cur:
		redirectMsg(w, r, "/settings/security", "Settings saved.")
		return
	case on:
		admins, err := s.store.enabledAdmins(ctx)
		if err != nil {
			s.serverError(w, err)
			return
		}
		if len(admins) < 2 {
			redirectErr(w, r, "/settings/security", errors.New("four-eyes approval needs at least two enabled administrators"))
			return
		}
		if admins.people() < 2 {
			redirectErr(w, r, "/settings/security", errOneAdminPerson)
			return
		}
	default:
		if s.needsApproval(w, r, "/settings/security", "four_eyes.off", 0, "four-eyes approval", nil) {
			return
		}
	}
	if err := s.store.SetSetting(ctx, settingFourEyes, on); err != nil {
		s.serverError(w, err)
		return
	}
	s.audit(r, "settings.four_eyes", "on=%v", on)
	redirectMsg(w, r, "/settings/security", "Settings saved.")
}

// shorterRetention reports whether policy cur may delete backups that old
// keeps.
func shorterRetention(old, cur repo.RetentionPolicy) bool {
	switch {
	case cur.Empty():
		return false
	case old.Empty():
		return true
	}
	return cur.KeepLast < old.KeepLast || cur.KeepDaily < old.KeepDaily || cur.KeepWeekly < old.KeepWeekly || cur.KeepMonthly < old.KeepMonthly || cur.KeepYearly < old.KeepYearly
}

// errRequesterGone refuses to approve a request of a user who was disabled
// or deleted after making it (0.78 F1).
var errRequesterGone = errors.New("the requester was disabled or deleted; the request can no longer be approved")

// requesterActive tells whether the user who made a request still exists
// and is enabled.
func (s *Store) requesterActive(ctx context.Context, username string) bool {
	var ok bool
	err := s.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM users WHERE lower(username)=lower($1) AND NOT disabled)`, username).Scan(&ok)
	return err == nil && ok
}
