package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/m365"
	"github.com/max-zit/backupzit/internal/update"
)

// Microsoft 365 jobs back up Exchange Online mailboxes and OneDrive
// through Microsoft Graph, with an app registration of the tenant that
// has the application permissions User.Read.All, Mail.Read and
// Files.Read.All. The selected agent downloads the data; it needs only
// internet access. Paths are the accounts (none: all accounts with a
// mailbox or OneDrive). Backups are file backups of .eml messages and
// OneDrive files, in their own repository per tenant.

const ctxM365Secret = "jobs.m365_secret"

// minM365Version is the first agent version that backs up Microsoft 365.
const minM365Version = "0.34.0"

var (
	guidRE   = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	domainRE = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9-]*[a-zA-Z0-9])?(\.[a-zA-Z0-9]([a-zA-Z0-9-]*[a-zA-Z0-9])?)+$`)
	upnRE    = regexp.MustCompile(`^[^\s@/\\]+@[a-zA-Z0-9.-]+\.[a-zA-Z]{2,}$`)
)

// checkM365Job validates the tenant, the app and the accounts of a job.
func (s *Store) checkM365Job(j *Job) error {
	o := &j.Options
	o.M365Tenant = strings.ToLower(strings.TrimSpace(o.M365Tenant))
	o.M365Client = strings.ToLower(strings.TrimSpace(o.M365Client))
	if !guidRE.MatchString(o.M365Tenant) && !domainRE.MatchString(o.M365Tenant) {
		return errors.New("enter the directory (tenant) ID of the app registration, e.g. 0244a840-1973-4553-901c-ead0f5823b22, or the tenant's domain (contoso.onmicrosoft.com)")
	}
	if !guidRE.MatchString(o.M365Client) {
		return errors.New("enter the application (client) ID of the app registration, e.g. 6be64ab9-0b80-44b4-a37e-5dd8fb5644db")
	}
	if o.M365Secret == "" {
		return errors.New("enter the client secret (its Value) of the app registration")
	}
	if o.M365NoMail && o.M365NoOneDrive && !o.M365Calendar && !o.M365SharePoint {
		return errors.New("choose what to back up: mail, OneDrive, calendars and contacts or SharePoint")
	}
	accounts := !(o.M365NoMail && o.M365NoOneDrive && !o.M365Calendar)
	if accounts && o.m365PickNone.users {
		return errors.New("tick at least one account, or choose all accounts")
	}
	if o.M365SharePoint && o.m365PickNone.sites {
		return errors.New("tick at least one SharePoint site, or choose all sites")
	}
	var err error
	if o.M365Sites, err = m365SiteList(o.M365Sites); err != nil {
		return err
	}
	if o.M365ExcludeSites, err = m365SiteList(o.M365ExcludeSites); err != nil {
		return err
	}
	if !o.M365SharePoint {
		o.M365Sites = nil
	}
	if !o.M365SharePoint || len(o.M365Sites) > 0 {
		o.M365ExcludeSites = nil // exclusions apply to "all sites" only
	}
	users, err := m365UserList(j.Paths)
	if err != nil {
		return err
	}
	if o.M365ExcludeUsers, err = m365UserList(o.M365ExcludeUsers); err != nil {
		return err
	}
	if !accounts {
		users = []string{} // SharePoint only: no accounts
	}
	if !accounts || len(users) > 0 {
		o.M365ExcludeUsers = nil
	}
	if len(o.M365ExcludeUsers) == 0 {
		o.M365ExcludeUsers = nil
	}
	if o.M365ExcludeOneDrive, err = m365UserList(o.M365ExcludeOneDrive); err != nil {
		return err
	}
	if o.M365NoOneDrive || len(users) > 0 || len(o.M365ExcludeOneDrive) == 0 {
		o.M365ExcludeOneDrive = nil // of all accounts' OneDrives only
	}
	j.Paths, j.Excludes, j.ImageDisk, j.ImagePartitions = users, nil, nil, nil
	if !strings.HasPrefix(o.M365Secret, secretPrefix) {
		o.M365Secret = s.seal(ctxM365Secret, o.M365Secret)
	}
	return nil
}

// clearM365 removes Microsoft 365 settings from jobs of other kinds.
func (o *JobOptions) clearM365() {
	o.M365Tenant, o.M365Client, o.M365Secret, o.M365NoMail, o.M365NoOneDrive = "", "", "", false, false
	o.M365Calendar, o.M365SharePoint, o.M365Sites = false, false, nil
	o.M365ExcludeUsers, o.M365ExcludeSites, o.M365ExcludeOneDrive = nil, nil, nil
}

// m365RepoDir is the repository of a tenant's jobs below a target: it does
// not depend on the agent that downloads, which can be replaced.
func m365RepoDir(tenant string) string {
	return "m365-" + strings.NewReplacer(".", "-", "/", "-", `\`, "-").Replace(strings.ToLower(tenant))
}

// jobRepoDir is where a job's backups are stored below its target.
func (s *Store) jobRepoDir(ctx context.Context, j Job, a Agent) (string, error) {
	switch {
	case j.Kind == JobM365:
		return m365RepoDir(j.Options.M365Tenant), nil
	case j.Kind == JobVM && j.Options.HVCluster != "":
		// All nodes of a Hyper-V cluster share one repository, so a VM's
		// history and change tracking continue when it moves.
		return hvClusterRepoDir(j.Options.HVCluster), nil
	case j.VMwareHostID != nil:
		// A VMware host has its own repository, independent of its proxy.
		h, err := s.GetVMwareHost(ctx, *j.VMwareHostID)
		if err != nil {
			return "", err
		}
		return h.RepoDir, nil
	}
	return a.RepoDir, nil
}

// m365Secret is the job's client secret in clear text.
func (s *Store) m365Secret(o JobOptions) (string, error) {
	if s.box == nil {
		return o.M365Secret, nil
	}
	return s.box.open(ctxM365Secret, o.M365Secret)
}

// addM365 attaches the tenant of a Microsoft 365 job to its backups.
func (s *Server) addM365(ctx context.Context, run *Run, ar *api.Run) error {
	if run.JobID == nil {
		return nil
	}
	j, err := s.store.GetJob(ctx, *run.JobID)
	if err != nil || j.Kind != JobM365 {
		return nil
	}
	if a, err := s.store.GetAgent(ctx, run.AgentID); err == nil {
		if min := m365MinVersion(j.Options); agentOlder(a, min) {
			return fmt.Errorf("the agent on %s (%s) cannot back up %s yet; update it to %s or newer (Agents page)", a.Hostname, a.Version, m365Parts(j.Options), min)
		}
		if err := s.store.m365KeptErr(ctx, a, j.ID); err != nil {
			return err
		}
	}
	secret, err := s.store.m365Secret(j.Options)
	if err != nil {
		return err
	}
	o := j.Options
	// The repository is the one of the tenant the job had when the run was
	// queued: another tenant's data must not go there (C14).
	if repoFolder(run.RepoURL) != m365RepoDir(o.M365Tenant) {
		return errors.New("the job was changed to another Microsoft 365 tenant after this backup was queued; start the backup again")
	}
	if err := s.store.setSourceRef(ctx, run, o.M365Tenant); err != nil {
		return err
	}
	ar.M365 = &api.M365Source{Tenant: o.M365Tenant, Client: o.M365Client, Secret: secret, Mail: !o.M365NoMail, OneDrive: !o.M365NoOneDrive,
		Calendar: o.M365Calendar, SharePoint: o.M365SharePoint, Sites: o.M365Sites, ExcludeUsers: o.M365ExcludeUsers, ExcludeSites: o.M365ExcludeSites,
		ExcludeOneDrive: o.M365ExcludeOneDrive}
	// Single items the job skips (#182): agents before 0.77 ignore the list
	// and keep warning about them.
	if ar.M365.Ignore, err = s.store.m365IgnoreKeys(ctx, j.ID); err != nil {
		return err
	}
	if ar.M365.Forget, err = s.store.m365Forget(ctx, j.ID); err != nil {
		return err
	}
	ar.M365.RightsKnown = true
	if ar.M365.ToldRights, err = s.store.m365RightsTold(ctx, j); err != nil {
		return err
	}
	return nil
}

// minM365PIMVersion is the first agent version that backs up calendars,
// contacts and SharePoint.
const minM365PIMVersion = "0.35.0"

// minM365ExcludeOneDriveVersion is the first agent version that leaves out
// the OneDrive of single accounts (#195); an older one would read it anyway.
const minM365ExcludeOneDriveVersion = "0.80.0"

// m365MinVersion is the oldest agent that can run a job with these options.
func m365MinVersion(o JobOptions) string {
	if len(o.M365ExcludeOneDrive) > 0 {
		return minM365ExcludeOneDriveVersion
	}
	if len(o.M365ExcludeUsers) > 0 || len(o.M365ExcludeSites) > 0 {
		return minM365ExcludeVersion
	}
	if o.M365Calendar || o.M365SharePoint {
		return minM365PIMVersion
	}
	return minM365Version
}

// minM365KeepVersion is the first agent version that carries on accounts and
// sites that are no longer in Microsoft 365, also when the job names others
// now (0.84 left them out then).
const minM365KeepVersion = "0.85.0"

// m365KeptErr refuses an agent that would leave out the accounts and sites the
// job keeps although they are gone: the retention would remove the last copy.
// The list goes with a removed agent; when its jobs come back on another one,
// the last backup still names them.
func (s *Store) m365KeptErr(ctx context.Context, a Agent, jobID int64) error {
	if !agentOlder(a, minM365KeepVersion) {
		return nil
	}
	var kept bool
	if err := s.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM m365_gone WHERE job_id=$1 AND removed_at IS NULL) OR EXISTS(
		SELECT 1 FROM (SELECT details FROM runs WHERE job_id=$1 AND kind='backup' AND status IN ('success','warning') ORDER BY id DESC LIMIT 1) r,
			jsonb_array_elements(CASE WHEN jsonb_typeof(r.details->'m365_gone')='array' THEN r.details->'m365_gone' ELSE '[]'::jsonb END) g
		WHERE NOT EXISTS (SELECT 1 FROM m365_gone x WHERE x.job_id=$1 AND x.removed_at IS NOT NULL AND x.name=lower(g->>'name')))`, jobID).Scan(&kept); err != nil {
		return err
	}
	if kept {
		return fmt.Errorf("the job keeps accounts or sites that are no longer in Microsoft 365, and the agent on %s (%s) would leave them out; update it to %s or newer (Agents page)", a.Hostname, a.Version, minM365KeepVersion)
	}
	return nil
}

