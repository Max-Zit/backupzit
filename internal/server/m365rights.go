package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/m365"
)

// The app of a Microsoft 365 backup must only read: its secret is on the
// console and goes to the agent, and whoever takes one of them over could use
// every other permission it has (0.88). New jobs, and another app in an
// existing job, are refused when it has more (checkM365Access); existing jobs
// go on, and the job page, the dashboard and, once per change, the run say so.

// M365Rights are the permissions of a job's app that do more than read.
type M365Rights struct {
	Rights  []string
	NotedAt time.Time
}

// List is the permissions for a sentence.
func (r M365Rights) List() string { return strings.Join(r.Rights, ", ") }

const maxM365Rights = 50

var m365RightRE = regexp.MustCompile(`^(Microsoft Graph|Office 365 Exchange Online|SharePoint|Directory role): [A-Za-z0-9 ._-]{1,100}$`)

// m365RightsOf are the ones noted for the app the job uses now, nil for none.
func (s *Store) m365RightsOf(ctx context.Context, j Job) (*M365Rights, error) {
	if j.Kind != JobM365 {
		return nil, nil
	}
	var r M365Rights
	err := s.db.QueryRow(ctx, `SELECT rights, noted_at FROM m365_rights WHERE job_id=$1 AND client=lower($2)`, j.ID, j.Options.M365Client).Scan(&r.Rights, &r.NotedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &r, err
}

// m365RightsTold are those a backup run of the job has warned about.
func (s *Store) m365RightsTold(ctx context.Context, j Job) ([]string, error) {
	var told []string
	err := s.db.QueryRow(ctx, `SELECT told FROM m365_rights WHERE job_id=$1 AND client=lower($2)`, j.ID, j.Options.M365Client).Scan(&told)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return told, err
}

// m365Need are the application permissions a job with these options reads with.
func m365Need(o JobOptions) []string {
	var need []string
	if !o.M365NoMail || !o.M365NoOneDrive || o.M365Calendar {
		need = append(need, "User.Read.All")
	}
	if !o.M365NoMail {
		need = append(need, "Mail.Read")
	}
	if !o.M365NoOneDrive {
		need = append(need, "Files.Read.All")
	}
	if o.M365Calendar {
		need = append(need, "Calendars.Read", "Contacts.Read")
	}
	if o.M365SharePoint {
		need = append(need, "Sites.Read.All")
	}
	return need
}

// m365ReadMissing are those of need that only a permission to write covers.
func m365ReadMissing(roles, need []string) []string {
	return slices.DeleteFunc(slices.Clone(need), func(n string) bool {
		base := strings.TrimSuffix(n, ".All")
		return slices.Contains(roles, base) || slices.Contains(roles, base+".All")
	})
}

// sameM365App tells whether two jobs use the same app registration.
func sameM365App(a, b JobOptions) bool {
	return strings.EqualFold(strings.TrimSpace(a.M365Tenant), strings.TrimSpace(b.M365Tenant)) &&
		strings.EqualFold(strings.TrimSpace(a.M365Client), strings.TrimSpace(b.M365Client))
}

// m365AppRefusal checks another app that an approved change brings into a job:
// it may have got more permissions since the request. An app that cannot be
// asked passes, as when a job is saved.
func (s *Server) m365AppRefusal(ctx context.Context, c jobChange) error {
	if !slices.Contains(c.Held, "m365_app") || c.After.M365App == nil || c.M365Secret == "" ||
		c.Before.M365App != nil && strings.EqualFold(c.Before.M365App.Client, c.After.M365App.Client) && strings.EqualFold(c.Before.M365App.Tenant, c.After.M365App.Tenant) {
		return nil
	}
	secret, err := s.store.m365Secret(JobOptions{M365Secret: c.M365Secret})
	if err != nil {
		return err
	}
	rights, err := s.m365RightsNow(ctx, c.After.M365App.Tenant, c.After.M365App.Client, secret)
	if err != nil {
		return nil
	}
	if len(rights.Extra) > 0 {
		return errors.New(m365RightsText(&language{}, rights.Extra, nil))
	}
	return nil
}

// m365RightsAfter notes what a finished backup said about the app. An agent
// before 0.88 does not look: then the console asks Microsoft itself.
func (s *Server) m365RightsAfter(ctx context.Context, runID int64) {
	run, err := s.store.GetRun(ctx, runID)
	if err != nil || run.JobID == nil || run.Kind != api.KindBackup || run.Status != api.StatusSuccess && run.Status != api.StatusWarning {
		return
	}
	j, err := s.store.GetJob(ctx, *run.JobID)
	if err != nil || j.Kind != JobM365 {
		return
	}
	var d api.M365Details
	if len(run.Details) > 0 {
		_ = json.Unmarshal(run.Details, &d)
	}
	note := func(ctx context.Context, rights, unasked []string, told bool) {
		if err := s.store.noteM365Rights(ctx, j.ID, j.Options.M365Client, rights, unasked, told); err != nil {
			s.log.Error("note the permissions of a Microsoft 365 app", "job", j.ID, "err", err)
		}
	}
	if d.App != "" {
		if strings.EqualFold(d.App, j.Options.M365Client) { // else the job got another app meanwhile
			note(ctx, d.ExtraRights, d.UnaskedAPIs, true)
		}
		return
	}
	secret, err := s.store.m365Secret(j.Options)
	if err != nil {
		return
	}
	s.cleanups.Add(1)
	go func() { // #nosec G118 -- a look-up that outlives the request on purpose
		defer s.cleanups.Done()
		bctx := context.WithoutCancel(ctx)
		if rights, err := s.m365RightsNow(bctx, j.Options.M365Tenant, j.Options.M365Client, secret); err == nil {
			note(bctx, rights.Extra, rights.Unasked, false)
		}
	}()
}

// m365RightsAttention lists the jobs whose app may do more than read.
func (s *Server) m365RightsAttention(ctx context.Context, l *language) []Attention {
	rows, err := s.store.db.Query(ctx, `SELECT j.id, j.name, m.rights FROM m365_rights m JOIN jobs j ON j.id=m.job_id AND lower(j.options->>'m365_client')=m.client ORDER BY j.name`)
	if err != nil {
		s.log.Error("dashboard: permissions of Microsoft 365 apps", "err", err)
		return nil
	}
	defer rows.Close()
	var out []Attention
	for rows.Next() {
		var id int64
		var name string
		var r M365Rights
		if rows.Scan(&id, &name, &r.Rights) != nil {
			return out
		}
		out = append(out, Attention{Severity: "warning", Title: name, Detail: l.T("The app of the Microsoft 365 backup may do more than read: %s", r.List()), Link: fmt.Sprintf("/jobs/%d#m365-rights", id)})
	}
	return out
}

// noteM365Rights records what was seen of the app client: rights beyond reading,
// and the APIs that gave no answer (unasked), of which the earlier ones stay.
// told: a run warned about rights.
func (s *Store) noteM365Rights(ctx context.Context, jobID int64, client string, rights, unasked []string, told bool) error {
	client = strings.ToLower(client)
	var before, beforeTold []string
	err := s.db.QueryRow(ctx, `SELECT rights, told FROM m365_rights WHERE job_id=$1 AND client=$2`, jobID, client).Scan(&before, &beforeTold)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	now, nowTold := []string{}, []string{}
	add := func(r string, told bool) {
		if !m365RightRE.MatchString(r) || slices.Contains(now, r) || len(now) >= maxM365Rights { // an agent may have sent it
			return
		}
		now = append(now, r)
		if told {
			nowTold = append(nowTold, r)
		}
	}
	for _, r := range rights {
		add(r, told || slices.Contains(beforeTold, r))
	}
	for _, r := range before {
		if api, _, _ := strings.Cut(r, ": "); slices.Contains(unasked, api) {
			add(r, slices.Contains(beforeTold, r))
		}
	}
	if len(now) == 0 {
		_, err := s.db.Exec(ctx, `DELETE FROM m365_rights WHERE job_id=$1`, jobID)
		return err
	}
	slices.Sort(now)
	_, err = s.db.Exec(ctx, `INSERT INTO m365_rights AS m (job_id, client, rights, told) VALUES($1, $2, $3, $4)
		ON CONFLICT (job_id) DO UPDATE SET client=EXCLUDED.client, rights=EXCLUDED.rights, told=EXCLUDED.told,
			noted_at=CASE WHEN m.client=EXCLUDED.client AND m.rights=EXCLUDED.rights THEN m.noted_at ELSE now() END`, jobID, client, now, nowTold)
	return err
}

// m365RightsText tells what an app may do besides reading and how to take it
// away. need are the permissions for reading it would lack then.
func m365RightsText(l *language, rights, need []string) string {
	text := l.T("The app may do more in Microsoft 365 than read: %s. A backup needs only reading permissions, and whoever takes over the agent or the console could use the others to change or delete data there.", strings.Join(rights, ", "))
	isRole := func(r string) bool { return strings.HasPrefix(r, m365.DirectoryRole+": ") }
	if slices.ContainsFunc(rights, func(r string) bool { return !isRole(r) }) {
		text += " " + l.T("Remove the permissions in the Microsoft Entra admin center: open App registrations → the app → API permissions, where each one stands under its API, and choose Revoke admin consent and then Remove permission.")
	}
	if slices.ContainsFunc(rights, isRole) {
		text += " " + l.T("Remove the directory roles in the Microsoft Entra admin center: open Roles & admins → the role → Assignments, and remove the app there.")
	}
	if len(need) > 0 {
		text += " " + l.T("Then add these application permissions and click \"Grant admin consent\": %s.", strings.Join(need, ", "))
	}
	return text
}

func (s *Server) m365RightsNow(ctx context.Context, tenant, client, secret string) (m365.Rights, error) {
	ctx, cancel := context.WithTimeout(ctx, m365TestTimeout)
	defer cancel()
	return m365.NewClient(m365.Credentials{Tenant: tenant, Client: client, Secret: secret}).Rights(ctx)
}
