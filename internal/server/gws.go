package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/gws"
)

// Google Workspace jobs back up Gmail, Drive, calendars, contacts and shared
// drives through Google's APIs, as a service account the domain's
// administrator allowed read-only scopes (domain-wide delegation). The
// selected agent downloads the data; it needs only internet access. Paths
// are the accounts (none: all). Backups are file backups (.eml, .ics, .vcf
// and Drive files), in their own repository per domain.
//
// The service account key is the one secret: it is stored encrypted, goes to
// the agent with each run and nowhere else. The console shows only the
// account's numeric client ID (JobOptions.GWSClient), which is public.

const ctxGWSKey = "jobs.gws_key"

var (
	gwsAddressRE = regexp.MustCompile(`^[a-z0-9._%+'&=!#$*?^{|}~-]{1,64}@([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z][a-z0-9-]{1,62}$`)
	gwsDriveRE   = regexp.MustCompile(`^[A-Za-z0-9_-]{5,100}$`)
)

// gwsCapable tells whether agent a can back up and restore Google Workspace:
// only the agents of the test builds (versions like 0.81.0+gws.1).
func gwsCapable(a Agent) bool { return strings.Contains(a.Version, "+gws.") }

// errGWSAgent says why agent a cannot do what ("back up Google Workspace").
func errGWSAgent(a Agent, what string) error {
	return fmt.Errorf("the agent on %s (%s) cannot %s: this needs an agent of the Google Workspace test build, whose version contains \"+gws.\"; install it there or choose another agent", a.Hostname, a.Version, what)
}

// gwsDomain is the domain of an account address, in lower case.
func gwsDomain(address string) string {
	_, d, _ := strings.Cut(strings.ToLower(strings.TrimSpace(address)), "@")
	return d
}

// gwsRepoDir is the repository of a domain's jobs below a target. Like a
// Microsoft 365 tenant's it does not depend on the agent.
func gwsRepoDir(admin string) string { return "gws-" + gwsDomain(admin) }

// GWSDomain is the domain a Google Workspace job backs up.
func (o JobOptions) GWSDomain() string { return gwsDomain(o.GWSAdmin) }

// GWSAccounts reports whether a Google Workspace job backs up accounts, not
// only shared drives.
func (o JobOptions) GWSAccounts() bool { return !o.GWSNoGmail || !o.GWSNoDrive || o.GWSCalendar }

// GWSItems lists what a Google Workspace job backs up (texts to translate).
func (o JobOptions) GWSItems() []string {
	var out []string
	if !o.GWSNoGmail {
		out = append(out, "Gmail")
	}
	if !o.GWSNoDrive {
		out = append(out, "Drive")
	}
	if o.GWSCalendar {
		out = append(out, "Calendars and contacts")
	}
	if o.GWSSharedDrives {
		out = append(out, "Shared drives")
	}
	return out
}

// gwsScopes are the scopes a job with these options needs, in the order the
// page lists them.
func gwsScopes(o JobOptions) []string {
	out := []string{gws.ScopeUsers}
	if !o.GWSNoGmail {
		out = append(out, gws.ScopeGmail)
	}
	if !o.GWSNoDrive || o.GWSSharedDrives {
		out = append(out, gws.ScopeDrive)
	}
	if o.GWSCalendar {
		out = append(out, gws.ScopeCalendar, gws.ScopeContacts)
	}
	return out
}

// GWSScopes is the scope list to paste into the Google Admin console.
func (o JobOptions) GWSScopes() string { return strings.Join(gwsScopes(o), ",") }

// GWSScope is what the checkbox of a part adds to the scope list ("": what
// every job needs); the page puts the list together from it.
func (jobForm) GWSScope(part string) string {
	return map[string]string{"": gws.ScopeUsers, "gmail": gws.ScopeGmail, "drive": gws.ScopeDrive,
		"calendar": gws.ScopeCalendar + "," + gws.ScopeContacts}[part]
}

// GWSUsers are the accounts of an edited Google Workspace job, one per line.
func (f jobForm) GWSUsers() string {
	if f.J.Kind != JobGWS {
		return ""
	}
	return strings.Join(f.J.Paths, "\n")
}

