package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/m365"
)

// Restores into Microsoft 365 (0.80). The backup's app registration only
// reads, so a restore uses a second one with delegated permissions and no
// secret: the console knows its client ID only. Somebody signs in for every
// restore at Microsoft; the agent gets the tokens and keeps them in memory.
// The console shows the code for the sign-in on the run's page to users who
// may restore, and nowhere else: not in the API, a log or the database.

// minM365RestoreVersion is the first agent version that restores into the
// tenant.
const minM365RestoreVersion = "0.80.0"

// minM365RestoreOwnVersion is the first agent version that restores to the
// original accounts and sites by their IDs. Older ones go by the address, which
// may belong to somebody else by now, and tell nobody.
const minM365RestoreOwnVersion = "0.86.0"

// m365OtherOnly: the agent restores to a named account or site only. A test
// build such as 0.80.0-gws.1 counts by its number, 0.86.0-dev as 0.86.0.
func m365OtherOnly(a Agent) bool {
	a.Version, _, _ = strings.Cut(a.Version, "-")
	return agentOlder(a, minM365RestoreOwnVersion)
}

// m365RestoreVersionErr refuses an agent that cannot do the restore o.
func m365RestoreVersionErr(a Agent, o api.M365Restore) error {
	if agentOlder(a, minM365RestoreVersion) {
		return fmt.Errorf("the agent on %s (%s) cannot restore into Microsoft 365 yet; update it to %s or newer (Agents page)", a.Hostname, a.Version, minM365RestoreVersion)
	}
	if strings.TrimSpace(o.Destination) == "" && m365OtherOnly(a) {
		return fmt.Errorf("the agent on %s (%s) finds the original accounts and sites by their address only, and that may belong to somebody else by now; update it to %s or newer (Agents page), or choose another account or site and enter where to restore to", a.Hostname, a.Version, minM365RestoreOwnVersion)
	}
	return nil
}

// settingM365RestoreClients remembers the restore app's client ID by tenant.
const settingM365RestoreClients = "m365_restore_clients"

// maxM365RestorePaths bounds the ticked folders and files of one restore.
const maxM365RestorePaths = 1000

// m365RestoreAgent is an agent the page offers for a restore.
type m365RestoreAgent struct {
	Agent
	OtherOnly bool // only to another account or site
}

// m365RestoreAgents are the agents that can restore into Microsoft 365; own:
// one of them can to the original accounts and sites.
func m365RestoreAgents(agents []Agent) (out []m365RestoreAgent, own bool) {
	for _, a := range agents {
		if !a.Recovery && !agentOlder(a, minM365RestoreVersion) {
			x := m365RestoreAgent{a, m365OtherOnly(a)}
			out, own = append(out, x), own || !x.OtherOnly
		}
	}
	return out, own
}

// m365RestoreClient is the restore app last used for a tenant.
func (s *Store) m365RestoreClient(ctx context.Context, tenant string) string {
	var m map[string]string
	_ = s.GetSetting(ctx, settingM365RestoreClients, &m)
	return m[strings.ToLower(tenant)]
}

func (s *Store) rememberM365RestoreClient(ctx context.Context, tenant, client string) error {
	var m map[string]string
	_ = s.GetSetting(ctx, settingM365RestoreClients, &m)
	if m == nil {
		m = map[string]string{}
	}
	tenant = strings.ToLower(tenant)
	if m[tenant] == client {
		return nil
	}
	m[tenant] = client
	return s.SetSetting(ctx, settingM365RestoreClients, m)
}

// m365RestoreOwner is the account or site a path of a backup belongs to
// ("SharePoint" alone: every site).
func m365RestoreOwner(path string) string {
	c := snapshotComps(path)
	if len(c) > 1 && c[0] == m365.SharePointDir {
		return c[0] + "/" + c[1]
	}
	if len(c) == 0 {
		return ""
	}
	return c[0]
}

// errM365TenantUnknown: a backup must not go into the tenant its job backs
// up now when it is not known to be the same (C14).
var errM365TenantUnknown = errors.New("the console does not know from which Microsoft 365 tenant this backup was made: its job was deleted or backs up another tenant now. Restore it into a folder or download the files")

