package hyperv

import (
	"context"
	"os/exec"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func needPowerShell(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("powershell.exe"); err != nil {
		t.Skip("no PowerShell")
	}
}

// PR #93: a long error message reaches the agent whole. PowerShell wraps
// its error output at the console width, so the end of a long Hyper-V
// message (the VM ID in "(ID des virtuellen Computers: …)") was on a second
// line, which ps drops. The error texts stay as before otherwise: a
// cmdlet's error still starts with the cmdlet's name.
func TestPsKeepsLongErrorMessagesWhole(t *testing.T) {
	needPowerShell(t)
	ctx := context.Background()
	const id = "90B1A92C-7F47-43EA-AF52-9A10F8DDC4D0"
	msg := `recovery checkpoint: Fehler beim Prüfpunktvorgang für "bzt-win". ` + strings.Repeat("x", 150) + " (ID des virtuellen Computers: " + id + ")"
	_, err := ps(ctx, `throw `+psq(msg))
	if err == nil {
		t.Fatal("no error")
	}
	if !strings.HasSuffix(err.Error(), ": "+msg) {
		t.Errorf("error is %q, want it to end with the whole message", err)
	}
	if got := lastLine(err.Error()); !strings.HasSuffix(got, id+")") {
		t.Errorf("lastLine = %q, cut off before the VM ID", got)
	}
	path := `C:\` + strings.Repeat("nonexistent", 20) + `\x.vhdx`
	_, err = ps(ctx, `Get-Item -LiteralPath `+psq(path))
	if err == nil || !strings.Contains(err.Error(), ": Get-Item : ") || !strings.Contains(err.Error(), path) || strings.ContainsAny(err.Error(), "\r\n") {
		t.Errorf("cmdlet error %q, want Get-Item's whole first line", err)
	}
}

// The scripts behave as before the wider console: their output, and a
// failed last command still failing the script.
func TestPsScriptsUnchanged(t *testing.T) {
	needPowerShell(t)
	ctx := context.Background()
	out, err := ps(ctx, `'a'; [pscustomobject]@{ b = 'ü' } | ConvertTo-Json -Compress`)
	if err != nil || strings.TrimSpace(string(out)) != "a\r\n{\"b\":\"ü\"}" {
		t.Errorf("output %q, %v", out, err)
	}
	out, err = ps(ctx, `'a'; Get-Item -LiteralPath 'C:\nonexistent-backupzit-test' -ErrorAction SilentlyContinue`)
	if err == nil || strings.TrimSpace(string(out)) != "a" {
		t.Errorf("silently failed last command: output %q, error %v", out, err)
	}
}

// The wider console is PowerShell's own: the console of the agent's
// command line (here: of the test) keeps its size.
func TestPsLeavesTheCallersConsoleAlone(t *testing.T) {
	needPowerShell(t)
	name, _ := windows.UTF16PtrFromString("CONOUT$")
	h, err := windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Skip("the test has no console")
	}
	defer windows.CloseHandle(h)
	var before, after windows.ConsoleScreenBufferInfo
	if err := windows.GetConsoleScreenBufferInfo(h, &before); err != nil {
		t.Skip("the test has no console")
	}
	out, err := ps(context.Background(), `$Host.UI.RawUI.BufferSize.Width`)
	if err != nil || strings.TrimSpace(string(out)) != "4096" {
		t.Errorf("PowerShell's console is %q columns wide (%v), want 4096", out, err)
	}
	if err := windows.GetConsoleScreenBufferInfo(h, &after); err != nil || after.Size != before.Size {
		t.Errorf("the test's console changed from %v to %v (%v)", before.Size, after.Size, err)
	}
}

// F4: a cmdlet's warning does not end up in the output that the agent
// parses as JSON (Windows PowerShell writes warnings to stdout).
func TestPsWarningsStayOutOfTheOutput(t *testing.T) {
	needPowerShell(t)
	out, err := ps(context.Background(), `Write-Warning 'The integration services are out of date'; [pscustomobject]@{Name='vm1'} | ConvertTo-Json -Compress`)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(out)); got != `{"Name":"vm1"}` {
		t.Errorf("output %q, want only the JSON", got)
	}
}
