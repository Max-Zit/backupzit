package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
)

// setUserMode switches user mode on for one test.
func setUserMode(t *testing.T) {
	t.Helper()
	SetUserMode(true)
	t.Cleanup(func() { SetUserMode(false) })
}

func TestWithoutRoot(t *testing.T) {
	for _, c := range []struct {
		goos string
		euid int
		want bool
	}{
		{"linux", 1000, true},
		{"linux", 0, false},
		{"windows", -1, false},
		{"darwin", 501, false}, // the macOS agent is a LaunchDaemon of root
	} {
		if got := withoutRoot(c.goos, c.euid); got != c.want {
			t.Errorf("withoutRoot(%s, %d) = %v, want %v", c.goos, c.euid, got, c.want)
		}
	}
}

func TestUserStateDir(t *testing.T) {
	home := t.TempDir()
	state := t.TempDir()
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	if got, want := userStateDirFrom(env(nil), home), filepath.Join(home, ".local", "state", "backupzit"); got != want {
		t.Errorf("without XDG_STATE_HOME: %q, want %q", got, want)
	}
	if got, want := userStateDirFrom(env(map[string]string{"XDG_STATE_HOME": state}), home), filepath.Join(state, "backupzit"); got != want {
		t.Errorf("with XDG_STATE_HOME: %q, want %q", got, want)
	}
	// A relative XDG_STATE_HOME is ignored (the XDG rule); no home: none.
	if got, want := userStateDirFrom(env(map[string]string{"XDG_STATE_HOME": "rel"}), home), filepath.Join(home, ".local", "state", "backupzit"); got != want {
		t.Errorf("relative XDG_STATE_HOME: %q, want %q", got, want)
	}
	if got := userStateDirFrom(env(nil), ""); got != "" {
		t.Errorf("no home: %q, want none", got)
	}
}

