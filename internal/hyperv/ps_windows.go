package hyperv

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"
	"syscall"

	"github.com/max-zit/backupzit/internal/winenc"
)

// ps runs a PowerShell script (Hyper-V module) and returns its output. The
// output is UTF-8: in the console code page, VM names and paths with e.g.
// Japanese letters would be garbled or lost.
//
// An error is written as its message alone, unwrapped: PowerShell's own
// error output wraps at the console width, which cut a long Hyper-V message
// before its end (the VM ID) when only the first line was kept.
var ps = func(ctx context.Context, script string) ([]byte, error) {
	// #nosec G204 -- PowerShell script built by the agent; values are quoted with psq
	cmd := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command",
		"[Console]::OutputEncoding=New-Object System.Text.UTF8Encoding $false; $ErrorActionPreference='Stop'; $ProgressPreference='SilentlyContinue'; try {\n"+
			script+"\n} catch { [Console]::Error.WriteLine($_.Exception.Message); exit 1 }")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(winenc.Text(stderr.Bytes()))
		if i := strings.Index(msg, "\n"); i > 0 {
			msg = strings.TrimSpace(msg[:i])
		}
		return []byte(winenc.Text(out)), fmt.Errorf("%w: %s", err, msg)
	}
	return []byte(winenc.Text(out)), nil
}

// psq quotes a value for a single-quoted PowerShell string. PowerShell ends
// such a string at any of five quote characters, the ASCII one and the
// typographic ‘ ’ ‚ ‛, and each is escaped by doubling it: with only
// the ASCII one doubled, a VM name like "x’; <command>; ’" ran the command
// on the Hyper-V host.
func psq(s string) string { return "'" + psQuotes.Replace(s) + "'" }

var psQuotes = strings.NewReplacer("'", "''", "‘", "‘‘", "’", "’’", "‚", "‚‚", "‛", "‛‛")
