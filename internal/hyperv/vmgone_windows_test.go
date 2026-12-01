package hyperv

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// F3: a VM that left this host is recognized whatever language Hyper-V
// words the error in: the agent asks whether the VM is still here.
func TestVMGoneAnyLanguage(t *testing.T) {
	needPowerShell(t)
	ctx := context.Background()
	if _, err := ps(ctx, `$null = Get-VMHost -ErrorAction Stop`); err != nil {
		t.Skip("no Hyper-V on this machine")
	}
	german := errors.New(`Get-VM : Es wurde kein virtueller Computer mit der ID "8d1c6a52-0000-4000-8000-000000000001" gefunden.`)
	if !vmGone(ctx, "8d1c6a52-0000-4000-8000-000000000001", german) {
		t.Error("a VM that is not on this host is not recognized from a German error")
	}
	out, err := ps(ctx, `@(Get-VM)[0].Id.ToString()`)
	if id := strings.TrimSpace(string(out)); err == nil && id != "" {
		if vmGone(ctx, id, errors.New("Fehler beim Prüfpunktvorgang")) {
			t.Errorf("VM %s on this host is reported as moved", id)
		}
	}
	if vmGone(ctx, "8d1c6a52-0000-4000-8000-000000000001", nil) {
		t.Error("no error, but moved")
	}
}