func TestUserSocketPath(t *testing.T) {
	runtimeDir := t.TempDir()
	state := filepath.Join(t.TempDir(), "backupzit")
	long := filepath.Join(t.TempDir(), strings.Repeat("x", 120))
	env := func(dir string) func(string) string {
		return func(k string) string {
			if k == "XDG_RUNTIME_DIR" {
				return dir
			}
			return ""
		}
	}
	isPrivate := func(ok ...string) func(string) bool {
		return func(d string) bool {
			for _, o := range ok {
				if d == o {
					return true
				}
			}
			return false
		}
	}
	prepared := func(string) error { return nil }
	cases := []struct {
		name    string
		runtime string
		private func(string) bool
		prepare func(string) error
		want    string
	}{
		{"runtime folder", runtimeDir, isPrivate(runtimeDir, state), prepared, filepath.Join(runtimeDir, "backupzit-agent.sock")},
		{"no XDG_RUNTIME_DIR: state folder", "", isPrivate(state), prepared, filepath.Join(state, "agent.sock")},
		{"runtime folder open to others: state folder", runtimeDir, isPrivate(state), prepared, filepath.Join(state, "agent.sock")},
		{"relative XDG_RUNTIME_DIR ignored", "run", isPrivate("run", state), prepared, filepath.Join(state, "agent.sock")},
		{"state folder cannot be made: no socket", "", isPrivate(state), func(string) error { return errors.New("read-only") }, ""},
		{"state folder not private: no socket", "", isPrivate(), prepared, ""},
		{"path too long for a socket: state folder", long, isPrivate(long, state), prepared, filepath.Join(state, "agent.sock")},
	}
	for _, c := range cases {
		if got := userSocketPathFrom(env(c.runtime), state, c.private, c.prepare); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
	if got := userSocketPathFrom(env(""), "", isPrivate(), prepared); got != "" {
		t.Errorf("no state folder: %q, want none", got)
	}
}

// In user mode the agent's working files go to the user's own folder.
func TestUserModeStateDir(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	system := stateDir()
	setUserMode(t)
	want := filepath.Join(state, "backupzit")
	if got := stateDir(); got != want {
		t.Fatalf("stateDir in user mode = %q, want %q", got, want)
	}
	if got := RetainCachePath(); got != filepath.Join(want, "retain-cache.json") {
		t.Errorf("RetainCachePath = %q", got)
	}
	if got := updateDir(); !strings.HasPrefix(got, want) {
		t.Errorf("updateDir = %q, want below %q", got, want)
	}
	if runtime.GOOS != "windows" {
		if err := PrepareUserMode(); err != nil {
			t.Fatal(err)
		}
		if !ownPrivateDir(want) {
			t.Errorf("%s is not a private folder of the user", want)
		}
	}
	SetUserMode(false)
	if got := stateDir(); got != system {
		t.Errorf("stateDir without user mode = %q, want %q", got, system)
	}
}

func TestUserModeRefusal(t *testing.T) {
	if why := userModeRefusal(api.Run{Kind: api.KindSystemBackup}); why != "" {
		t.Fatalf("refused outside user mode: %s", why)
	}
	setUserMode(t)
	for _, k := range []string{api.KindSystemBackup, api.KindSystemRestore, api.KindImageBackup, api.KindImageRestore,
		api.KindVMBackup, api.KindVMRestore, api.KindVMInstant, api.KindVMReplica, api.KindSQLBackup, api.KindSQLLog, api.KindSQLRestore,
		api.KindAgentUpdate, api.KindAgentUninstall, api.KindLeftoverCleanup, api.KindVMwareProbe} {
		if why := userModeRefusal(api.Run{Kind: k}); !strings.Contains(why, "user mode") {
			t.Errorf("%s: not refused (%q)", k, why)
		}
	}
	for _, k := range []string{api.KindBackup, api.KindRestore, api.KindCopy, api.KindVerify, api.KindRepoCheck, api.KindRepoScan,
		api.KindTargetTest, api.KindRecover, api.KindAgentLog, api.KindImageFileRestore, api.KindVMFileRestore, api.KindRepoRepair} {
		if why := userModeRefusal(api.Run{Kind: k}); why != "" {
			t.Errorf("%s refused: %s", k, why)
		}
	}
	// A NAS shares job connects the share: root only.
	if why := userModeRefusal(api.Run{Kind: api.KindBackup, NAS: &api.NASShare{URL: "smb://nas/data"}}); !strings.Contains(why, "network shares") {
		t.Errorf("NAS backup not refused: %q", why)
	}
}

// A refused run fails with the reason, and the job's commands do not run.
func TestUserModeRunRefused(t *testing.T) {
	setUserMode(t)
	a, _, sent := logAgent(t)
	marker := filepath.Join(t.TempDir(), "ran")
	cmd := "echo x > '" + marker + "'"
	if runtime.GOOS == "windows" {
		cmd = "echo x > \"" + marker + "\""
	}
	a.execute(context.Background(), api.Run{ID: 21, Kind: api.KindSystemBackup, PreCommand: cmd, PostCommand: cmd, CommandSeconds: 30,
		Repository: api.Repository{URL: filepath.Join(t.TempDir(), "repo")}})
	if _, err := os.Stat(marker); err == nil {
		t.Error("a job command ran for a refused run")
	}
	if out := sent.String(); !strings.Contains(out, `"status":"failed"`) || !strings.Contains(out, "user mode") {
		t.Errorf("result: %s", out)
	}
}

// Files backups run in user mode as before, commands included.
func TestUserModeFilesBackupRuns(t *testing.T) {
	setUserMode(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	a, _, sent := logAgent(t)
	a.VSS = false
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "a.txt"), []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "ran")
	cmd := "echo x > '" + marker + "'"
	if runtime.GOOS == "windows" {
		cmd = "echo x > \"" + marker + "\""
	}
	a.execute(context.Background(), api.Run{ID: 22, Kind: api.KindBackup, Paths: []string{src}, PreCommand: cmd, CommandSeconds: 30,
		Repository: api.Repository{URL: filepath.Join(t.TempDir(), "repo"), Password: "usermode-test"}})
	if _, err := os.Stat(marker); err != nil {
		t.Error("the command before the backup did not run")
	}
	if out := sent.String(); !strings.Contains(out, `"status":"success"`) {
		t.Errorf("result: %s", out)
	}
}

// The poll tells the console about user mode.
func TestUserModeInPoll(t *testing.T) {
	a, _, sent := logAgent(t)
	a.inventoryAt = time.Now() // no inventory in this test
	if _, err := a.PollOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(sent.String(), `"user_mode"`) {
		t.Errorf("user_mode reported outside user mode: %s", sent.String())
	}
	setUserMode(t)
	if _, err := a.PollOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sent.String(), `"user_mode":true`) {
		t.Errorf("user_mode not reported: %s", sent.String())
	}
}