// checkM365Restore checks the options of a restore of backup b into
// Microsoft 365, cleans them and fills in the tenant.
func (s *Store) checkM365Restore(ctx context.Context, b Run, agentID int64, o *api.M365Restore) error {
	if !s.isM365Run(ctx, b) || b.SnapshotID == "" || (b.Kind != api.KindBackup && b.Kind != api.KindCopy) {
		return errors.New("run has no Microsoft 365 backup")
	}
	if b.Expired {
		return errExpiredBackup
	}
	a, err := s.GetAgent(ctx, agentID)
	if err != nil || a.Recovery {
		return errors.New("unknown agent")
	}
	if err := m365RestoreVersionErr(a, *o); err != nil {
		return err
	}
	if o.Tenant = s.m365Tenant(ctx, b); o.Tenant == "" {
		return errM365TenantUnknown
	}
	o.Client = strings.ToLower(strings.TrimSpace(o.Client))
	if !guidRE.MatchString(o.Client) {
		return errors.New("enter the application (client) ID of the restore app registration, e.g. 6be64ab9-0b80-44b4-a37e-5dd8fb5644db")
	}
	if j, ok := s.sourceJob(ctx, b); ok && strings.EqualFold(o.Client, j.Options.M365Client) {
		return errors.New("this is the app of the backup, which only reads; enter the client ID of the separate restore app registration")
	}
	if len(o.Paths) == 0 {
		return errors.New("tick the files and folders to restore")
	}
	if len(o.Paths) > maxM365RestorePaths {
		return fmt.Errorf("tick at most %d files and folders, or their folder", maxM365RestorePaths)
	}
	var owners []string
	paths := make([]string, len(o.Paths))
	for i, p := range o.Paths {
		c := snapshotComps(p)
		if len(c) == 0 {
			return errors.New("tick the files and folders to restore")
		}
		paths[i] = strings.Join(c, "/")
		if w := m365RestoreOwner(p); !slices.Contains(owners, w) {
			owners = append(owners, w)
		}
	}
	o.Paths = paths
	if o.Destination = strings.TrimRight(strings.TrimSpace(o.Destination), "/"); o.Destination != "" {
		if len(owners) != 1 || owners[0] == m365.SharePointDir {
			return errors.New("to restore to another account or site, tick items of one account or one site only")
		}
		if strings.HasPrefix(owners[0], m365.SharePointDir+"/") {
			if _, err := m365SiteList([]string{o.Destination}); err != nil {
				return err
			}
		} else {
			l, err := m365UserList([]string{o.Destination})
			if err != nil {
				return err
			}
			o.Destination = l[0]
		}
	}
	return nil
}

// QueueM365Restore creates a run that puts parts of a Microsoft 365 backup
// back into the tenant.
func (s *Store) QueueM365Restore(ctx context.Context, backupRunID, agentID int64, o api.M365Restore) (int64, error) {
	b, err := s.GetRun(ctx, backupRunID)
	if err != nil {
		return 0, err
	}
	if err := s.checkM365Restore(ctx, b, agentID, &o); err != nil {
		return 0, err
	}
	opts, err := json.Marshal(o)
	if err != nil {
		return 0, err
	}
	var id int64
	err = s.db.QueryRow(ctx, `INSERT INTO runs(agent_id, job_id, kind, trigger, repo_url, target_id, snapshot_id, paths, restore_target, vm_restore)
		VALUES($1,$2,'m365-restore','manual',$3,$4,$5,$6,$7,$8) RETURNING id`,
		agentID, b.JobID, b.RepoURL, b.TargetID, b.SnapshotID, o.Paths, o.Destination, opts).Scan(&id)
	return id, err
}

// m365RestoreOptions are the options of a restore into Microsoft 365, nil
// for other runs.
func m365RestoreOptions(run Run) *api.M365Restore {
	if run.Kind != api.KindM365Restore || len(run.VMRestore) == 0 {
		return nil
	}
	var o api.M365Restore
	if json.Unmarshal(run.VMRestore, &o) != nil {
		return nil
	}
	return &o
}

