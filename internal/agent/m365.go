package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/m365"
	"github.com/max-zit/backupzit/internal/repo"
)

// m365Backup reads Microsoft 365 mailboxes and OneDrives through
// Microsoft Graph; any agent that reaches the internet can do it. The
// previous backup of the job is the parent: messages and files that did
// not change are not downloaded again.
func (a *Agent) m365Backup(ctx context.Context, run api.Run) api.RunResult {
	src := run.M365
	r, closeRepo, err := a.openRepo(ctx, run.Repository, true)
	if err != nil {
		return failed(fmt.Errorf("open repository: %w", err))
	}
	defer closeRepo()
	lock, err := r.Lock(ctx, false, lockWait)
	if err != nil {
		return failed(err)
	}
	defer lock.Unlock()
	parent, err := lastJobSnapshot(ctx, r, run)
	if err != nil {
		return failed(err)
	}
	c := m365.NewClient(m365.Credentials{Tenant: src.Tenant, Client: src.Client, Secret: src.Secret})
	res, err := m365.Backup(ctx, r, c, m365.Options{
		Users:        run.Paths,
		Mail:         src.Mail,
		OneDrive:     src.OneDrive,
		Calendar:     src.Calendar,
		SharePoint:   src.SharePoint,
		Sites:        src.Sites,
		ExcludeUsers: src.ExcludeUsers,
		ExcludeSites: src.ExcludeSites,
		NoOneDrive:   src.ExcludeOneDrive,
		Ignore:       src.Ignore,
		Forget:       src.Forget,
		Parent:       parent,
		Hostname:     "m365-" + src.Tenant,
		Version:      a.version,
		Tags:         []string{fmt.Sprintf("run:%d", run.ID), jobTag(run.JobID)},
		Progress:     func(s *repo.SnapshotStats) { a.progress(ctx, s.BytesRead, 0, s.Files) },
		Working:      func(at string) { a.progressPath(ctx, at) },
	})
	if err != nil {
		return failed(fmt.Errorf("Microsoft 365: %w", err))
	}
	sn := res.Snapshot
	stats, _ := json.Marshal(sn.Stats)
	out := api.RunResult{Status: api.StatusSuccess, SnapshotID: sn.ID.String(), Stats: stats, Errors: sn.Stats.Errors}
	var parts []string
	if len(res.Accounts) > 0 {
		parts = append(parts, count(len(res.Accounts), "account", "accounts")+": "+strings.Join(res.Accounts, ", "))
	}
	if len(res.Sites) > 0 {
		parts = append(parts, count(len(res.Sites), "SharePoint site", "SharePoint sites")+": "+strings.Join(res.Sites, ", "))
	}
	out.Message = strings.Join(parts, ". ")
	if len(res.Skipped) > 0 {
		out.Message += fmt.Sprintf(". %s without mailbox or OneDrive skipped", count(len(res.Skipped), "account", "accounts"))
	}
	if len(res.Locked) > 0 {
		// Never silently: nobody should believe there is a new backup (#195).
		list := res.Locked
		more := ""
		if len(list) > 20 {
			more = fmt.Sprintf(" and %d more", len(list)-20)
			list = list[:20]
		}
		out.Message += fmt.Sprintf(". Locked or no longer there in Microsoft 365, not backed up (the state of the last backup is kept): %s%s", strings.Join(list, ", "), more)
	}
	if n, wait := c.Throttled(); n > 0 {
		out.Message += fmt.Sprintf(". Microsoft 365 asked %d times to slow down (waited %s)", n, wait.Round(time.Second))
	}
	if res.Ignored > 0 {
		// Said once, not per item: nothing is left out silently (#182).
		out.Message += fmt.Sprintf(". %s skipped as ignored (see the job's ignored items)", count(res.Ignored, "item", "items"))
	}
	if len(res.Renamed) > 0 {
		out.Message += ". New addresses, enter them in the job: " + strings.Join(res.Renamed, ", ")
	}
	d := api.M365Details{ItemErrors: res.ItemErrors, Ignored: res.Ignored, Back: res.Back, GoneKnown: true}
	for _, g := range res.Gone {
		d.Gone = append(d.Gone, api.M365Gone{Name: g.Name, Since: g.Since})
	}
	out.Details, _ = json.Marshal(d)
	if len(d.Gone) > 0 {
		// The console names them once; every run only says how many.
		out.Message += fmt.Sprintf(". %s no longer in Microsoft 365, their last state is kept", count(len(d.Gone), "account or site", "accounts or sites"))
	}
	// What the app may do besides reading.
	if rights, err := c.Rights(ctx); err == nil {
		d.App, d.ExtraRights, d.UnaskedAPIs = src.Client, rights.Extra, rights.Unasked
		out.Details, _ = json.Marshal(d)
		if len(rights.Unasked) > 0 {
			a.log.Info("Microsoft 365: what the app may do could not be asked", "run", run.ID, "apis", strings.Join(rights.Unasked, ", "))
		}
	}
	if len(d.ExtraRights) > 0 {
		out.Message += fmt.Sprintf(". The app may do more in Microsoft 365 than read (%s): remove these rights, see the page of the job", strings.Join(d.ExtraRights, ", "))
		if src.RightsKnown && slices.ContainsFunc(d.ExtraRights, func(r string) bool { return !slices.Contains(src.ToldRights, r) }) {
			out.Status = api.StatusWarning // once; the console goes on showing it
		}
	}
	if len(sn.Stats.Errors) > 0 {
		out.Status = api.StatusWarning
		out.Message = fmt.Sprintf("%d messages, files or folders could not be read. %s", len(sn.Stats.Errors), out.Message)
	}
	_ = lock.Unlock() // retention needs an exclusive lock
	return a.withRetention(ctx, r, run, out)
}

// lastJobSnapshot is the newest snapshot of the run's job, or nil; never
// one the console recorded as imported (G3).
func lastJobSnapshot(ctx context.Context, r *repo.Repository, run api.Run) (*repo.Snapshot, error) {
	if run.JobID == 0 {
		return nil, nil
	}
	// One damaged file among the snapshots must not stop every backup.
	sns, _, err := r.ListReadableSnapshots(ctx)
	if err != nil {
		return nil, err
	}
	var last *repo.Snapshot
	foreign := foreignFilter(run)
	for _, sn := range sns {
		if hasTag(sn, jobTag(run.JobID)) && !foreign(sn) && (last == nil || sn.Time.After(last.Time)) {
			last = sn
		}
	}
	return last, nil
}
