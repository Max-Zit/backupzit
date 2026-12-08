package agent

import (
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"

	"github.com/max-zit/backupzit/internal/api"
)

// S20: a backup into an existing local folder that every user may change
// gets a note naming the folder, and stays successful; network storage and
// folders limited to SYSTEM and Administrators get none.
func TestLocalTargetNote(t *testing.T) {
	open := t.TempDir()
	sd, err := windows.SecurityDescriptorFromString("D:(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FA;;;OW)(A;OICI;0x1301bf;;;AU)")
	if err != nil {
		t.Fatal(err)
	}
	dacl, _, _ := sd.DACL()
	if err := windows.SetNamedSecurityInfo(open, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil); err != nil {
		t.Fatal(err)
	}
	if w := localTargetNote(open); !strings.Contains(w, open) || !strings.HasPrefix(w, "Note: ") {
		t.Errorf("open folder: %q", w)
	}
	if w := localTargetNote("local:" + open); w == "" {
		t.Error("open folder as local: URL: no note")
	}
	for _, u := range []string{"s3://host/bucket", "usb://LABEL/path", filepath.Join(open, "missing")} {
		if w := localTargetNote(u); w != "" {
			t.Errorf("%s: %q", u, w)
		}
	}
	res := api.RunResult{Status: api.StatusSuccess, Message: "Done."}
	noteLocalTarget(&res, open)
	if res.Status != api.StatusSuccess || !strings.HasPrefix(res.Message, "Done. Note: every user") || !strings.Contains(res.Message, open) {
		t.Errorf("backup into the open folder: %s %q", res.Status, res.Message)
	}
	res = api.RunResult{Status: api.StatusWarning, Message: "Nothing matched D:\\x."}
	noteLocalTarget(&res, open)
	if res.Status != api.StatusWarning {
		t.Errorf("a warning of its own: %s", res.Status)
	}
}