func agentOlder(a Agent, min string) bool {
	return strings.Count(a.Version, ".") == 2 && update.Newer(min, a.Version)
}

// m365Parts names what a job backs up, in English, e.g. "Microsoft 365
// calendars and SharePoint" (for messages).
func m365Parts(o JobOptions) string {
	var p []string
	if o.M365Calendar {
		p = append(p, "calendars and contacts")
	}
	if o.M365SharePoint {
		p = append(p, "SharePoint")
	}
	if len(p) == 0 {
		return "Microsoft 365"
	}
	return "Microsoft 365 " + strings.Join(p, " and ")
}

// m365TestTimeout bounds the check of an app registration.
var m365TestTimeout = 20 * time.Second

// m365Precheck checks the app registration of a Microsoft 365 job before
// it is saved (see checkM365Access); other jobs pass. note is a remark for
// the page. old is the job before (nil: a new one): an app that may do more
// than read is refused unless the job has it already; rights are what it may
// do then (nil: not looked at).
func (s *Server) m365Precheck(ctx context.Context, l *language, j Job, old *Job) (note string, rights *m365.Rights, err error) {
	if j.Kind != JobM365 {
		return "", nil, nil
	}
	if err := s.store.checkM365Job(&j); err != nil {
		return "", nil, err
	}
	return s.checkM365Access(ctx, l, j, old != nil && old.Kind == JobM365 && sameM365App(old.Options, j.Options))
}

