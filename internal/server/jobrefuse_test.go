package server_test

import (
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/server"
)

// F7, F9: jobs that cannot work are refused when saved: a NAS share job on a
// Mac agent, and a files job on Windows with a network path.
func TestJobsThatCannotWorkAreRefused(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	ids := map[string]int64{}
	for host, osName := range map[string]string{"win1": "windows", "mac1": "darwin", "lin1": "linux"} {
		token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
		if _, err := e.store.EnrollAgent(ctx, api.EnrollRequest{Token: token, Hostname: host, OS: osName, Arch: "amd64", Version: "0.64.0"}); err != nil {
			t.Fatal(err)
		}
	}
	agents, _ := e.store.ListAgents(ctx)
	for _, a := range agents {
		ids[a.Hostname] = a.ID
	}
	target, _ := e.store.CreateTarget(ctx, server.Target{Name: "store", Kind: "local", URL: t.TempDir()})
	files := func(host string, paths ...string) error {
		_, err := e.store.CreateJob(ctx, server.Job{Kind: server.JobFiles, AgentID: ids[host], TargetID: target, Name: "f-" + host + fmt.Sprint(len(paths)), Enabled: true, Paths: paths})
		return err
	}
	for _, p := range []string{`\\nas01\data`, `//nas01/data`, `\\?\UNC\nas01\data\docs`, ` \\nas01\data`} {
		if err := files("win1", `C:\Users`, p); err == nil || !strings.Contains(err.Error(), "NAS shares job") {
			t.Errorf("windows files job with %q: %v", p, err)
		}
	}
	if err := files("win1", `C:\Users`, `D:\Data`, `\\?\C:\Very\Long`); err != nil {
		t.Errorf("windows files job with local paths: %v", err)
	}
	if err := files("lin1", "/srv", "/mnt/nas"); err != nil {
		t.Errorf("linux files job: %v", err)
	}
	nas := func(host string) error {
		_, err := e.store.CreateJob(ctx, server.Job{Kind: server.JobNAS, AgentID: ids[host], TargetID: target, Name: "nas-" + host, Enabled: true,
			Paths: []string{"projects"}, Options: server.JobOptions{NASURL: "smb://nas01/data", NASUser: "backup", NASPassword: "pw"}})
		return err
	}
	if err := nas("mac1"); err == nil || !strings.Contains(err.Error(), "does not connect shares") {
		t.Errorf("NAS job on a Mac: %v", err)
	}
	for _, host := range []string{"win1", "lin1"} {
		if err := nas(host); err != nil {
			t.Errorf("NAS job on %s: %v", host, err)
		}
	}
}

// F8: the storage target of the console backup cannot be removed while the
// console backup is on.
func TestConsoleBackupTargetNotRemovable(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	tid, err := e.store.CreateTarget(ctx, server.Target{Name: "offsite", Kind: "sftp", URL: "sftp://u@offsite:22/bz", SFTPHostKey: "SHA256:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", SFTPPassword: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.store.SetSetting(ctx, "console_backup", server.ConsoleBackupSettings{Enabled: true, TargetID: tid, Hour: 2, Keep: 14}); err != nil {
		t.Fatal(err)
	}
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	_, loc, _ := admin.do("POST", fmt.Sprintf("/targets/%d/delete", tid), url.Values{})
	if msg, _ := url.QueryUnescape(loc); !strings.Contains(msg, "The console backup uses this storage target") {
		t.Errorf("remove the console backup's target: %s", msg)
	}
	if _, err := e.store.GetTarget(ctx, tid); err != nil {
		t.Fatalf("the console backup's target was removed: %v", err)
	}
	// Console backup off: the target can go.
	if err := e.store.SetSetting(ctx, "console_backup", server.ConsoleBackupSettings{Enabled: false, TargetID: tid}); err != nil {
		t.Fatal(err)
	}
	admin.do("POST", fmt.Sprintf("/targets/%d/delete", tid), url.Values{})
	if _, err := e.store.GetTarget(ctx, tid); err == nil {
		t.Error("target not removed after the console backup was switched off")
	}
}
