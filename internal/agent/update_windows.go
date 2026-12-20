package agent

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

// installerCommand runs the MSI as an independent process: Windows Installer
// stops this service, replaces the files and starts the service again.
func installerCommand(path string) (func() error, error) {
	if !strings.EqualFold(filepath.Ext(path), ".msi") {
		return nil, fmt.Errorf("%s is not an MSI installer", filepath.Base(path))
	}
	return func() error {
		logFile := strings.TrimSuffix(path, filepath.Ext(path)) + ".log"
		cmd := exec.Command("msiexec.exe", "/i", path, "/qn", "/norestart", "/l*v", logFile) // #nosec G204 -- script and package built by the agent from fixed text and its verified update
		const detachedProcess, newProcessGroup = 0x00000008, 0x00000200
		cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: detachedProcess | newProcessGroup}
		if err := cmd.Start(); err != nil {
			return err
		}
		return cmd.Process.Release()
	}, nil
}

// installWithFallback: Windows Installer rolls a failed MSI back itself.
func installWithFallback(path, _ string) (func() error, error) { return installerCommand(path) }

// privateDir: the update folder below ProgramData\backupzit. It is
// protected like the agent's own folder (owner SYSTEM, access for
// SYSTEM and Administrators only): the MSI waits there between its
// checksum check and msiexec, and the folder may have been created by
// someone else before the agent (M-N10).
func privateDir(dir string) error { return protectDir(dir) }

// rootOwnedDir: the folders it checks are Linux paths (/var/lib/...).
func rootOwnedDir(string) bool { return false }

// ownPrivateDir: user mode is for Linux only.
func ownPrivateDir(string) bool { return false }
