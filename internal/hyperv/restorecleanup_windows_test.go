package hyperv

import (
	"context"
	"strings"
	"testing"
)

// A2: after a failed create only the VM that script made is removed, by its
// Id, never by name.
func TestCreatedVMID(t *testing.T) {
	for out, want := range map[string]string{
		"NEWID:3f2b6c1e-9a4d-4e8f-b1c2-7d6e5f4a3b2c\r\nsome error": "3f2b6c1e-9a4d-4e8f-b1c2-7d6e5f4a3b2c",
		"":                 "",
		"NEWID:not-a-guid": "",
		"NEWID:3f2b6c1e-9a4d-4e8f-b1c2-7d6e5f4a3b2c'; Remove-VM *": "",
		"ID:3f2b6c1e-9a4d-4e8f-b1c2-7d6e5f4a3b2c":                  "",
	} {
		if got := createdVMID([]byte(out)); got != want {
			t.Errorf("createdVMID(%q) = %q, want %q", out, got, want)
		}
	}
}

// vmsNamed compares names exactly (Where-Object -eq), so [ ] in a name are
// not wildcards.
func TestVMsNamedExact(t *testing.T) {
	old := ps
	t.Cleanup(func() { ps = old })
	var script string
	ps = func(_ context.Context, s string) ([]byte, error) { script = s; return []byte("1\r\n"), nil }
	n, err := vmsNamed(context.Background(), "web [prod]")
	if err != nil || n != 1 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if !strings.Contains(script, "Where-Object Name -eq 'web [prod]'") || strings.Contains(script, "Get-VM -Name") {
		t.Errorf("not an exact comparison: %s", script)
	}
}