// addM365Restore attaches the options for the agent.
func (s *Server) addM365Restore(ctx context.Context, run *Run, ar *api.Run) error {
	a, err := s.store.GetAgent(ctx, run.AgentID)
	if err != nil {
		return err
	}
	ar.SnapshotID = run.SnapshotID
	if ar.M365Restore = m365RestoreOptions(*run); ar.M365Restore == nil {
		return errors.New("the options of the restore are missing")
	}
	return m365RestoreVersionErr(a, *ar.M365Restore)
}

// handleM365Restore serves POST /runs/{id}/files-m365-restore: the ticked
// entries go back into Microsoft 365. It writes to other people's
// mailboxes, so a session alone is not enough: the user confirms.
func (s *Server) handleM365Restore(w http.ResponseWriter, r *http.Request, _ string) {
	run, err := s.fileRunFromPath(r)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	_ = r.ParseForm()
	back := fileBack(run, strings.Join(snapshotComps(r.FormValue("path")), "/"))
	o := api.M365Restore{Client: r.FormValue("m365_restore_client"), Paths: r.Form["sel"]}
	if r.FormValue("m365_to") == "other" {
		if o.Destination = strings.TrimSpace(r.FormValue("m365_destination")); o.Destination == "" {
			redirectErr(w, r, back, errors.New("enter the account or site to restore to, or choose the original one"))
			return
		}
	}
	if len(o.Paths) == 0 {
		redirectErr(w, r, back, errors.New("tick the files and folders to restore"))
		return
	}
	// Mistakes show before a code for the confirmation is used up.
	agent := formID(r, "m365_agent_id")
	if err := s.store.checkM365Restore(r.Context(), run, agent, &o); err != nil {
		redirectErr(w, r, back, err)
		return
	}
	if err := s.confirmAdmin(r); err != nil {
		redirectErr(w, r, back, err)
		return
	}
	o.Holders = s.m365Holders(r.Context(), run, o)
	rid, err := s.store.QueueM365Restore(r.Context(), run.ID, agent, o)
	if err != nil {
		redirectErr(w, r, back, err)
		return
	}
	to := o.Destination
	if to == "" {
		to = "the original place"
	}
	s.audit(r, "restore.m365", "run #%d from backup #%d into Microsoft 365, to %s, app %s: %d paths: %s", rid, run.ID, to, o.Client, len(o.Paths), auditPaths(o.Paths))
	if err := s.store.rememberM365RestoreClient(r.Context(), o.Tenant, o.Client); err != nil {
		s.log.Warn("remember the restore app", "err", err)
	}
	redirectMsg(w, r, fmt.Sprintf("/runs/%d", rid), "Restore queued. The code for the sign-in at Microsoft appears on this page in a moment.")
}

// m365HoldersTimeout bounds the look-up of the addresses of a restore.
var m365HoldersTimeout = 15 * time.Second

// m365Holders looks up which accounts have the addresses now whose mail goes
// back to the original place: the address of somebody who left may have been
// given to somebody else, and the restore app may not read accounts. The app of
// the backup may. What cannot be looked up (no internet access, the job is gone)
// is left out; the agent then says so.
func (s *Server) m365Holders(ctx context.Context, run Run, o api.M365Restore) map[string]string {
	j, ok := s.store.sourceJob(ctx, run)
	if !ok || j.Kind != JobM365 || o.Destination != "" || !strings.EqualFold(j.Options.M365Tenant, o.Tenant) {
		return nil
	}
	secret, err := s.store.m365Secret(j.Options)
	if err != nil {
		return nil
	}
	var names []string
	for _, p := range o.Paths {
		c := snapshotComps(p)
		if len(c) > 0 && c[0] != m365.SharePointDir && (len(c) == 1 || c[1] == m365.MailDir) && !slices.Contains(names, c[0]) {
			names = append(names, c[0])
		}
	}
	if len(names) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, m365HoldersTimeout)
	defer cancel()
	c := m365.NewClient(m365.Credentials{Tenant: j.Options.M365Tenant, Client: j.Options.M365Client, Secret: secret})
	out := map[string]string{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	slots := make(chan struct{}, 8)
	for _, n := range names {
		wg.Add(1)
		go func() {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			id, err := c.Holder(ctx, n)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				s.log.Warn("look up who has an address of a Microsoft 365 restore", "address", n, "err", err)
				return
			}
			out[n] = id
		}()
	}
	wg.Wait()
	return out
}

