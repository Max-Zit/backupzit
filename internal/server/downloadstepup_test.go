package server_test

import (
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/server"
)

// 0.72 review (step-up asymmetry): downloading files of a disk image or a
// VM disk asks for the password or the two-factor code, like showing a
// recovery key, so a stolen session alone cannot carry decrypted system
// files out of the backups. Downloads from file backups do not ask (they
// are covered by the file browser tests).
func TestImageAndVMDownloadNeedConfirmation(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	tid, err := e.store.CreateTarget(ctx, server.Target{Name: "nas", Kind: "local", URL: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	if _, err := e.store.EnrollAgent(ctx, api.EnrollRequest{Token: token, Hostname: "pc1", OS: "windows", Arch: "amd64", Version: "test"}); err != nil {
		t.Fatal(err)
	}
	agents, _ := e.store.ListAgents(ctx)
	repoURL := filepath.Join(t.TempDir(), "pc1")
	var imgRun, vmRun int64
	if err := e.pool.QueryRow(ctx, `INSERT INTO runs(agent_id, kind, trigger, status, repo_url, target_id, snapshot_id, started_at, finished_at)
		VALUES ($1, 'image-backup', 'manual', 'success', $2, $3, 'abcd', now(), now()) RETURNING id`, agents[0].ID, repoURL, tid).Scan(&imgRun); err != nil {
		t.Fatal(err)
	}
	if err := e.pool.QueryRow(ctx, `INSERT INTO runs(agent_id, kind, trigger, status, repo_url, target_id, snapshot_id, details, started_at, finished_at)
		VALUES ($1, 'vm-backup', 'manual', 'success', $2, $3, 'abcd', '{"guests":[{"vmid":100,"type":"qemu","name":"web"}]}', now(), now()) RETURNING id`, agents[0].ID, repoURL, tid).Scan(&vmRun); err != nil {
		t.Fatal(err)
	}
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	for _, c := range []struct {
		name, path string
		form       url.Values
	}{
		{"image", fmt.Sprintf("/runs/%d/image-download", imgRun), url.Values{"part": {"1"}, "path": {`\`}, "sel": {`\Windows\System32\config\SAM`}}},
		{"VM", fmt.Sprintf("/runs/%d/vmdownload", vmRun), url.Values{"vmid": {"100"}, "path": {"/"}, "sel": {"/etc/shadow"}}},
	} {
		_, loc, _ := admin.do("POST", c.path, c.form)
		if !strings.Contains(unflash(loc), "Enter your password to confirm") {
			t.Errorf("%s download without confirmation: %s", c.name, unflash(loc))
		}
		c.form.Set("reauth_password", "wrong-password-1")
		if _, loc, _ = admin.do("POST", c.path, c.form); !strings.Contains(unflash(loc), "Enter your password to confirm") {
			t.Errorf("%s download with a wrong password: %s", c.name, unflash(loc))
		}
		// With the password it goes on (and fails later: there is no
		// repository behind this test run).
		c.form.Set("reauth_password", "admin-pass-123")
		if _, loc, _ = admin.do("POST", c.path, c.form); strings.Contains(unflash(loc), "password") {
			t.Errorf("%s download with the password still asks for it: %s", c.name, unflash(loc))
		}
	}
}
