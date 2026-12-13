package agent

import (
	"os"
	"path/filepath"
	"runtime"

	"github.com/max-zit/backupzit/internal/api"
)

// User mode (#161): the Linux agent run by an ordinary user, e.g. as a user
// systemd service on a shared server. It keeps its working files in the
// user's folders, offers its status socket only to that user, never tries
// anything that needs root and tells the console, which then sends it only
// what it can run (api.UserModeKind). The service sets it at start
// (SetUserMode); tests and the command line tools leave it off.
var userMode bool

// RunsWithoutRoot reports whether this is a Linux agent run without root.
func RunsWithoutRoot() bool { return withoutRoot(runtime.GOOS, os.Geteuid()) }

func withoutRoot(goos string, euid int) bool { return goos == "linux" && euid != 0 }

// SetUserMode switches user mode on or off; call it before the agent starts.
func SetUserMode(on bool) { userMode = on }

// UserMode reports whether the agent runs in user mode.
func UserMode() bool { return userMode }

// userStateDir is the agent's own folder in user mode:
// $XDG_STATE_HOME/backupzit, else ~/.local/state/backupzit ("" without a
// home folder).
func userStateDir() string {
	home, _ := os.UserHomeDir()
	return userStateDirFrom(os.Getenv, home)
}

func userStateDirFrom(getenv func(string) string, home string) string {
	if d := getenv("XDG_STATE_HOME"); filepath.IsAbs(d) {
		return filepath.Join(d, "backupzit")
	}
	if !filepath.IsAbs(home) {
		return ""
	}
	return filepath.Join(home, ".local", "state", "backupzit")
}

// StateDir is the agent's folder for its working files (for the log).
func StateDir() string { return stateDir() }

// maxSocketPath is the longest path a Unix socket can have (sun_path holds
// 108 bytes on Linux, with the closing NUL; 104 on macOS).
const maxSocketPath = 103

// UserSocketPath is the status socket of an agent in user mode: in
// $XDG_RUNTIME_DIR (the user's own runtime folder, /run/user/<uid>), else
// in the agent's private state folder, else "" (no status socket; the
// agent works without it, as before user mode).
func UserSocketPath() string {
	return userSocketPathFrom(os.Getenv, userStateDir(), ownPrivateDir, func(dir string) error {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		return privateDir(dir)
	})
}

// userSocketPathFrom is UserSocketPath with its surroundings: private
// tells whether a folder is the user's own and closed to others, prepare
// creates the state folder.
func userSocketPathFrom(getenv func(string) string, state string, private func(string) bool, prepare func(string) error) string {
	if d := getenv("XDG_RUNTIME_DIR"); filepath.IsAbs(d) && private(d) {
		if p := filepath.Join(d, "backupzit-agent.sock"); len(p) <= maxSocketPath {
			return p
		}
	}
	if state != "" && prepare(state) == nil && private(state) {
		if p := filepath.Join(state, "agent.sock"); len(p) <= maxSocketPath {
			return p
		}
	}
	return ""
}

// PrepareUserMode creates the agent's private state folder in user mode.
func PrepareUserMode() error {
	dir := stateDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return privateDir(dir)
}

// userModeRefusal says why an agent in user mode does not run a run (""
// when it does): the console sends no such runs to it, but an older
// console, or one that did not see the agent's report yet, might.
func userModeRefusal(run api.Run) string {
	if !userMode {
		return ""
	}
	if !api.UserModeKind(run.Kind) {
		return "This agent runs without root (user mode) and cannot run " + run.Kind + " runs: install the agent package as root for them (see Documentation → Agents → Linux agent without root)"
	}
	if run.NAS != nil {
		return "This agent runs without root (user mode) and cannot connect network shares: choose an agent installed as root for NAS shares"
	}
	return ""
}