// clearGWS removes Google Workspace settings from jobs of other kinds.
func (o *JobOptions) clearGWS() {
	o.GWSKey, o.GWSClient, o.GWSAdmin = "", "", ""
	o.GWSNoGmail, o.GWSNoDrive, o.GWSCalendar, o.GWSSharedDrives, o.GWSSpamTrash = false, false, false, false, false
	o.GWSDriveIDs, o.GWSExcludeUsers, o.GWSExcludeDrive, o.GWSExcludeDriveIDs = nil, nil, nil, nil
}

// copyGWS takes the Google Workspace settings of old (a form without them).
func (o *JobOptions) copyGWS(old JobOptions) {
	o.GWSKey, o.GWSClient, o.GWSAdmin = old.GWSKey, old.GWSClient, old.GWSAdmin
	setGWSScope(o, gwsScopeOf(old))
}

// gwsFromForm reads the Google Workspace part of a job form. An empty key
// keeps the stored one while the domain stays the same: the key of one
// domain is never used for another.
func (o *JobOptions) gwsFromForm(r *http.Request, old JobOptions) {
	o.GWSAdmin = strings.ToLower(strings.TrimSpace(r.FormValue("gws_admin")))
	o.GWSNoGmail = r.FormValue("gws_gmail") != "on"
	o.GWSNoDrive = r.FormValue("gws_drive") != "on"
	o.GWSCalendar = r.FormValue("gws_calendar") == "on"
	o.GWSSharedDrives = r.FormValue("gws_shared") == "on"
	o.GWSSpamTrash = r.FormValue("gws_spam_trash") == "on"
	if r.FormValue("gws_drives_mode") == "all" {
		o.GWSExcludeDriveIDs = lines(r.FormValue("gws_drives_exclude"))
	} else {
		o.GWSDriveIDs = lines(r.FormValue("gws_drives"))
		o.gwsPickNone.drives = r.FormValue("gws_drives_mode") == "list" && len(o.GWSDriveIDs) == 0
	}
	if r.FormValue("gws_users_mode") == "all" {
		o.GWSExcludeUsers = lines(strings.ToLower(r.FormValue("gws_users_exclude")))
		o.GWSExcludeDrive = lines(strings.ToLower(r.FormValue("gws_drive_exclude")))
	} else {
		o.gwsPickNone.users = r.FormValue("gws_users_mode") == "list" && len(lines(r.FormValue("gws_users"))) == 0
	}
	o.GWSKey, o.GWSClient = gwsFormKey(r, "gws_key")
	if o.GWSKey == "" && old.GWSKey != "" && o.GWSDomain() == old.GWSDomain() {
		o.GWSKey, o.GWSClient = old.GWSKey, old.GWSClient
	}
}

// gwsFormKey reads a pasted key and its client ID ("" when it is no key: the
// check of the job says so). Text that looks like a stored key is no key.
func gwsFormKey(r *http.Request, field string) (key, client string) {
	key = strings.TrimSpace(r.FormValue(field))
	if strings.HasPrefix(key, secretPrefix) {
		key = "-"
	}
	if k, err := gws.ParseKey([]byte(key)); err == nil {
		client = k.ClientID
	}
	return key, client
}

// gwsFormUsers are the accounts ticked in a job form (none when all accounts
// are backed up).
func gwsFormUsers(r *http.Request) []string {
	if r.FormValue("gws_users_mode") == "all" {
		return nil
	}
	return lines(strings.ToLower(r.FormValue("gws_users")))
}

// gwsUserList checks and normalizes account addresses.
func gwsUserList(in []string) ([]string, error) {
	users := []string{}
	for _, p := range in {
		p = strings.ToLower(strings.TrimSpace(p))
		if p == "" || slices.Contains(users, p) {
			continue
		}
		if !gwsAddressRE.MatchString(p) {
			return nil, fmt.Errorf("%q is not an account address (user@example.com)", p)
		}
		users = append(users, p)
	}
	return users, nil
}

// gwsDriveList checks the IDs of shared drives (nil when empty).
func gwsDriveList(in []string) ([]string, error) {
	var ids []string
	for _, id := range in {
		id = strings.TrimSpace(id)
		if id == "" || slices.Contains(ids, id) {
			continue
		}
		if !gwsDriveRE.MatchString(id) {
			return nil, fmt.Errorf("%q is not the ID of a shared drive (the last part of its address, https://drive.google.com/drive/folders/<ID>)", id)
		}
		ids = append(ids, id)
	}
	return ids, nil
}

