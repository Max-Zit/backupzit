package server_test

import (
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The Updates page shows the saved settings (defaults: official source,
// notifications and agent updates on), so saving again keeps them.
func TestUpdateSettingsPage(t *testing.T) {
	e := setup(t)
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	_, _, body := admin.do("GET", "/settings/updates", nil)
	if !strings.Contains(body, `name="notify" checked`) || !strings.Contains(body, `name="auto_agents" checked`) ||
		!strings.Contains(body, `placeholder="https://github.com/Max-Zit/backupzit/releases/latest/download"`) {
		t.Error("defaults not shown")
	}
	src := t.TempDir()
	if _, loc, _ := admin.do("POST", "/settings/updates", url.Values{"source": {src}, "auto_agents": {"on"}, "reauth_password": {"admin-pass-123"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("save: %s", loc)
	}
	_, _, body = admin.do("GET", "/settings/updates", nil)
	if !strings.Contains(body, `value="`+src+`"`) || strings.Contains(body, `name="notify" checked`) || !strings.Contains(body, `name="auto_agents" checked`) {
		t.Error("saved settings not shown")
	}
}

// #112: the Updates page shows the space agent packages use and removes
// those of old versions on request; files without a version stay.
func TestUpdateCleanupOldAgentVersions(t *testing.T) {
	e := setup(t)
	dist := t.TempDir()
	e.srv.DistDir = dist
	e.srv.Version = "0.66.0"
	for _, f := range []string{"backupzit-agent-0.64.0-x64.msi", "agent-manifest-0.64.0.json", "backupzit-agent-0.65.0-x64.msi", "backupzit-agent-0.66.0-x64.msi", "backupzit-recovery.iso"} {
		if err := os.WriteFile(filepath.Join(dist, f), make([]byte, 1024), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	_, _, body := admin.do("GET", "/settings/updates", nil)
	if !strings.Contains(body, `name="keep_agent_versions" min="0" max="100" value="2"`) || !strings.Contains(body, "0.64.0") || !strings.Contains(body, "/settings/updates/cleanup") {
		t.Fatal("the page does not show the old versions")
	}
	if _, loc, _ := admin.do("POST", "/settings/updates", url.Values{"keep_agent_versions": {"101"}}); !strings.Contains(unflash(loc), "keep 0 (all) to 100") {
		t.Fatalf("101 accepted: %s", unflash(loc))
	}
	if _, loc, _ := admin.do("POST", "/settings/updates", url.Values{"keep_agent_versions": {"1"}, "auto_agents": {"on"}, "notify": {"on"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("save: %s", unflash(loc))
	}
	if _, loc, _ := admin.do("POST", "/settings/updates/cleanup", nil); !strings.Contains(loc, "msg=") {
		t.Fatalf("cleanup: %s", unflash(loc))
	}
	left, _ := os.ReadDir(dist)
	var names []string
	for _, f := range left {
		names = append(names, f.Name())
	}
	if strings.Join(names, " ") != "backupzit-agent-0.66.0-x64.msi backupzit-recovery.iso" {
		t.Fatalf("left: %v", names)
	}
	entries, _ := e.store.ListAudit(e.ctx, 10)
	found := false
	for _, a := range entries {
		found = found || (a.Action == "update.cleanup" && strings.Contains(a.Detail, "0.65.0, 0.64.0"))
	}
	if !found {
		t.Error("no audit entry")
	}
}
