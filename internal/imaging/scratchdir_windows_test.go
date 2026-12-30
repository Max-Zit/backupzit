package imaging

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

// DISM works in a new folder of its own that nothing in the shared temporary
// folder can reach, whatever that folder lets others do.
func TestScratchDirIsPrivate(t *testing.T) {
	parent := t.TempDir()
	open, err := windows.SecurityDescriptorFromString("D:P(A;OICI;FA;;;WD)")
	if err != nil {
		t.Fatal(err)
	}
	dacl, _, err := open.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(parent, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(parent, "bz-dism") // the name used before, made by somebody else
	if err := os.Mkdir(old, 0o700); err != nil {
		t.Fatal(err)
	}
	a, err := scratchDir(parent)
	if err != nil {
		t.Fatal(err)
	}
	b, err := scratchDir(parent)
	if err != nil {
		t.Fatal(err)
	}
	if a == b || a == old || filepath.Dir(a) != parent {
		t.Errorf("%s and %s", a, b)
	}
	f := filepath.Join(a, "dismprov.dll")
	if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{a, f} {
		sd, err := windows.GetNamedSecurityInfo(p, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
		if err != nil {
			t.Fatal(err)
		}
		if s := sd.String(); strings.Contains(s, ";;;WD)") || strings.Contains(s, ";;;BU)") || !strings.Contains(s, ";;;SY)") {
			t.Errorf("%s: %s", p, s)
		}
	}
	if err := os.RemoveAll(a); err != nil {
		t.Error(err)
	}
}