// checkGWSJob validates the key, the administrator and what a job backs up,
// and encrypts a new key.
func (s *Store) checkGWSJob(j *Job) error {
	o := &j.Options
	o.GWSAdmin = strings.ToLower(strings.TrimSpace(o.GWSAdmin))
	if !gwsAddressRE.MatchString(o.GWSAdmin) {
		return errors.New("enter the address of an administrator account of the domain, e.g. admin@example.com")
	}
	switch {
	case o.GWSKey == "" && !o.gwsKeyLater:
		return errors.New("paste the key of the service account (the whole JSON file)")
	case o.GWSKey != "" && !strings.HasPrefix(o.GWSKey, secretPrefix):
		k, err := gws.ParseKey([]byte(o.GWSKey))
		if err != nil {
			return err
		}
		o.GWSClient, o.GWSKey = k.ClientID, s.seal(ctxGWSKey, o.GWSKey)
	}
	accounts := o.GWSAccounts()
	if !accounts && !o.GWSSharedDrives {
		return errors.New("choose what to back up: Gmail, Drive, calendars and contacts or shared drives")
	}
	if accounts && o.gwsPickNone.users {
		return errors.New("tick at least one account, or choose all accounts")
	}
	if o.GWSSharedDrives && o.gwsPickNone.drives {
		return errors.New("tick at least one shared drive, or choose all shared drives")
	}
	users, err := gwsUserList(j.Paths)
	if err != nil {
		return err
	}
	if o.GWSExcludeUsers, err = gwsUserList(o.GWSExcludeUsers); err != nil {
		return err
	}
	if o.GWSExcludeDrive, err = gwsUserList(o.GWSExcludeDrive); err != nil {
		return err
	}
	if o.GWSDriveIDs, err = gwsDriveList(o.GWSDriveIDs); err != nil {
		return err
	}
	if o.GWSExcludeDriveIDs, err = gwsDriveList(o.GWSExcludeDriveIDs); err != nil {
		return err
	}
	// Exclusions apply to "all" only.
	if !accounts {
		users = []string{}
	}
	if !accounts || len(users) > 0 || len(o.GWSExcludeUsers) == 0 {
		o.GWSExcludeUsers = nil
	}
	if o.GWSNoDrive || len(users) > 0 || len(o.GWSExcludeDrive) == 0 {
		o.GWSExcludeDrive = nil
	}
	if !o.GWSSharedDrives {
		o.GWSDriveIDs = nil
	}
	if !o.GWSSharedDrives || len(o.GWSDriveIDs) > 0 {
		o.GWSExcludeDriveIDs = nil
	}
	if o.GWSNoGmail {
		o.GWSSpamTrash = false
	}
	j.Paths, j.Excludes, j.ImageDisk, j.ImagePartitions = users, nil, nil, nil
	return nil
}

// gwsKey is the job's service account key in clear text.
func (s *Store) gwsKey(o JobOptions) (string, error) {
	if o.GWSKey == "" {
		return "", errors.New("the job has no service account key: edit the job and paste the key of its service account")
	}
	if s.box == nil {
		return o.GWSKey, nil
	}
	return s.box.open(ctxGWSKey, o.GWSKey)
}

// gwsClient signs in as the service account of a job.
func (s *Store) gwsClient(o JobOptions) (*gws.Client, error) {
	key, err := s.gwsKey(o)
	if err != nil {
		return nil, err
	}
	k, err := gws.ParseKey([]byte(key))
	if err != nil {
		return nil, err
	}
	return gws.NewClient(k), nil
}

// addGWS attaches the domain of a Google Workspace job to its backups.
func (s *Server) addGWS(ctx context.Context, run *Run, ar *api.Run) error {
	if run.JobID == nil {
		return nil
	}
	j, err := s.store.GetJob(ctx, *run.JobID)
	if err != nil || j.Kind != JobGWS {
		return nil
	}
	a, err := s.store.GetAgent(ctx, run.AgentID)
	if err != nil {
		return err
	}
	if !gwsCapable(a) {
		// An older agent would take the accounts for folders.
		return errGWSAgent(a, "back up Google Workspace")
	}
	key, err := s.store.gwsKey(j.Options)
	if err != nil {
		return err
	}
	ignore, err := s.store.m365IgnoreKeys(ctx, j.ID)
	if err != nil {
		return err
	}
	o := j.Options
	ar.GWS = &api.GWSSource{Key: key, Admin: o.GWSAdmin, Gmail: !o.GWSNoGmail, Drive: !o.GWSNoDrive, Calendar: o.GWSCalendar,
		SharedDrives: o.GWSSharedDrives, SharedDriveIDs: o.GWSDriveIDs, SpamTrash: o.GWSSpamTrash,
		ExcludeUsers: o.GWSExcludeUsers, NoDrive: o.GWSExcludeDrive, ExcludeDriveIDs: o.GWSExcludeDriveIDs, Ignore: ignore}
	return nil
}

