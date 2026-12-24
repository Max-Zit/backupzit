package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/gws"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/restorer"
)

// gwsRestore puts chosen parts of a Google Workspace backup back into the
// domain, as the service account whose key came with this run. The key
// stays in this process and is never logged.
func (a *Agent) gwsRestore(ctx context.Context, run api.Run) api.RunResult {
	src := run.GWSRestore
	if src == nil {
		return failed(errors.New("the console sent no options for the restore into Google Workspace"))
	}
	key, err := gws.ParseKey([]byte(src.Key))
	if err != nil {
		return failed(err)
	}
	client := gws.NewClient(key)
	var res *gws.RestoreResult
	err = a.withSnapshot(ctx, run, func(r *repo.Repository, sn *repo.Snapshot) (err error) {
		res, err = gws.Restore(ctx, r, sn, client, gws.RestoreOptions{Paths: src.Paths, Destination: src.Destination,
			Progress: func(done, total uint64) { a.progress(ctx, done, total, 0) }})
		return err
	})
	if res == nil {
		if err == nil {
			err = errors.New("the restore gave no result")
		}
		return failed(err)
	}
	throttled, waited := client.Throttled()
	return gwsRestoreResult(res, throttled, waited, err)
}

// gwsRestoreResult reports what a restore did; err ended it early.
func gwsRestoreResult(res *gws.RestoreResult, throttled int, waited time.Duration, err error) api.RunResult {
	stats, _ := json.Marshal(restorer.Stats{Files: res.Done, Bytes: res.Bytes})
	places := res.Places
	if len(places) > 200 {
		places = append(places[:200:200], fmt.Sprintf("... and %d more", len(places)-200))
	}
	details, _ := json.Marshal(api.GWSRestoreDetails{Places: places, Total: res.Total})
	out := api.RunResult{Status: api.StatusSuccess, Stats: stats, Details: details, Errors: res.Errors}
	msg := []string{fmt.Sprintf("%d of %s restored into Google Workspace", res.Done, count(int(res.Total), "item", "items"))} // #nosec G115 -- a count
	if throttled > 0 {
		msg = append(msg, fmt.Sprintf("Google asked %s to slow down (waited %s)", count(throttled, "time", "times"), waited.Round(time.Second)))
	}
	switch {
	case err != nil:
		out.Status = api.StatusFailed
		msg = append([]string{fmt.Sprintf("The restore ended early: %v", err)}, msg...)
	case res.Done == 0 && res.Total > 0:
		out.Status = api.StatusFailed
	case len(res.Errors) > 0 || res.Done < res.Total:
		out.Status = api.StatusWarning
	}
	out.Message = strings.Join(msg, ". ")
	return out
}
