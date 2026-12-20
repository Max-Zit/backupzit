package server

import (
	"fmt"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/api"
)

// #163: what an agent reports about its disks and memory is bounded and
// checked before it is stored.
func TestCleanResources(t *testing.T) {
	if cleanResources(nil) != nil || cleanResources(&api.AgentResources{}) != nil {
		t.Error("empty report stored")
	}
	in := &api.AgentResources{MemTotal: 8 << 30, MemAvailable: 9 << 30}
	in.Disks = append(in.Disks,
		api.DiskSpace{Mount: "C:\\", Total: 100, Free: 150},                                 // free above size
		api.DiskSpace{Mount: "C:\\", Total: 100, Free: 10},                                  // twice
		api.DiskSpace{Mount: " ", Total: 100, Free: 10},                                     // no name
		api.DiskSpace{Mount: "/zero", Total: 0, Free: 0},                                    // no size
		api.DiskSpace{Mount: "/huge", Total: 1 << 62, Free: 1},                              // not a disk
		api.DiskSpace{Mount: "/x\n\u2028y" + strings.Repeat("z", 400), Total: 100, Free: 1}, // control characters, long
	)
	for i := range 40 {
		in.Disks = append(in.Disks, api.DiskSpace{Mount: fmt.Sprintf("/m%d", i), Total: 10, Free: 1})
	}
	out := cleanResources(in)
	if len(out.Disks) != api.MaxAgentDisks {
		t.Fatalf("%d disks kept", len(out.Disks))
	}
	if d := out.Disks[0]; d.Mount != "C:\\" || d.Free != 100 {
		t.Errorf("first disk %+v", d)
	}
	if d := out.Disks[1]; strings.ContainsAny(d.Mount, "\n\u2028") || len(d.Mount) > 256 {
		t.Errorf("second disk %q", d.Mount)
	}
	if out.MemAvailable != out.MemTotal {
		t.Errorf("available memory %d above total %d", out.MemAvailable, out.MemTotal)
	}
	if r := cleanResources(&api.AgentResources{MemTotal: 1 << 62, MemAvailable: 1}); r != nil {
		t.Errorf("absurd memory stored: %+v", r)
	}
}

// #163: the Proxmox VE storages an agent reports are checked like its
// disks: storage IDs and types as Proxmox VE allows them, sane sizes, each
// once, at most api.MaxAgentStorages.
func TestCleanResourcesStorages(t *testing.T) {
	in := &api.AgentResources{}
	in.Storages = append(in.Storages,
		api.StorageSpace{Name: "local-lvm", Type: "lvmthin", Total: 100, Free: 150},   // free above size
		api.StorageSpace{Name: "local-lvm", Type: "lvmthin", Total: 100, Free: 10},    // twice
		api.StorageSpace{Name: "vol_sata.ssd", Type: "zfspool", Total: 100, Free: 10}, // fine
		api.StorageSpace{Name: "", Type: "dir", Total: 100, Free: 10},                 // no name
		api.StorageSpace{Name: "1st", Type: "dir", Total: 100, Free: 10},              // starts with a digit
		api.StorageSpace{Name: "a b", Type: "dir", Total: 100, Free: 10},              // space
		api.StorageSpace{Name: "x\u202e", Type: "dir", Total: 100, Free: 10},          // bidi control
		api.StorageSpace{Name: strings.Repeat("a", 65), Type: "dir", Total: 100},      // long
		api.StorageSpace{Name: "t", Type: "<i>", Total: 100, Free: 10},                // bad type
		api.StorageSpace{Name: "t2", Type: strings.Repeat("d", 33), Total: 100},       // long type
		api.StorageSpace{Name: "zero", Type: "dir"},                                   // no size
		api.StorageSpace{Name: "huge", Type: "dir", Total: 1 << 62, Free: 1},          // not a storage
	)
	for i := range 40 {
		in.Storages = append(in.Storages, api.StorageSpace{Name: fmt.Sprintf("s%d", i), Type: "dir", Total: 10, Free: 1})
	}
	out := cleanResources(in)
	if out == nil || len(out.Storages) != api.MaxAgentStorages {
		t.Fatalf("storages kept: %+v", out)
	}
	if s := out.Storages[0]; s.Name != "local-lvm" || s.Free != 100 {
		t.Errorf("first storage %+v", s)
	}
	if s := out.Storages[1]; s.Name != "vol_sata.ssd" || s.Type != "zfspool" {
		t.Errorf("second storage %+v", s)
	}
	if s := out.Storages[2]; s.Name != "s0" {
		t.Errorf("a bad storage kept: %+v", s)
	}
	if out.Disks != nil || out.MemTotal != 0 {
		t.Errorf("disks or memory from nothing: %+v", out)
	}
	a := Agent{Resources: out}
	if a.StorageFree("local-lvm") != "100 B" || a.StorageFree("other") != "" || (Agent{}).StorageFree("x") != "" {
		t.Errorf("StorageFree %q", a.StorageFree("local-lvm"))
	}
	if len(a.RowStorages()) != 3 || a.MoreStorages() != api.MaxAgentStorages-3 {
		t.Errorf("row: %d storages, %d more", len(a.RowStorages()), a.MoreStorages())
	}
}

func TestAgentFreeSpace(t *testing.T) {
	a := Agent{}
	if a.FreeSpace() != "" || a.RowDisks() != nil || a.MoreDisks() != 0 {
		t.Error("an agent without a report shows space")
	}
	a.Resources = &api.AgentResources{}
	for _, m := range []string{"C:\\", "D:\\", "E:\\", "F:\\", "G:\\"} {
		a.Resources.Disks = append(a.Resources.Disks, api.DiskSpace{Mount: m, Total: 100 << 30, Free: 40 << 30})
	}
	if got, want := a.FreeSpace(), `C:\ 40.0 GiB, D:\ 40.0 GiB, E:\ 40.0 GiB, F:\ 40.0 GiB, …`; got != want {
		t.Errorf("FreeSpace = %q, want %q", got, want)
	}
	if len(a.RowDisks()) != 3 || a.MoreDisks() != 2 {
		t.Errorf("row: %d disks, %d more", len(a.RowDisks()), a.MoreDisks())
	}
	if d := (api.DiskSpace{Total: 100, Free: 5}); !d.Low() || d.UsedPercent() != 95 {
		t.Errorf("low %v, used %d", d.Low(), d.UsedPercent())
	}
}