// checkM365Access signs in as the app and checks its permissions and the
// named accounts, so mistakes show when the job is saved and not at the
// first backup. A console without internet access cannot check; then the
// note says so and err is nil.
func (s *Server) checkM365Access(ctx context.Context, l *language, j Job, known bool) (note string, rights *m365.Rights, err error) {
	secret, err := s.store.m365Secret(j.Options)
	if err != nil {
		return "", nil, err
	}
	pctx := ctx
	ctx, cancel := context.WithTimeout(pctx, m365TestTimeout)
	defer cancel()
	c := m365.NewClient(m365.Credentials{Tenant: j.Options.M365Tenant, Client: j.Options.M365Client, Secret: secret})
	roles, err := c.Roles(ctx)
	if err != nil {
		var ge *m365.Error
		if errors.As(err, &ge) {
			if h := m365Hint(ge.Message); h != "" {
				return "", nil, fmt.Errorf("%v — %s", err, l.T(h))
			}
			return "", nil, err
		}
		// No answer from Microsoft: the agent may still reach it.
		return l.T("The console could not reach Microsoft 365 to check the app (%v); the first backup shows whether it works.", err), nil, nil
	}
	o := j.Options
	need := m365Need(o)
	app, err := c.Rights(ctx)
	if err != nil {
		return "", nil, err
	}
	// The accounts and sites have their own time: an API that gave no answer
	// above must not take it from them.
	ctx, cancelAccounts := context.WithTimeout(pctx, m365TestTimeout)
	defer cancelAccounts()
	if len(app.Extra) > 0 && !known {
		return "", nil, errors.New(m365RightsText(l, app.Extra, m365ReadMissing(roles, need)))
	}
	var missing []string
	for _, n := range need {
		if !hasRole(roles, n) {
			missing = append(missing, n)
		}
	}
	if len(missing) > 0 {
		return "", nil, errors.New(l.T("The app is missing the application permissions %s. In the Microsoft Entra admin center open App registrations → the app → API permissions, add them as Microsoft Graph application permissions and click \"Grant admin consent\".", strings.Join(missing, ", ")))
	}
	for _, u := range j.Paths {
		if _, err := c.User(ctx, u); err != nil {
			if m365.IsNotFound(err) {
				return "", nil, errors.New(l.T("The account %s does not exist in this tenant.", u))
			}
			return "", nil, fmt.Errorf("%s: %w", u, err)
		}
	}
	for _, raw := range o.M365Sites {
		if _, err := c.SiteByURL(ctx, raw); err != nil {
			if m365.IsNotFound(err) {
				return "", nil, errors.New(l.T("The SharePoint site %s does not exist in this tenant.", raw))
			}
			return "", nil, fmt.Errorf("%s: %w", raw, err)
		}
	}
	if len(app.Extra) > 0 {
		return m365RightsText(l, app.Extra, m365ReadMissing(roles, need)), &app, nil
	}
	note = l.T("Microsoft 365 checked: the app signs in and has the permissions %s.", strings.Join(need, ", "))
	if len(app.Unasked) > 0 {
		note += " " + l.T("What the app may do there could not be asked: %s.", strings.Join(app.Unasked, ", "))
	}
	return note, &app, nil
}

