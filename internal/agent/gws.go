package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/gws"
	"github.com/max-zit/backupzit/internal/repo"
)

// gwsBackup reads Google Workspace accounts and shared drives through
// Google's APIs; any agent that reaches the internet can do it. The previous
// backup of the job is the parent: messages and files that did not change
// are not downloaded again.
func (a *Agent) gwsBackup(ctx context.Context, run api.Run) api.RunResult {
	src := run.GWS
	key, err := gws.ParseKey([]byte(src.Key))
	if err != nil {
		return failed(fmt.Errorf("Google Workspace: %w", err))
	}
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
	c := gws.NewClient(key)
	_, domain, _ := strings.Cut(src.Admin, "@")
	res, err := gws.Backup(ctx, r, c, gws.Options{
		Admin:           src.Admin,
		Users:           run.Paths,
		Gmail:           src.Gmail,
		Drive:           src.Drive,
		Calendar:        src.Calendar,
		SharedDrives:    src.SharedDrives,
		SharedDriveIDs:  src.SharedDriveIDs,
		ExcludeUsers:    src.ExcludeUsers,
		NoDrive:         src.NoDrive,
		ExcludeDriveIDs: src.ExcludeDriveIDs,
		SpamTrash:       src.SpamTrash,
		Ignore:          src.Ignore,
		Parent:          parent,
		Hostname:        "gws-" + strings.ToLower(domain),
		Version:         a.version,
		Tags:            []string{fmt.Sprintf("run:%d", run.ID), jobTag(run.JobID)},
		Progress:        func(s *repo.SnapshotStats) { a.progress(ctx, s.BytesRead, 0, s.Files) },
	})
	if err != nil {
		return failed(fmt.Errorf("Google Workspace: %w", err))
	}
	out := gwsResult(res)
	if n, wait := c.Throttled(); n > 0 {
		out.Message += fmt.Sprintf(". Google asked %d times to slow down (waited %s)", n, wait.Round(time.Second))
	}
	_ = lock.Unlock() // retention needs an exclusive lock
	return a.withRetention(ctx, r, run, out)
}

// gwsDetails are the details of a Google Workspace backup run: the paths of
// single items that could not be read, which the console offers to ignore,
// and how many were ignored.
type gwsDetails struct {
	ItemErrors []string `json:"gws_item_errors,omitempty"`
	Ignored    int      `json:"gws_ignored,omitempty"`
}

// gwsResult tells what a backup did.
func gwsResult(res *gws.Result) api.RunResult {
	sn := res.Snapshot
	stats, _ := json.Marshal(sn.Stats)
	out := api.RunResult{Status: api.StatusSuccess, SnapshotID: sn.ID.String(), Stats: stats, Errors: sn.Stats.Errors}
	var parts []string
	if len(res.Accounts) > 0 {
		parts = append(parts, count(len(res.Accounts), "account", "accounts")+": "+strings.Join(res.Accounts, ", "))
	}
	if len(res.Drives) > 0 {
		parts = append(parts, count(len(res.Drives), "shared drive", "shared drives")+": "+strings.Join(res.Drives, ", "))
	}
	if len(res.Skipped) > 0 {
		// Never silently: nobody should believe there is a new backup.
		list, more := res.Skipped, ""
		if len(list) > 20 {
			list, more = list[:20], fmt.Sprintf(" and %d more", len(list)-20)
		}
		parts = append(parts, "Not backed up, without the chosen services or not active: "+strings.Join(list, ", ")+more)
	}
	if res.NotExported > 0 {
		parts = append(parts, count(res.NotExported, "Google file has", "Google files have")+" no form to download (forms, sites, maps)")
	}
	if res.Ignored > 0 {
		// Said once, not per item: nothing is left out silently.
		parts = append(parts, count(res.Ignored, "item", "items")+" skipped as ignored (see the job's ignored items)")
	}
	out.Message = strings.Join(parts, ". ")
	if len(res.ItemErrors) > 0 || res.Ignored > 0 {
		out.Details, _ = json.Marshal(gwsDetails{ItemErrors: res.ItemErrors, Ignored: res.Ignored})
	}
	if n := len(sn.Stats.Errors); n > 0 {
		out.Status = api.StatusWarning
		if res.MailLeft > 0 {
			out.Message = count(res.MailLeft, "message is", "messages are") + " left for the next run. " + out.Message
		}
		if len(res.ItemErrors) > 0 || res.MailLeft == 0 {
			out.Message = count(n, "message, file or folder", "messages, files or folders") + " could not be read. " + out.Message
		}
	}
	return out
}
