package server_test

import (
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/server"
)

// B3: showing a recovery key or sheet and creating enrollment or recovery
// codes ask for the password first; a wrong one gets nothing.
func TestStepUpForKeysAndCodes(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	id, err := e.store.CreateTarget(ctx, server.Target{Name: "enc", Kind: "local", URL: t.TempDir(), Encrypted: true})
	if err != nil {
		t.Fatal(err)
	}
	tgt, _ := e.store.GetTarget(ctx, id)
	for _, p := range []string{fmt.Sprintf("/targets/%d/recovery-key", id), fmt.Sprintf("/targets/%d/recovery-sheet", id), "/agents/token", "/recovery/token"} {
		_, _, page := admin.do("POST", p, url.Values{})
		if strings.Contains(page, tgt.RecoveryKey) || strings.Contains(page, `id="tok"`) || strings.Contains(page, `id="rtok"`) || !strings.Contains(page, `name="confirm" value="1"`) {
			t.Errorf("%s without confirmation: no confirmation page or secret shown", p)
		}
		_, loc, page := admin.do("POST", p, url.Values{"confirm": {"1"}, "reauth_password": {"wrong-password"}})
		if !strings.Contains(loc, "err=") || strings.Contains(page, tgt.RecoveryKey) {
			t.Errorf("%s with a wrong password: %s", p, loc)
		}
		_, _, page = admin.do("POST", p, url.Values{"confirm": {"1"}, "reauth_password": {"admin-pass-123"}})
		if !strings.Contains(page, tgt.RecoveryKey) && !strings.Contains(page, `id="tok"`) && !strings.Contains(page, `id="rtok"`) {
			t.Errorf("%s with the password: nothing shown", p)
		}
	}
}
