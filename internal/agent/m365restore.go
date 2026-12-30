package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/m365"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/restorer"
)

// m365Restore puts chosen parts of a Microsoft 365 backup back into the
// tenant. It checks the choice, asks for the sign-in through the run's
// progress, and restores with the tokens it gets, which stay in this
// process: after a restart of the agent the restore is started again.
func (a *Agent) m365Restore(ctx context.Context, run api.Run) api.RunResult {
	src := run.M365Restore
	if src == nil {
		return failed(errors.New("the console sent no options for the restore into Microsoft 365"))
	}
	var plan *m365.RestorePlan
	// The repository is not kept locked while people sign in.
	err := a.withSnapshot(ctx, run, func(r *repo.Repository, sn *repo.Snapshot) (err error) {
		tenant := src.Tenant
		// The snapshot itself says which tenant it is of: the job may have
		// been changed since.
		if t, ok := strings.CutPrefix(sn.Hostname, "m365-"); ok && t != "" {
			tenant = t
		}
		plan, err = m365.PlanRestore(ctx, r, sn, m365.RestoreOptions{
			Tenant: tenant, Client: src.Client, Paths: src.Paths, Destination: src.Destination, Sites: sn.M365Sites, IDs: sn.M365IDs, Holders: src.Holders,
			SignIn: func(s m365.SignIn) {
				a.log.Info("waiting for the sign-in to Microsoft 365", "run", run.ID, "until", s.Until.Format(time.RFC3339))
				a.progressStage(ctx, "m365-sign-in", 0, 0)
				a.progressSignIn(ctx, api.M365SignIn{Code: s.Code, URL: s.URL, Until: &s.Until})
			},
			SignedIn: func(account string) {
				a.log.Info("signed in to Microsoft 365", "run", run.ID, "account", account)
				a.progressStage(ctx, "", 0, 0)
				a.progressSignIn(ctx, api.M365SignIn{Account: account})
			},
			Progress: func(bytes, total, items uint64) { a.progress(ctx, bytes, total, items) },
		})
		return err
	})
	if err != nil {
		return failed(err)
	}
	session, err := plan.SignInRestore(ctx)
	if err != nil {
		return failed(err)
	}
	defer session.Close()
	var res *m365.RestoreResult
	err = a.withSnapshot(ctx, run, func(r *repo.Repository, _ *repo.Snapshot) (err error) {
		res, err = session.Run(ctx, r)
		return err
	})
	if res == nil {
		return failed(err)
	}
	return m365RestoreResult(res, err)
}

// m365RestoreResult reports what a restore did; err ended it early.
func m365RestoreResult(res *m365.RestoreResult, err error) api.RunResult {
	stats, _ := json.Marshal(restorer.Stats{Files: res.Items, Dirs: res.Folders, Bytes: res.Bytes})
	places := res.Places
	if len(places) > 200 {
		places = append(places[:200:200], fmt.Sprintf("... and %d more", len(places)-200))
	}
	details, _ := json.Marshal(api.M365RestoreDetails{Account: res.Account, TenantID: res.TenantID, Places: places, Total: res.Total})
	out := api.RunResult{Status: api.StatusSuccess, Stats: stats, Details: details, Errors: res.Errors}
	msg := []string{fmt.Sprintf("Signed in as %s. %d of %s restored into Microsoft 365", res.Account, res.Items, count(int(res.Total), "item", "items"))} // #nosec G115 -- a count
	if n := len(res.ByAddress); n > 0 {
		names := res.ByAddress
		if n > 5 {
			names = append(names[:5:5], fmt.Sprintf("%d more", n-5))
		}
		msg = append(msg, fmt.Sprintf("Restored by address only (%s): the backup holds no account IDs (made before 0.84), or the console could not look up who has the address now. Check that it still belongs to the same account", strings.Join(names, ", ")))
	}
	if res.ZonelessSeries > 0 {
		msg = append(msg, fmt.Sprintf("%s from a backup that did not record the time zone repeat at the same UTC time: check them after a daylight saving change", count(int(res.ZonelessSeries), "recurring event", "recurring events"))) // #nosec G115 -- a count
	}
	if res.Throttled > 0 {
		msg = append(msg, fmt.Sprintf("Microsoft 365 asked %d times to slow down (waited %s)", res.Throttled, res.Waited.Round(time.Second)))
	}
	switch {
	case err != nil:
		out.Status = api.StatusFailed
		msg = append([]string{fmt.Sprintf("The restore ended early: %v", err)}, msg...)
	case res.Items == 0 && res.Total > 0:
		out.Status = api.StatusFailed
	case len(res.Errors) > 0 || res.Items < res.Total:
		out.Status = api.StatusWarning
	}
	out.Message = strings.Join(msg, ". ")
	return out
}

// withSnapshot runs fn with the run's snapshot, its repository open and
// locked against retention.
func (a *Agent) withSnapshot(ctx context.Context, run api.Run, fn func(*repo.Repository, *repo.Snapshot) error) error {
	r, closeRepo, err := a.openRepo(ctx, run.Repository, false)
	if err != nil {
		return fmt.Errorf("open repository: %w", err)
	}
	defer closeRepo()
	lock, err := r.Lock(ctx, false, lockWait)
	if err != nil {
		return err
	}
	defer lock.Unlock()
	sn, err := r.LoadSnapshot(ctx, run.SnapshotID)
	if err != nil {
		return err
	}
	return fn(r, sn)
}
