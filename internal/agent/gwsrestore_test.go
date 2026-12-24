package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/gws"
)

func TestGWSRestoreResult(t *testing.T) {
	for name, c := range map[string]struct {
		res    gws.RestoreResult
		err    error
		status string
		msg    string
	}{
		"all":     {gws.RestoreResult{Total: 2, Done: 2, Places: []string{"p"}}, nil, api.StatusSuccess, "2 of 2 items restored"},
		"note":    {gws.RestoreResult{Total: 2, Done: 2, Errors: []string{"n"}}, nil, api.StatusWarning, "2 of 2"},
		"some":    {gws.RestoreResult{Total: 2, Done: 1}, nil, api.StatusWarning, "1 of 2"},
		"nothing": {gws.RestoreResult{Total: 2, Errors: []string{"n"}}, nil, api.StatusFailed, "0 of 2"},
		"early":   {gws.RestoreResult{Total: 2, Done: 1}, errors.New("cut"), api.StatusFailed, "ended early: cut"},
	} {
		out := gwsRestoreResult(&c.res, 1, time.Second, c.err)
		if out.Status != c.status || !strings.Contains(out.Message, c.msg) || !strings.Contains(out.Message, "1 time to slow down") {
			t.Errorf("%s: %s %q", name, out.Status, out.Message)
		}
		var d api.GWSRestoreDetails
		if err := json.Unmarshal(out.Details, &d); err != nil || d.Total != 2 || len(d.Places) != len(c.res.Places) {
			t.Errorf("%s: details %s", name, out.Details)
		}
	}
}

func TestGWSRestoreBadKey(t *testing.T) {
	a := &Agent{}
	if out := a.gwsRestore(context.Background(), api.Run{}); out.Status != api.StatusFailed {
		t.Errorf("no options: %+v", out)
	}
	out := a.gwsRestore(context.Background(), api.Run{GWSRestore: &api.GWSRestore{Key: `{"private_key":"TOPSECRET"}`, Paths: []string{"a"}}})
	if out.Status != api.StatusFailed || strings.Contains(out.Message, "TOPSECRET") {
		t.Errorf("bad key: %+v", out)
	}
}
