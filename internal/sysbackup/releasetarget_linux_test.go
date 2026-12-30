package sysbackup

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The volume groups of an old system on the target are deactivated before the
// disk is erased; one that also uses another disk refuses the restore then.
func TestReleaseTarget(t *testing.T) {
	disk := filepath.Join(t.TempDir(), "sdb")
	if err := os.WriteFile(disk, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	old := command
	t.Cleanup(func() { command = old })
	var cmds []string
	pvs := ""
	command = func(_ context.Context, name string, args ...string) ([]byte, error) {
		cmds = append(cmds, name+" "+strings.Join(args, " "))
		if name == "pvs" {
			return []byte(pvs), nil
		}
		return nil, nil
	}
	j := &restoreJob{ctx: context.Background(), dev: disk, opts: RestoreOptions{Target: disk}}
	// The machine has a group of the same name of its own.
	pvs = "  " + disk + "4|u1|rocky\n  /dev/sda3|u2|rocky\n  " + disk + "5||\n  [unknown]|u1|rocky\n"
	if err := j.releaseTarget(); err != nil {
		t.Fatal(err)
	}
	if len(cmds) != 2 || !strings.HasPrefix(cmds[1], "vgchange --config devices { filter=[") || !strings.HasSuffix(cmds[1], " -an rocky") || strings.Contains(cmds[1], "sda3") {
		t.Errorf("commands %q", cmds)
	}
	cmds = nil
	pvs = "  " + disk + "4|u3|data\n  /dev/sda3|u3|data\n"
	if err := j.releaseTarget(); err == nil || !strings.Contains(err.Error(), "also uses other disks") || len(cmds) != 1 {
		t.Errorf("%v, commands %q", err, cmds)
	}
}
