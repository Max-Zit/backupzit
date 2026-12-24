package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/gws"
	"github.com/max-zit/backupzit/internal/repo"
)

func TestGWSResult(t *testing.T) {
	sn := &repo.Snapshot{}
	res := &gws.Result{Snapshot: sn, Accounts: []string{"a@x.com"}, Drives: []string{"Team"}, Skipped: []string{"b@x.com (suspended)"}, NotExported: 1}
	out := gwsResult(res)
	if out.Status != api.StatusSuccess || out.Details != nil || out.Message != "1 account: a@x.com. 1 shared drive: Team. "+
		"Not backed up, without the chosen services or not active: b@x.com (suspended). 1 Google file has no form to download (forms, sites, maps)" {
		t.Errorf("%+v", out)
	}
	sn.Stats.Errors = []string{"a@x.com/Gmail: 5 messages are left"}
	res.MailLeft = 5
	if out = gwsResult(res); out.Status != api.StatusWarning || !strings.HasPrefix(out.Message, "5 messages are left for the next run. 1 account") {
		t.Errorf("%+v", out)
	}
	res.ItemErrors, res.Ignored = []string{"p"}, 2
	if out = gwsResult(res); string(out.Details) != `{"gws_item_errors":["p"],"gws_ignored":2}` {
		t.Errorf("details %s", out.Details)
	}
}

// A run with a bad key ends before a repository is opened, and does not show
// the key.
func TestGWSBadKey(t *testing.T) {
	out := (&Agent{}).backup(context.Background(), api.Run{GWS: &api.GWSSource{Key: "s3cret", Admin: "a@x.com"}})
	if out.Status != api.StatusFailed || !strings.Contains(out.Message, "service account key") || strings.Contains(out.Message, "s3cret") {
		t.Errorf("%+v", out)
	}
}
