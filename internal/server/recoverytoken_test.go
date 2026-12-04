package server_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
)

// A3: a recovery code (meant for boot media) enrolls only recovery agents,
// even when the client claims to be a full agent; an agent code still
// enrolls a full agent.
func TestRecoveryCodeEnrollsRecoveryAgentOnly(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	enroll := func(token string, recovery bool, host string) {
		t.Helper()
		b, _ := json.Marshal(api.EnrollRequest{Token: token, Hostname: host, OS: "linux", Arch: "amd64", Version: "test", Recovery: recovery})
		resp, err := e.ts.Client().Post(e.ts.URL+api.PathEnroll, "application/json", bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("enroll %s: %d", host, resp.StatusCode)
		}
	}
	rec, _, err := e.store.CreateRecoveryToken(ctx, 30*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	enroll(rec, false, "found-usb-stick")
	agentTok, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	enroll(agentTok, false, "office-pc")
	agents, _ := e.store.ListAgents(ctx)
	got := map[string]bool{}
	for _, a := range agents {
		got[a.Hostname] = a.Recovery
	}
	if !got["found-usb-stick"] {
		t.Error("a recovery code enrolled a full agent")
	}
	if got["office-pc"] {
		t.Error("an agent code enrolled a recovery agent")
	}
}