// cloudPrecheck checks the sign-in of a Microsoft 365 or Google Workspace
// job before it is saved; other jobs pass. note is a remark for the page.
func (s *Server) cloudPrecheck(ctx context.Context, l *language, j Job) (note string, err error) {
	if j.Kind != JobGWS {
		return s.m365Precheck(ctx, l, j)
	}
	if err := s.store.checkGWSJob(&j); err != nil {
		return "", err
	}
	return s.checkGWSAccess(ctx, l, j)
}

// gwsTestTimeout bounds the check of a service account.
var gwsTestTimeout = 20 * time.Second

// gwsUnreachable tells whether err is no answer about the service account:
// Google could not be reached, or answered that it is not available now.
func gwsUnreachable(err error) bool {
	var ge *gws.Error
	return !errors.As(err, &ge) || ge.Status == http.StatusTooManyRequests || ge.Status >= 500
}

// checkGWSAccess signs in with each scope the job needs and looks up the
// named accounts and shared drives, so mistakes show when the job is saved
// and not at the first backup. A console without internet access cannot
// check; then the note says so and err is nil.
func (s *Server) checkGWSAccess(ctx context.Context, l *language, j Job) (note string, err error) {
	o := j.Options
	c, err := s.store.gwsClient(o)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, gwsTestTimeout)
	defer cancel()
	unreachable := func(err error) string {
		return l.T("The console could not reach Google to check the service account (%v); the first backup shows whether it works.", err)
	}
	who := o.GWSAdmin
	if len(j.Paths) > 0 {
		who = j.Paths[0]
	}
	var missing []string
	for _, scope := range gwsScopes(o) {
		user := who
		if scope == gws.ScopeUsers || scope == gws.ScopeDrive {
			user = o.GWSAdmin
		}
		switch err := c.As(user, scope).Check(ctx); {
		case err == nil:
		case gws.IsNotDelegated(err):
			missing = append(missing, scope)
		case gwsUnreachable(err):
			return unreachable(err), nil
		default:
			return "", gwsHint(l, err)
		}
	}
	if len(missing) > 0 {
		return "", errors.New(gwsMissingScopes(l, missing, o))
	}
	// The administrator may read the accounts, and the named ones exist.
	for _, u := range append([]string{o.GWSAdmin}, j.Paths...) {
		if _, err := c.User(ctx, o.GWSAdmin, u); gws.IsNotFound(err) {
			return "", errors.New(l.T("The account %s does not exist in this domain.", u))
		} else if err != nil && gwsUnreachable(err) {
			return unreachable(err), nil
		} else if err != nil {
			return "", gwsHint(l, err)
		}
	}
	if o.GWSSharedDrives {
		drives, err := c.SharedDrives(ctx, o.GWSAdmin)
		if err != nil && gwsUnreachable(err) {
			return unreachable(err), nil
		} else if err != nil {
			return "", gwsHint(l, err)
		}
		for _, id := range o.GWSDriveIDs {
			if !slices.ContainsFunc(drives, func(d gws.SharedDrive) bool { return d.ID == id }) {
				return "", errors.New(l.T("There is no shared drive with the ID %s in this domain.", id))
			}
		}
	}
	return l.T("Google Workspace checked: the service account signs in and has the scopes this job needs."), nil
}

// gwsMissingScopes says which scopes are missing and where to add them.
func gwsMissingScopes(l *language, missing []string, o JobOptions) string {
	return l.T("The service account may not use these scopes in the domain yet: %s. In the Google Admin console open Security > Access and data control > API controls > Manage Domain Wide Delegation and enter for the client ID %s all scopes this job needs: %s. A change there can take up to 24 hours to work.",
		strings.Join(missing, ", "), o.GWSClient, strings.Join(gwsScopes(o), ","))
}

