package pve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Checks inside a boot-tested VM (0.61): a VM that boots may still be
// broken or already compromised when the backup was made. A job can name
// what must work in the booted copy: a service that runs, a file that
// exists, a port that listens, or a command of its own that succeeds. They
// run through the QEMU guest agent (qm guest exec) in the isolated copy.
// The checks themselves are parsed in internal/hypinv (Check, ParseChecks).

// psQuote quotes s for a single-quoted PowerShell string. PowerShell ends
// such a string at any of five quote characters, the ASCII one and the
// typographic ‘ ’ ‚ ‛, and each is escaped by doubling it (as hyperv's psq, A19):
// with only the ASCII one doubled, a check value with a typographic quote
// could run a command in the booted copy.
func psQuote(s string) string { return "'" + psQuotes.Replace(s) + "'" }

var psQuotes = strings.NewReplacer("'", "''", "‘", "‘‘", "’", "’’", "‚", "‚‚", "‛", "‛‛")

// checkArgv is the program and arguments that perform check c in a guest
// (windows: a Windows guest). No shell is used for service and file checks
// on Linux; values are passed as arguments or quoted.
func checkArgv(c Check, windows bool) []string {
	if windows {
		ps := func(script string) []string {
			return []string{"powershell.exe", "-NoProfile", "-NonInteractive", "-Command", script}
		}
		switch c.Kind {
		case "service":
			return ps("$s = Get-Service -Name " + psQuote(c.Value) + " -ErrorAction Stop; if ($s.Status -ne 'Running') { Write-Output ('status ' + $s.Status); exit 1 }")
		case "file":
			return ps("if (-not (Test-Path -LiteralPath " + psQuote(c.Value) + ")) { exit 1 }")
		case "port":
			return ps("if (-not (Get-NetTCPConnection -State Listen -LocalPort " + c.Value + " -ErrorAction SilentlyContinue)) { exit 1 }")
		default:
			return []string{"cmd.exe", "/c", c.Value}
		}
	}
	switch c.Kind {
	case "service":
		return []string{"systemctl", "is-active", "--quiet", c.Value}
	case "file":
		return []string{"test", "-e", c.Value}
	case "port": // the port is a validated number
		return []string{"sh", "-c", "ss -Hltn 2>/dev/null | awk '{print $4}' | grep -Eq '[:.]" + c.Value + "$' || netstat -ltn 2>/dev/null | awk '{print $4}' | grep -Eq '[:.]" + c.Value + "$'"}
	default:
		return []string{"sh", "-c", c.Value}
	}
}

// guestExec runs argv in VM id through the QEMU guest agent and returns its
// exit code and output.
func guestExec(ctx context.Context, id string, argv []string) (int, string, error) {
	args := append([]string{"guest", "exec", id, "--timeout", "60", "--"}, argv...)
	out, err := command(ctx, "qm", args...)
	var res struct {
		ExitCode int    `json:"exitcode"`
		Exited   int    `json:"exited"`
		Out      string `json:"out-data"`
		Err      string `json:"err-data"`
	}
	if jerr := json.Unmarshal(out, &res); jerr != nil {
		if err == nil {
			err = jerr
		}
		return -1, strings.TrimSpace(string(out)), err
	}
	if res.Exited != 1 {
		return -1, "", errors.New("the command did not finish within 60 seconds")
	}
	return res.ExitCode, strings.TrimSpace(res.Out + " " + res.Err), nil
}

// guestWindows tells whether the guest in VM id runs Windows.
func guestWindows(ctx context.Context, id string) bool {
	out, err := command(ctx, "qm", "guest", "cmd", id, "get-osinfo")
	if err != nil {
		return false
	}
	var info struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(out, &info)
	return info.ID == "mswindows"
}

// checkPause is the wait between two tries of the checks that failed.
var checkPause = 10 * time.Second

// runChecks runs the checks in the booted VM id until each one passes or
// the deadline comes (services may still be starting after the guest agent
// answers).
func runChecks(ctx context.Context, id string, checks []Check, deadline time.Time) []CheckResult {
	windows := guestWindows(ctx, id)
	res := make([]CheckResult, len(checks))
	for i, c := range checks {
		res[i].Check = c.String()
	}
	for {
		left := 0
		for i, c := range checks {
			if res[i].OK {
				continue
			}
			code, out, err := guestExec(ctx, id, checkArgv(c, windows))
			switch {
			case err != nil:
				res[i].Detail = err.Error()
			case code == 0:
				res[i].OK, res[i].Detail = true, ""
				continue
			default:
				res[i].Detail = fmt.Sprintf("exit code %d", code)
				if out != "" {
					res[i].Detail += ": " + clipText(out, 300)
				}
			}
			left++
		}
		if left == 0 || !time.Now().Add(checkPause).Before(deadline) {
			return res
		}
		select {
		case <-ctx.Done():
			return res
		case <-time.After(checkPause):
		}
	}
}

func clipText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