// m365RestoreForm is what the file browser needs to offer the restore.
func (s *Server) m365RestoreForm(ctx context.Context, run Run, agents []Agent, data map[string]any) {
	if !s.store.isM365Run(ctx, run) {
		return
	}
	tenant := s.store.m365Tenant(ctx, run)
	if tenant == "" {
		data["M365NoTenant"] = errM365TenantUnknown.Error()
		return
	}
	data["M365Agents"], data["M365Own"] = m365RestoreAgents(agents)
	data["M365RestoreClient"], data["M365Tenant"] = s.store.m365RestoreClient(ctx, tenant), tenant
}

// signInCodeRE is what Microsoft's user codes look like.
var signInCodeRE = regexp.MustCompile(`^[A-Za-z0-9-]{4,24}$`)

// m365SignInView is the sign-in shown on a run's page.
type m365SignInView struct {
	Code, URL string
	Until     time.Time
	Account   string
}

// m365SignIn is the sign-in a running restore waits for (or had), nil when
// there is none to show. The address must be one of Microsoft's: an agent
// somebody took over must not send people to another page.
func (s *Server) m365SignIn(run Run) *m365SignInView {
	if run.Kind != api.KindM365Restore || run.Status != api.StatusRunning {
		return nil
	}
	p, ok := s.live.get(run.AgentID, run.ID)
	if !ok || p.M365SignIn == nil {
		return nil
	}
	x := p.M365SignIn
	if x.Account != "" {
		return &m365SignInView{Account: plainAccount(x.Account)}
	}
	if !signInCodeRE.MatchString(x.Code) || !microsoftSignIn(x.URL) || x.Until == nil || s.now().After(*x.Until) {
		return nil
	}
	return &m365SignInView{Code: x.Code, URL: x.URL, Until: *x.Until}
}

func microsoftSignIn(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" {
		return false
	}
	switch strings.ToLower(u.Hostname()) {
	case "microsoft.com", "www.microsoft.com", "login.microsoft.com", "login.microsoftonline.com":
		return true
	}
	return false
}

// plainAccount is an account name an agent reported, fit for a page and the
// audit log.
func plainAccount(s string) string { return clipName(s, 200) }

// noteM365SignIns writes who signed in for a restore into the audit log as
// soon as the agent tells: also when the run never finishes.
func (s *Server) noteM365SignIns(ctx context.Context, list []api.RunProgress, remote string) {
	for _, p := range list {
		if p.M365SignIn == nil || p.M365SignIn.Account == "" || !s.live.firstSignIn(p.RunID) {
			continue
		}
		if run, err := s.store.GetRun(ctx, p.RunID); err == nil && run.Kind == api.KindM365Restore {
			s.auditM365SignIn(ctx, run, p.M365SignIn.Account, remote)
		}
	}
}

func (s *Server) auditM365SignIn(ctx context.Context, run Run, account, remote string) {
	detail := fmt.Sprintf("run #%d: %s signed in at Microsoft for the restore, on agent %s", run.ID, plainAccount(account), run.Hostname)
	if _, err := s.store.AppendAudit(ctx, "", "restore.m365_sign_in", detail, remote); err != nil {
		s.log.Error("audit log", "err", err)
	}
}

// finishM365Restore audits the sign-in of a finished restore if no poll told
// it before (a short one).
func (s *Server) finishM365Restore(ctx context.Context, runID int64, res api.RunResult, remote string) {
	var d api.M365RestoreDetails
	if len(res.Details) == 0 || json.Unmarshal(res.Details, &d) != nil || d.Account == "" {
		return
	}
	run, err := s.store.GetRun(ctx, runID)
	if err != nil || run.Kind != api.KindM365Restore || !s.live.firstSignIn(runID) {
		return
	}
	s.auditM365SignIn(ctx, run, d.Account, remote)
}

// m365RestoreDetails are who signed in and what a finished restore made.
func m365RestoreDetails(run Run) *api.M365RestoreDetails {
	if run.Kind != api.KindM365Restore || len(run.Details) == 0 {
		return nil
	}
	var d api.M365RestoreDetails
	if json.Unmarshal(run.Details, &d) != nil || d.Account == "" {
		return nil
	}
	d.Account = plainAccount(d.Account)
	return &d
}
