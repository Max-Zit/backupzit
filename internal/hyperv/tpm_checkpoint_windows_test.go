package hyperv

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// 0.72 review R1-7: the vTPM state comes from the backup's own checkpoint,
// picked by name; without one, from the VM's own files, never from the
// newest checkpoint (which may be an older one of the user's).
func TestSaveTPMUsesBackupCheckpoint(t *testing.T) {
	originalPS := ps
	defer func() { ps = originalPS }()
	var script string
	ps = func(_ context.Context, s string) ([]byte, error) {
		script = s
		return nil, errors.New("stop here")
	}
	vm := &vmInfo{ID: "a64fb4a9-6ab2-4437-ac94-dc1964d2eca4"}
	_ = saveTPM(context.Background(), nil, vm, nil, "BackupZit-0123456789abcdef")
	if !strings.Contains(script, "Where-Object Name -eq 'BackupZit-0123456789abcdef'") || strings.Contains(script, "Sort-Object CreationTime") {
		t.Errorf("checkpoint not picked by name: %s", script)
	}
	_ = saveTPM(context.Background(), nil, vm, nil, "")
	if strings.Contains(script, "Get-VMSnapshot") || !strings.Contains(script, "$cp = $null;") {
		t.Errorf("without the backup's checkpoint another one is read: %s", script)
	}
}
