//go:build !windows && !darwin

package agent

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/max-zit/backupzit/internal/update"
)

// installerCommand installs the package outside the service's control
// group (systemd-run), so stopping the service during the upgrade does not
// stop the package manager.
func installerCommand(path string) (func() error, error) { return installWithFallback(path, "") }

// installWithFallback is installerCommand that installs the package of
// the running version (fallback, kept from its own update and checked
// again; "" none) again when the new one fails to install, so the package
// manager does not stay at a half-installed new version (#133).
func installWithFallback(path, fallback string) (func() error, error) {
	tool := map[string]string{".deb": "dpkg", ".rpm": "rpm"}[filepath.Ext(path)]
	if tool == "" {
		return nil, fmt.Errorf("%s is not a deb or rpm package", filepath.Base(path))
	}
	if _, err := exec.LookPath(tool); err != nil {
		return nil, fmt.Errorf("%s package, but %s is not available on this system", filepath.Ext(path)[1:], tool)
	}
	script := installScript(path, fallback)
	return func() error {
		if _, err := exec.LookPath("systemd-run"); err == nil {
			unit := "backupzit-agent-update-" + strconv.FormatInt(time.Now().Unix(), 10)
			return exec.Command("systemd-run", "--unit", unit, "--collect", "--quiet", "/bin/sh", "-c", script).Run() // #nosec G204 -- script and package built by the agent from fixed text and its verified update
		}
		cmd := exec.Command("/bin/sh", "-c", script) // #nosec G204 -- script and package built by the agent from fixed text and its verified update
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := cmd.Start(); err != nil {
			return err
		}
		return cmd.Process.Release()
	}, nil
}

// installScript is the shell script that installs the package at path
// (deb or rpm) and, if that fails and a fallback package of the same
// format is given, installs the fallback again. Paths are quoted.
func installScript(path, fallback string) string {
	format := strings.TrimPrefix(filepath.Ext(path), ".")
	log := shellQuote(path + ".log")
	script := "dpkg -i " + shellQuote(path)
	if format == "rpm" {
		script = "rpm -U --force " + shellQuote(path)
	}
	script += " >" + log + " 2>&1"
	if fallback == "" || filepath.Ext(fallback) != filepath.Ext(path) {
		return script
	}
	var again []string
	for _, a := range update.ReinstallCommand(format, fallback) {
		again = append(again, shellQuote(a))
	}
	return script + " || { echo 'the update failed; installing the previous version again' >>" + log + "; " +
		strings.Join(again, " ") + " >>" + log + " 2>&1; }"
}
