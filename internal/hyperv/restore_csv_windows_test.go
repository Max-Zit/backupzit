package hyperv

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/repo"
)

// 0.73 review R1-2 and M4: a VM goes back into its original folder on a
// Cluster Shared Volume only when its configuration file is gone and no
// other node answers that it has a VM with this ID; a node that cannot be
// asked is named in a restore note.
func TestCSVRecreateCheck(t *testing.T) {
	const id = "a64fb4a9-6ab2-4437-ac94-dc1964d2eca4"
	for _, c := range []struct {
		name    string
		id      string
		cfgFile string // a file left in "Virtual Machines"
		out     string // the answer of the nodes
		psErr   error
		want    string // part of the error, "" for none
		note    string // part of the one restore note, "" for none
	}{
		{name: "no node has it", out: "NONE HV2\nNONE HV3\nEND\n"},
		{name: "single node left", out: "END"},
		{name: "another node has it", out: "NONE HV2\nHAS HV3\nEND", want: "node HV3 has it"},
		// 0.73 review M4: a node that cannot be asked does not stop the
		// restore (the configuration file is the gate); the restore names it.
		{name: "node down", out: "DOWN HV2\nNONE HV3\nEND", note: `node HV2 is not up and could not be asked whether it has VM "Win-VM1"`},
		{name: "node not answering", out: "FAIL HV2 Access is denied.\nEND", note: `node HV2 could not be asked (Access is denied.) whether it has VM "Win-VM1"`},
		{name: "node not answering, another has it", out: "FAIL HV2 Access is denied.\nHAS HV3\nEND", want: "node HV3 has it"},
		{name: "node down, configuration still there", cfgFile: id + ".vmcx", out: "DOWN HV2\nEND", want: "is still there"},
		{name: "answer cut short", out: "NONE HV2\n", want: "did not all answer"},
		{name: "garbage", out: "something\nEND", want: "unexpected answer"},
		{name: "cluster query fails", psErr: errors.New("exit status 1: The cluster service is not running"), want: "cannot be listed"},
		{name: "configuration still there", cfgFile: id + ".vmcx", out: "NONE HV2\nEND", want: "is still there"},
		{name: "old configuration still there", cfgFile: id + ".xml", out: "NONE HV2\nEND", want: "is still there"},
		{name: "another VM's configuration", cfgFile: "11111111-2222-3333-4444-555555555555.vmcx", out: "NONE HV2\nEND"},
		{name: "no Hyper-V ID", id: "42", out: "NONE HV2\nEND", want: "does not record the VM's Hyper-V ID"},
	} {
		t.Run(c.name, func(t *testing.T) {
			vmDir := filepath.Join(t.TempDir(), "ClusterStorage", "Volume1", "Win-VM1")
			if err := os.MkdirAll(filepath.Join(vmDir, "Virtual Machines"), 0o700); err != nil {
				t.Fatal(err)
			}
			if c.cfgFile != "" {
				if err := os.WriteFile(filepath.Join(vmDir, "Virtual Machines", c.cfgFile), []byte("live"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			cfg := vmInfo{ID: id, Name: "Win-VM1", Path: vmDir}
			if c.id != "" {
				cfg.ID = c.id
			}
			originalPS := ps
			defer func() { ps = originalPS }()
			ps = func(_ context.Context, script string) ([]byte, error) {
				if !strings.Contains(script, "Get-ClusterNode -ErrorAction Stop") || !strings.Contains(script, "Get-VM -ComputerName $n.Name") || !strings.Contains(script, psq(cfg.ID)) {
					t.Errorf("unexpected PowerShell call: %s", script)
				}
				// 0.73 second review R73-4: a paused node still runs VMs, so
				// it is asked like one that is up; only others are DOWN.
				if !strings.Contains(script, `if (@('Up', 'Paused') -notcontains "$($n.State)") { 'DOWN '`) {
					t.Errorf("paused nodes are not asked: %s", script)
				}
				return []byte(c.out), c.psErr
			}
			notes, err := csvRecreateCheck(context.Background(), cfg, vmDir)
			if c.note == "" && len(notes) > 0 || c.note != "" && (len(notes) != 1 || !strings.Contains(notes[0], c.note)) {
				t.Errorf("notes %q, want %q", notes, c.note)
			}
			switch {
			case c.want == "" && err != nil:
				t.Errorf("refused: %v", err)
			case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
				t.Errorf("error %v, want %q", err, c.want)
			case err != nil && !strings.Contains(err.Error(), "choose a folder, or restore it as a new VM"):
				t.Errorf("error without a way out: %v", err)
			}
			if c.cfgFile != "" {
				if b, _ := os.ReadFile(filepath.Join(vmDir, "Virtual Machines", c.cfgFile)); string(b) != "live" {
					t.Error("the configuration file was changed")
				}
			}
		})
	}
}

// 0.73 review R1-2: a failed cluster query stops the restore of a cluster
// VM instead of reading as "the VM is no cluster role".
func TestRestoreClusterQueryFails(t *testing.T) {
	vm := vmInfo{ID: "a64fb4a9-6ab2-4437-ac94-dc1964d2eca4", Name: "Win-VM1", Generation: 2}
	cfg, _ := json.Marshal(vm)
	sn := &repo.Snapshot{Hostname: "HV1", Guests: []repo.Guest{{Platform: "hyperv", VMID: 42, ID: vm.ID, Config: string(cfg),
		Disks: []repo.GuestDisk{{Key: "scsi0:0", Image: 0, Size: 64 << 20}}}}, Images: []repo.DiskImage{{Size: 64 << 20}}}
	originalPS := ps
	defer func() { ps = originalPS }()
	ps = func(_ context.Context, script string) ([]byte, error) {
		switch {
		case strings.Contains(script, "Get-ClusterResource"):
			return nil, errors.New("exit status 1: The cluster service is not running")
		case strings.Contains(script, psVMInfo), strings.HasPrefix(script, "@(Get-VM | Where-Object Name -eq "):
			return nil, nil // not on this host
		}
		t.Errorf("unexpected PowerShell call: %s", script)
		return nil, errors.New("unexpected PowerShell call")
	}
	_, err := Restore(context.Background(), nil, sn, RestoreOptions{VMID: 42, Cluster: true})
	if err == nil || !strings.Contains(err.Error(), "ask the cluster whether VM") {
		t.Fatalf("restore went on: %v", err)
	}
}

// 0.73 review R1-2: a VM deleted on this node but alive on another node of
// the cluster (no cluster role, so invisible here) is not recreated in its
// folder on the Cluster Shared Volume; nothing is written.
func TestRestoreCSVVMOnAnotherNode(t *testing.T) {
	vm := vmInfo{ID: "a64fb4a9-6ab2-4437-ac94-dc1964d2eca4", Name: "Win-VM1", Generation: 2, Path: `Q:\ClusterStorage\Volume1\Win-VM1`}
	cfg, _ := json.Marshal(vm)
	sn := &repo.Snapshot{Hostname: "OTHER-HV", Guests: []repo.Guest{{Platform: "hyperv", VMID: 42, ID: vm.ID, Config: string(cfg),
		Disks: []repo.GuestDisk{{Key: "scsi0:0", Image: 0, Size: 64 << 20}}}}, Images: []repo.DiskImage{{Size: 64 << 20}}}
	originalPS := ps
	defer func() { ps = originalPS }()
	ps = func(_ context.Context, script string) ([]byte, error) {
		switch {
		case strings.Contains(script, "Get-ClusterNode"):
			return []byte("HAS HV2\nEND"), nil
		case strings.Contains(script, "Get-ClusterResource"):
			return nil, nil // no cluster role
		case strings.Contains(script, psVMInfo), strings.HasPrefix(script, "@(Get-VM | Where-Object Name -eq "):
			return nil, nil // not on this host
		}
		t.Errorf("unexpected PowerShell call: %s", script)
		return nil, errors.New("unexpected PowerShell call")
	}
	_, err := Restore(context.Background(), nil, sn, RestoreOptions{VMID: 42, Cluster: true})
	if err == nil || !strings.Contains(err.Error(), "node HV2 has it") {
		t.Fatalf("restore went on: %v", err)
	}
}
