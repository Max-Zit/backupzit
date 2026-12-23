package hyperv

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"
	"syscall"

	"github.com/max-zit/backupzit/internal/winenc"
	"golang.org/x/sys/windows"
)

// psWide makes the console of PowerShell 4096 columns wide. PowerShell
// wraps its error output at the console width (120 columns by default) and
// ps keeps only the first line of it, so the end of a long Hyper-V message
// was lost, such as the VM ID of a failed checkpoint on a German host
// ("(ID des virtuellen Computers: …)", PR #93). Only the width changes:
// the scripts, their output, exit codes and error texts stay as they were.
// The buffer is as high as the window, so it stays small; where the
// console cannot be changed, errors wrap as before.
const psWide = `try { $Host.UI.RawUI.BufferSize = New-Object Management.Automation.Host.Size(4096, $Host.UI.RawUI.WindowSize.Height) } catch { }; `

// ps runs a PowerShell script (Hyper-V module) and returns its output. The
// output is UTF-8: in the console code page, VM names and paths with e.g.
// Japanese letters would be garbled or lost.
//
// PowerShell gets a console of its own, without a window (CREATE_NO_WINDOW):
// psWide must not change the console of somebody running the agent's
// command line, which PowerShell would otherwise share.
var ps = func(ctx context.Context, script string) ([]byte, error) {
	// #nosec G204 -- PowerShell script built by the agent; values are quoted with psq
	cmd := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command",
		"[Console]::OutputEncoding=New-Object System.Text.UTF8Encoding $false; $ErrorActionPreference='Stop'; $ProgressPreference='SilentlyContinue'; $WarningPreference='SilentlyContinue'; "+psWide+script)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			// The killed process only says "exit status 1" (#197).
			return []byte(winenc.Text(out)), fmt.Errorf("PowerShell did not finish: %w", ctx.Err())
		}
		msg := strings.TrimSpace(winenc.Text(stderr.Bytes()))
		if i := strings.Index(msg, "\n"); i > 0 {
			msg = strings.TrimSpace(msg[:i]) // without the \r of the line end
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
