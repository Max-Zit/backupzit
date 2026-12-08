package server_test

import (
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/server"
)

// fourEyesPair turns four-eyes on with two administrators and returns
// their clients (the second one decides).
func fourEyesPair(t *testing.T, e *env) (admin, admin2 *client) {
	t.Helper()
	admin = newClient(t, e)
	admin.login("admin", "admin-pass-123")
	if _, loc, _ := admin.do("POST", "/users", url.Values{"reauth_password": {"admin-pass-123"}, "username": {"admin2"}, "role": {"admin"},
		"password": {"correct-horse-9"}, "password2": {"correct-horse-9"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("create admin2: %s", loc)
	}
	if _, loc, _ := admin.do("POST", "/settings/four-eyes", url.Values{"four_eyes": {"on"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("four-eyes on: %s", loc)
	}
	admin2 = newClient(t, e)
	admin2.login("admin2", "correct-horse-9")
	return admin, admin2
}

func newestPending(t *testing.T, e *env, action string) int64 {
	t.Helper()
	var id int64
	_ = e.pool.QueryRow(e.ctx, `SELECT id FROM approvals WHERE status='pending' AND action=$1 ORDER BY id DESC LIMIT 1`, action).Scan(&id)
	return id
}

// 0.72 review R2-4: an approved "Remove storage target" checks again that
// the console backup does not use the target (it may have been chosen for
// it after the request).
func TestApprovedTargetDeleteChecksConsoleBackup(t *testing.T) {
	e := setup(t)
	admin, admin2 := fourEyesPair(t, e)
	tid, err := e.store.CreateTarget(e.ctx, server.Target{Name: "nas", Kind: "local", URL: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if _, loc, _ := admin.do("POST", fmt.Sprintf("/targets/%d/delete", tid), url.Values{}); !strings.Contains(loc, "msg=Waiting") {
		t.Fatalf("not held: %s", loc)
	}
	id := newestPending(t, e, "storage.delete")
	if err := e.store.SetSetting(e.ctx, "console_backup", server.ConsoleBackupSettings{Enabled: true, TargetID: tid, Hour: 3, Keep: 2}); err != nil {
		t.Fatal(err)
	}
	if _, loc, _ := admin2.do("POST", fmt.Sprintf("/approvals/%d/approve", id), url.Values{}); !strings.Contains(loc, "err=") {
		t.Errorf("approved although the console backup uses the target: %s", loc)
	}
	if _, err := e.store.GetTarget(e.ctx, tid); err != nil {
		t.Errorf("target removed: %v", err)
	}
}
