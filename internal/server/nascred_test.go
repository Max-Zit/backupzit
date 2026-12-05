package server_test

import (
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/server"
)

// 0.70 review A4: the agent writes the share's user, domain and password
// into a credentials file, one per line: a line break is refused.
func TestNASCredentialsWithoutLineBreaks(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	if _, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, "test"); err != nil {
		t.Fatal(err)
	}
	agents, _ := e.store.ListAgents(ctx)
	target, _ := e.store.CreateTarget(ctx, server.Target{Name: "store", Kind: "local", URL: t.TempDir()})
	for _, o := range []server.JobOptions{
		{NASURL: "smb://nas/data", NASUser: "u\nx=1", NASPassword: "p"},
		{NASURL: "smb://nas/data", NASUser: "u", NASPassword: "p\r\nusername=root"},
		{NASURL: "smb://nas/data", NASUser: "u", NASDomain: "D\n", NASPassword: "p"},
	} {
		_, err := e.store.CreateJob(ctx, server.Job{Kind: server.JobNAS, AgentID: agents[0].ID, TargetID: target, Name: "nas", Enabled: true, Options: o})
		if err == nil || !strings.Contains(err.Error(), "line breaks") {
			t.Errorf("accepted %q/%q: %v", o.NASUser, o.NASDomain, err)
		}
	}
}
