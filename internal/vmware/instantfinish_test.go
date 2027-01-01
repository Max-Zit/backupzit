package vmware

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/vmspec"
)

// Finishing an instant recovery copies the VM into a folder of its own. One of
// the same name belongs to another VM: it is neither used nor, when the copy
// fails, removed.
func TestInstantFinishLeavesOtherFolders(t *testing.T) {
	ctx := context.Background()
	c := newSpecSim(t, false).c
	if !c.useAPI {
		t.Skip("the simulated host is not used through the API")
	}
	restore := func(name string) string {
		s := baseSpec()
		s.Name = name
		s.Disks = []vmspec.Disk{{Image: 0}}
		res, err := c.RestoreSpec(ctx, nil, specSnapshot(1<<20), s, SpecOptions{Name: name})
		if err != nil {
			t.Fatal(err)
		}
		return res.MoID
	}
	moid := restore("web01") // stands for the instant VM
	restore("web01_2")       // production VMs whose folders have the names
	restore("web01_3")       // that would come next
	files := func(dir string) int {
		l, err := c.listDir(ctx, "LocalDS_0", dir)
		if err != nil {
			t.Fatalf("%s: %v", dir, err)
		}
		return len(l)
	}
	own, two, three := files("web01"), files("web01_2"), files("web01_3")
	id, err := c.InstantFinish(ctx, "LocalDS_0", "web01", moid, "LocalDS_0", func(string, ...any) {})
	var off *NotStartedError
	if err != nil && !errors.As(err, &off) {
		t.Logf("finish: %v", err) // the simulator does not know every copy; what matters is below
	}
	// The folder with the wanted name exists: 0.86 took it over and removed it
	// when the copy failed.
	if files("web01") != own || files("web01_2") != two || files("web01_3") != three || own == 0 || two == 0 {
		t.Errorf("folders of other VMs changed (ID %q)", id)
	}
	// A copy that fails takes only its own folder away.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	_, _ = c.InstantFinish(cctx, "LocalDS_0", "web01", moid, "LocalDS_0", func(string, ...any) {})
	if files("web01_2") != two || files("web01_3") != three {
		t.Error("a failed finish removed the folder of another VM")
	}
}

// An instant VM that stays off after a copy that failed: both errors are told.
func TestInstantVMThatStaysOff(t *testing.T) {
	c := newSpecSim(t, false).c
	failed := errors.New("register VM on LocalDS_0: refused")
	if err := c.startAgain(context.Background(), "no-such-vm", failed); !errors.Is(err, failed) || !strings.Contains(err.Error(), "could not be started again") {
		t.Errorf("%v", err)
	}
	vms, err := c.VMs(context.Background())
	if err != nil || len(vms) == 0 {
		t.Fatal(vms, err)
	}
	if err := c.powerOff(context.Background(), vms[0].MoID); err != nil {
		t.Fatal(err)
	}
	if err := c.startAgain(context.Background(), vms[0].MoID, failed); err != failed || c.powerState(context.Background(), vms[0].MoID) != "poweredOn" {
		t.Errorf("started again: %v", err)
	}
}