// m365Hint explains the usual sign-in errors (AADSTS codes).
func m365Hint(msg string) string {
	switch {
	case strings.Contains(msg, "AADSTS7000215"), strings.Contains(msg, "AADSTS7000222"):
		return "the client secret is wrong or expired; copy the secret's Value (not its Secret ID) from Certificates & secrets"
	case strings.Contains(msg, "AADSTS700016"):
		return "there is no app with this application (client) ID in the tenant"
	case strings.Contains(msg, "AADSTS90002"), strings.Contains(msg, "AADSTS900023"):
		return "the directory (tenant) ID is wrong"
	}
	return ""
}

// joinNote appends a translated remark to a translated message.
func joinNote(l *language, msg, note string) string {
	if note == "" {
		return l.T(msg)
	}
	return l.T(msg) + " " + note
}

// M365Items lists what a Microsoft 365 job backs up (texts to translate).
func (o JobOptions) M365Items() []string {
	var out []string
	if !o.M365NoMail {
		out = append(out, "Mail")
	}
	if !o.M365NoOneDrive {
		out = append(out, "OneDrive")
	}
	if o.M365Calendar {
		out = append(out, "Calendars and contacts")
	}
	if o.M365SharePoint {
		out = append(out, "SharePoint")
	}
	return out
}

