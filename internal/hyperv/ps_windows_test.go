package hyperv

import (
	"context"
	"os/exec"
	"strings"
	"testing"
)

// A long error message reaches the agent whole. PowerShell wraps its error
// output at the console width, so the end of a long Hyper-V message (the
// VM ID in "(ID des virtuellen Computers: …)") was on a second line, which
// the agent dropped.
func TestPsKeepsLongErrorMessagesWhole(t *testing.T) {
	if _, err := exec.LookPath("powershell.exe"); err != nil {
		t.Skip("no PowerShell")
	}
	msg := "recovery checkpoint: " + strings.Repeat("x", 150) + " (ID: 90B1A92C-7F47-43EA-AF52-9A10F8DDC4D0)"
	_, err := ps(context.Background(), `throw '`+msg+`'`)
	if err == nil {
		t.Fatal("no error")
	}
	if !strings.HasSuffix(err.Error(), msg) {
		t.Errorf("error is %q, want it to end with the whole message", err)
	}
	if got := lastLine(err.Error()); !strings.HasSuffix(got, "90B1A92C-7F47-43EA-AF52-9A10F8DDC4D0)") {
		t.Errorf("lastLine = %q, cut off before the VM ID", got)
	}
}
