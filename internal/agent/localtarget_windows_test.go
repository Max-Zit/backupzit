package agent

import (
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

// S20: a backup into an existing local folder that every user may change
// gets a warning naming the folder; network storage and folders limited to
// SYSTEM and Administrators get none.
func TestLocalTargetWarning(t *testing.T) {
	open := t.TempDir()
	sd, err := windows.SecurityDescriptorFromString("D:(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FA;;;OW)(A;OICI;0x1301bf;;;AU)")
	if err != nil {
		t.Fatal(err)
	}
	dacl, _, _ := sd.DACL()
	if err := windows.SetNamedSecurityInfo(open, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil); err != nil {
		t.Fatal(err)
	}
	if w := localTargetWarning(open); !strings.Contains(w, open) {
		t.Errorf("open folder: %q", w)
	}
	if w := localTargetWarning("local:" + open); w == "" {
		t.Error("open folder as local: URL: no warning")
	}
	for _, u := range []string{"s3://host/bucket", "usb://LABEL/path", filepath.Join(open, "missing")} {
		if w := localTargetWarning(u); w != "" {
			t.Errorf("%s: %q", u, w)
		}
	}
}