// gwsHint adds what to do to the usual errors.
func gwsHint(l *language, err error) error {
	var ge *gws.Error
	if !errors.As(err, &ge) {
		return err
	}
	h, msg := "", strings.ToLower(ge.Message)
	switch {
	case ge.Reason == "accessNotConfigured" || ge.Reason == "SERVICE_DISABLED":
		h = "enable this API in the Google Cloud project of the service account"
	case strings.Contains(msg, "invalid email or user id"):
		h = "there is no such account in the domain"
	case strings.Contains(msg, "jwt signature") || strings.Contains(msg, "account not found") || ge.Reason == "invalid_client":
		h = "the key or its service account was deleted or disabled in the Google Cloud console; create a new key"
	case ge.Status == http.StatusForbidden:
		h = "the administrator account must have an administrator role that may read the users and shared drives of the domain"
	default:
		return err
	}
	return fmt.Errorf("%w — %s", err, l.T(h))
}

// handleGWSDirectory serves POST /jobs/gws-directory: the accounts and
// shared drives of the domain, read with the key of the form (or the stored
// one of the job being edited), for ticking in the job form.
func (s *Server) handleGWSDirectory(w http.ResponseWriter, r *http.Request, _ string) {
	l := requestLanguage(r)
	fail := func(err error) { writeJSON(w, http.StatusOK, map[string]string{"error": l.T(err.Error())}) }
	var old JobOptions
	if id, err := strconv.ParseInt(r.FormValue("job_id"), 10, 64); err == nil && id > 0 {
		if j, err := s.store.GetJob(r.Context(), id); err == nil && j.Kind == JobGWS {
			old = j.Options
		}
	}
	// All parts, whatever is ticked so far: the check is about the key.
	j := Job{Kind: JobGWS}
	j.Options.gwsFromForm(r, old)
	setGWSScope(&j.Options, &gwsScope{SharedDrives: true})
	j.Options.gwsPickNone.users, j.Options.gwsPickNone.drives = false, false
	if err := s.store.checkGWSJob(&j); err != nil {
		fail(err)
		return
	}
	c, err := s.store.gwsClient(j.Options)
	if err != nil {
		fail(err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	// The parts are not known here, so a missing scope is named alone.
	explain := func(err error, scope string) string {
		if gws.IsNotDelegated(err) {
			return l.T("The service account may not use the scope %s in the domain yet. In the Google Admin console open Security > Access and data control > API controls > Manage Domain Wide Delegation and add it for the client ID %s. A change there can take up to 24 hours to work.", scope, j.Options.GWSClient)
		}
		return gwsHint(l, err).Error()
	}
	accounts, drives := []m365DirEntry{}, []m365DirEntry{}
	out := map[string]any{}
	users, err := c.Users(ctx, j.Options.GWSAdmin)
	if err != nil {
		out["accounts_error"] = explain(err, gws.ScopeUsers)
	}
	for _, u := range users {
		e := m365DirEntry{ID: strings.ToLower(u.Email), Name: u.Name.Full}
		if u.Suspended || u.Archived {
			e.Note = l.T("suspended or archived — left out when all accounts are backed up")
		}
		accounts = append(accounts, e)
	}
	list, err := c.SharedDrives(ctx, j.Options.GWSAdmin)
	if err != nil {
		out["drives_error"] = explain(err, gws.ScopeDrive)
	}
	for _, d := range list {
		drives = append(drives, m365DirEntry{ID: d.ID, Name: d.Name})
	}
	slices.SortFunc(accounts, func(a, b m365DirEntry) int { return strings.Compare(a.ID, b.ID) })
	slices.SortFunc(drives, func(a, b m365DirEntry) int {
		return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})
	out["accounts"], out["drives"] = accounts, drives
	writeJSON(w, http.StatusOK, out)
}

// cloudJob is the Microsoft 365 or Google Workspace job a backup, or the
// copy of one, is of.
func (s *Store) cloudJob(ctx context.Context, run Run) (Job, bool) {
	if run.JobID == nil {
		return Job{}, false
	}
	j, err := s.GetJob(ctx, *run.JobID)
	if err == nil && j.Kind == JobCopy && j.SourceJobID != nil {
		j, err = s.GetJob(ctx, *j.SourceJobID)
	}
	return j, err == nil && (j.Kind == JobM365 || j.Kind == JobGWS)
}

// isGWSRun reports whether a backup (or a copy of one) holds Google
// Workspace data; like Microsoft 365 data it has no original location on a
// computer.
func (s *Store) isGWSRun(ctx context.Context, run Run) bool {
	j, ok := s.cloudJob(ctx, run)
	return ok && j.Kind == JobGWS
}
