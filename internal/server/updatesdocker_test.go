package server_test

import (
	"strings"
	"testing"
)

// TestSettingsNetworkEntryAndDockerUpdates (#177): outside the appliance
// the Network entry of Settings is greyed out with the reason; in a Docker
// install the Updates page shows the versions and the docker compose
// commands, never an install button.
func TestSettingsNetworkEntryAndDockerUpdates(t *testing.T) {
	t.Setenv("BACKUPZIT_CONTAINER", "docker")
	e := setup(t)
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	code, _, body := admin.do("GET", "/settings/updates", nil)
	if code != 200 {
		t.Fatalf("updates page: %d", code)
	}
	for _, want := range []string{"Installed version", "Available version", "not checked yet", "docker compose pull &amp;&amp; docker compose up -d", `data-copy="#compose-cmd"`} {
		if !strings.Contains(body, want) {
			t.Errorf("updates page in a container lacks %q", want)
		}
	}
	if strings.Contains(body, `action="/settings/updates/install"`) || strings.Contains(body, `action="/settings/updates/upload"`) {
		t.Error("updates page in a container offers to install")
	}
	if !strings.Contains(body, `<a href="/settings/network" class="off"`) || !strings.Contains(body, "its network is set on the Docker host") {
		t.Error("Network entry not greyed out with the container reason")
	}
	// The page itself still opens and says why.
	if code, _, body := admin.do("GET", "/settings/network", nil); code != 200 || !strings.Contains(body, "its network is set on the Docker host") {
		t.Errorf("network page in a container: %d", code)
	}
}

// Outside a container and the appliance (a package install) the entry
// names the appliance.
func TestSettingsNetworkEntryPackageInstall(t *testing.T) {
	t.Setenv("BACKUPZIT_CONTAINER", "")
	e := setup(t)
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	_, _, body := admin.do("GET", "/settings/email", nil)
	if !strings.Contains(body, `<a href="/settings/network" class="off"`) || !strings.Contains(body, "Only on the BackupZit appliance") {
		t.Error("Network entry not greyed out outside the appliance")
	}
	_, _, body = admin.do("GET", "/settings/updates", nil)
	if strings.Contains(body, "docker compose pull &amp;&amp;") {
		t.Error("docker compose commands outside a container")
	}
}
