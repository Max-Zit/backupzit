package hyperv

import (
	"os"
	"strings"
	"testing"
)

// The script of a restore in place that gives the VM another generation ID.
// BACKUPZIT_GENID_SCRIPT writes it to a file for a test on a real host.
func TestNewGenerationID(t *testing.T) {
	s := newGenerationID("6f9619ff-8b86-d011-b42d-00cf4fc964ff")
	for _, want := range []string{"Get-VM -Id '6f9619ff-8b86-d011-b42d-00cf4fc964ff'", "-CheckpointType Standard", "Restore-VMSnapshot -Confirm:$false", "Remove-VMSnapshot", "finally { Set-VM -VM $vm -CheckpointType $type }"} {
		if !strings.Contains(s, want) {
			t.Errorf("script lacks %q:\n%s", want, s)
		}
	}
	if f := os.Getenv("BACKUPZIT_GENID_SCRIPT"); f != "" {
		if err := os.WriteFile(f, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}