// isM365Run reports whether a backup (or a copy of one) holds Microsoft
// 365 data, which is restored into a folder or downloaded, not to an
// original location.
func (s *Store) isM365Run(ctx context.Context, run Run) bool {
	return s.sourceKind(ctx, run) == JobM365
}

// M365Accounts reports whether a Microsoft 365 job backs up accounts
// (mail, OneDrive, calendars or contacts), not only SharePoint.
func (o JobOptions) M365Accounts() bool {
	return !o.M365NoMail || !o.M365NoOneDrive || o.M365Calendar
}

// hasRole reports whether the granted permissions include n or one that
// covers it: the ".All" form (Calendars.Read.All) or a ReadWrite one.
func hasRole(roles []string, n string) bool {
	base := strings.TrimSuffix(n, ".All")
	rw := strings.Replace(base, ".Read", ".ReadWrite", 1)
	for _, r := range roles {
		switch r {
		case base, base + ".All", rw, rw + ".All":
			return true
		}
	}
	return false
}

// m365DirEntry is an account or site offered for selection.
type m365DirEntry struct {
	ID   string `json:"id"` // address of the account or the site
	Name string `json:"name"`
	Note string `json:"note,omitempty"`
}

// handleM365Directory serves POST /jobs/m365-directory: the accounts and
// SharePoint sites of a tenant, read with the app of the form (or the
// stored secret of the job being edited), for ticking in the job form.
func (s *Server) handleM365Directory(w http.ResponseWriter, r *http.Request, _ string) {
	l := requestLanguage(r)
	fail := func(err error) { writeJSON(w, http.StatusOK, map[string]string{"error": err.Error()}) }
	j := Job{Kind: JobM365, Options: JobOptions{M365Tenant: r.FormValue("m365_tenant"), M365Client: r.FormValue("m365_client"),
		M365Secret: strings.TrimSpace(r.FormValue("m365_secret"))}}
	if j.Options.M365Secret == "" {
		if id, err := strconv.ParseInt(r.FormValue("job_id"), 10, 64); err == nil && id > 0 {
			if old, err := s.store.GetJob(r.Context(), id); err == nil && old.Kind == JobM365 &&
				strings.EqualFold(old.Options.M365Tenant, strings.TrimSpace(j.Options.M365Tenant)) &&
				strings.EqualFold(old.Options.M365Client, strings.TrimSpace(j.Options.M365Client)) {
				j.Options.M365Secret = old.Options.M365Secret
			}
		}
	}
	if err := s.store.checkM365Job(&j); err != nil {
		fail(errors.New(l.T(err.Error())))
		return
	}
	secret, err := s.store.m365Secret(j.Options)
	if err != nil {
		fail(err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	c := m365.NewClient(m365.Credentials{Tenant: j.Options.M365Tenant, Client: j.Options.M365Client, Secret: secret})
	roles, err := c.Roles(ctx)
	if err != nil {
		var ge *m365.Error
		if errors.As(err, &ge) {
			if h := m365Hint(ge.Message); h != "" {
				err = fmt.Errorf("%v — %s", err, l.T(h))
			}
		}
		fail(err)
		return
	}
	out := map[string]any{"accounts": []m365DirEntry{}, "sites": []m365DirEntry{}}
	if app, err := c.Rights(ctx); err == nil && len(app.Extra) > 0 {
		// The permissions depend on what the form has ticked: only the ones to
		// remove are named here.
		out["rights_error"] = m365RightsText(l, app.Extra, nil)
	}
	if hasRole(roles, "User.Read.All") {
		users, err := c.Users(ctx)
		if err != nil {
			fail(err)
			return
		}
		list := []m365DirEntry{}
		for _, u := range users {
			e := m365DirEntry{ID: strings.ToLower(u.UserPrincipalName), Name: u.DisplayName}
			if len(u.Licenses) == 0 {
				e.Note = l.T("no license (a shared mailbox is backed up all the same)")
			}
			list = append(list, e)
		}
		slices.SortFunc(list, func(a, b m365DirEntry) int { return strings.Compare(a.ID, b.ID) })
		out["accounts"] = list
	} else {
		out["accounts_error"] = l.T("The app is missing the application permissions %s. In the Microsoft Entra admin center open App registrations → the app → API permissions, add them as Microsoft Graph application permissions and click \"Grant admin consent\".", "User.Read.All")
	}
	if hasRole(roles, "Sites.Read.All") {
		sites, err := c.Sites(ctx)
		if err != nil {
			fail(err)
			return
		}
		list := []m365DirEntry{}
		for _, st := range sites {
			if strings.TrimSpace(st.DisplayName) == "" {
				continue // system sites such as the search center
			}
			list = append(list, m365DirEntry{ID: strings.TrimRight(st.WebURL, "/"), Name: st.DisplayName})
		}
		out["sites"] = list
	} else {
		out["sites_error"] = l.T("The app is missing the application permissions %s. In the Microsoft Entra admin center open App registrations → the app → API permissions, add them as Microsoft Graph application permissions and click \"Grant admin consent\".", "Sites.Read.All")
	}
	writeJSON(w, http.StatusOK, out)
}

// m365SiteList checks and normalizes SharePoint site addresses (nil when
// empty).
func m365SiteList(in []string) ([]string, error) {
	var sites []string
	for _, raw := range in {
		raw = strings.TrimRight(strings.TrimSpace(raw), "/")
		if raw == "" {
			continue
		}
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "https" || !validAddress(u.Host) || u.RawQuery != "" || u.Fragment != "" {
			return nil, fmt.Errorf("%q is not a SharePoint site address (https://contoso.sharepoint.com/sites/sales)", raw)
		}
		if !slices.Contains(sites, raw) {
			sites = append(sites, raw)
		}
	}
	return sites, nil
}

// m365UserList checks and normalizes account addresses.
func m365UserList(in []string) ([]string, error) {
	users := []string{}
	for _, p := range in {
		p = strings.ToLower(strings.TrimSpace(p))
		if p == "" || slices.Contains(users, p) {
			continue
		}
		if !upnRE.MatchString(p) {
			return nil, fmt.Errorf("%q is not an account address (user@contoso.com)", p)
		}
		users = append(users, p)
	}
	return users, nil
}

// m365FormUsers are the accounts ticked in a job form (none when all
// accounts are backed up).
func m365FormUsers(r *http.Request) []string {
	if r.FormValue("m365_users_mode") == "all" {
		return nil
	}
	return lines(r.FormValue("m365_users"))
}

// minM365ExcludeVersion is the first agent version that skips excluded
// accounts and sites.
const minM365ExcludeVersion = "0.38.0"

// hvClusterRepoDir is the repository of a Hyper-V failover cluster's jobs
// below a target, shared by its nodes.
func hvClusterRepoDir(cluster string) string {
	return "hvcluster-" + strings.NewReplacer(".", "-", "/", "-", `\`, "-", " ", "-").Replace(strings.ToLower(cluster))
}
