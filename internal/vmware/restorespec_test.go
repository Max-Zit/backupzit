package vmware

import (
	"context"
	"crypto/tls"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/types"

	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/vmspec"
)

func specSnapshot(sizes ...uint64) *repo.Snapshot {
	sn := &repo.Snapshot{}
	for _, s := range sizes {
		sn.Images = append(sn.Images, repo.DiskImage{Size: s})
	}
	return sn
}

func baseSpec() vmspec.Spec {
	return vmspec.Spec{Platform: vmspec.HyperV, Name: "web01", Sockets: 1, Cores: 2, MemoryMB: 2048, Firmware: vmspec.UEFI,
		OS: vmspec.OSWindows, Disks: []vmspec.Disk{{Image: 0, Size: 1 << 20, Key: "web01.vhdx"}}, NICs: []vmspec.NIC{{MAC: "00:15:5D:01:02:03"}}}
}

func TestPlanSpecValidation(t *testing.T) {
	sn := specSnapshot(1<<20, 2<<20, 0)
	for _, tc := range []struct {
		name string
		mod  func(*vmspec.Spec, *SpecOptions)
		bad  string
	}{
		{"ok", func(*vmspec.Spec, *SpecOptions) {}, ""},
		{"controller", func(_ *vmspec.Spec, o *SpecOptions) { o.Controller = "nvme" }, "controller"},
		{"nic model", func(_ *vmspec.Spec, o *SpecOptions) { o.NICModel = "e1000" }, "adapter model"},
		{"firmware", func(s *vmspec.Spec, _ *SpecOptions) { s.Firmware = "coreboot" }, "firmware"},
		{"os", func(s *vmspec.Spec, _ *SpecOptions) { s.OS = "beos" }, "OS family"},
		{"no memory", func(s *vmspec.Spec, _ *SpecOptions) { s.MemoryMB = 0 }, "memory"},
		{"huge memory", func(s *vmspec.Spec, _ *SpecOptions) { s.MemoryMB = 1 << 40 }, "memory"},
		{"negative cpus", func(s *vmspec.Spec, _ *SpecOptions) { s.Cores = -1 }, "CPU"},
		{"too many cpus", func(s *vmspec.Spec, _ *SpecOptions) { s.Sockets, s.Cores = 1<<20, 1<<20 }, "virtual CPUs"},
		{"no disks", func(s *vmspec.Spec, _ *SpecOptions) { s.Disks = nil }, "no disks"},
		{"image out of range", func(s *vmspec.Spec, _ *SpecOptions) { s.Disks[0].Image = 7 }, "no data"},
		{"negative image", func(s *vmspec.Spec, _ *SpecOptions) { s.Disks[0].Image = -1 }, "no data"},
		{"image twice", func(s *vmspec.Spec, _ *SpecOptions) { s.Disks = append(s.Disks, s.Disks[0]) }, "no data"},
		{"empty image", func(s *vmspec.Spec, _ *SpecOptions) { s.Disks[0].Image = 2 }, "empty"},
		{"too many disks", func(s *vmspec.Spec, _ *SpecOptions) { s.Disks = make([]vmspec.Disk, specMaxDisks+1) }, "at most"},
		{"too many nics", func(s *vmspec.Spec, _ *SpecOptions) { s.NICs = make([]vmspec.NIC, 11) }, "network adapters"},
		{"bad asked name", func(_ *vmspec.Spec, o *SpecOptions) { o.Name = "a/b" }, "VM name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, o := baseSpec(), SpecOptions{}
			tc.mod(&s, &o)
			_, err := planSpec(s, sn, o)
			if tc.bad == "" && err != nil || tc.bad != "" && (err == nil || !strings.Contains(err.Error(), tc.bad)) {
				t.Fatalf("err %v, want %q", err, tc.bad)
			}
		})
	}
}

func TestPlanSpecValues(t *testing.T) {
	s := baseSpec()
	s.Name = `..bad/name: "x"` + strings.Repeat("é", 60)
	s.Sockets, s.Cores, s.MemoryMB = 0, 0, 1023
	s.Firmware, s.SecureBoot = vmspec.BIOS, true
	sizes := make([]uint64, 17)
	s.Disks = nil
	for i := range sizes {
		sizes[i] = 1 << 20
		s.Disks = append(s.Disks, vmspec.Disk{Image: i})
	}
	p, err := planSpec(s, specSnapshot(sizes...), SpecOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if validName(p.name) != nil || len(p.name) > 80 || !strings.HasPrefix(p.name, "bad_name_ _x_") {
		t.Errorf("name %q", p.name)
	}
	if p.sockets != 1 || p.cores != 1 || p.memoryMB != 1024 || p.efi || p.secureBoot || len(p.notes) != 1 {
		t.Errorf("plan %+v", p)
	}
	// Unit 7 is the controller's: the 8th disk is scsi0:8, the 16th scsi1:0.
	if p.disks[6].key() != "scsi0:6" || p.disks[7].key() != "scsi0:8" || p.disks[14].key() != "scsi0:15" || p.disks[15].key() != "scsi1:0" {
		t.Errorf("disk keys %s %s %s %s", p.disks[6].key(), p.disks[7].key(), p.disks[14].key(), p.disks[15].key())
	}
	if _, err := specName("", "...."); err != nil {
		t.Error(err)
	}
	if n, _ := specName("", ""); n != "restored-vm" {
		t.Errorf("empty name -> %q", n)
	}
}

// With the controller and NIC model on automatic, Linux gets PVSCSI and
// VMXNET3 (cloud-image kernels have no LSI Logic SAS driver), Windows and
// unknown families LSI Logic SAS and e1000e; an explicit choice stays.
func TestPlanSpecDefaultsByOS(t *testing.T) {
	for _, tc := range []struct {
		os, ctrl, nic   string
		pvscsi, vmxnet3 bool
	}{
		{vmspec.OSLinux, "", "", true, true},
		{vmspec.OSWindows, "", "", false, false},
		{vmspec.OSOther, "", "", false, false},
		{"", "", "", false, false},
		{vmspec.OSLinux, "lsisas", "e1000e", false, false},
		{vmspec.OSLinux, "lsisas", "", false, true},
		{vmspec.OSLinux, "", "e1000e", true, false},
		{vmspec.OSWindows, "pvscsi", "vmxnet3", true, true},
		{vmspec.OSOther, "pvscsi", "", true, false},
	} {
		s := baseSpec()
		s.OS = tc.os
		p, err := planSpec(s, specSnapshot(1<<20), SpecOptions{Controller: tc.ctrl, NICModel: tc.nic})
		if err != nil {
			t.Fatalf("%+v: %v", tc, err)
		}
		if p.pvscsi != tc.pvscsi || p.vmxnet3 != tc.vmxnet3 {
			t.Errorf("os %q controller %q nic %q: pvscsi %v vmxnet3 %v, want %v %v", tc.os, tc.ctrl, tc.nic, p.pvscsi, p.vmxnet3, tc.pvscsi, tc.vmxnet3)
		}
	}
}

func TestPlanSpecMACs(t *testing.T) {
	s := baseSpec()
	s.NICs = []vmspec.NIC{{MAC: "00:50:56:01:02:0A"}, {MAC: "52:54:00:12:34:56"}, {MAC: "00:50:56:01:02:0a"}, {}, {MAC: "00:50:56:40:00:01"}, {MAC: "zz"}}
	p, err := planSpec(s, specSnapshot(1<<20), SpecOptions{KeepMACs: true})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(p.macs, ",") != "00:50:56:01:02:0a,,,,," || len(p.notes) != 5 {
		t.Errorf("macs %q notes %q", p.macs, p.notes)
	}
	p, _ = planSpec(s, specSnapshot(1<<20), SpecOptions{})
	if strings.Join(p.macs, "") != "" || len(p.macs) != 6 || len(p.notes) != 0 {
		t.Errorf("without KeepMACs: macs %q notes %q", p.macs, p.notes)
	}
}

func TestGuestIDs(t *testing.T) {
	for _, tc := range []struct{ os, hint, want string }{
		{vmspec.OSWindows, "", "windows9_64Guest"},
		{vmspec.OSWindows, "win10", "windows9_64Guest"},
		{vmspec.OSWindows, "win11", "windows11_64Guest"},
		{vmspec.OSWindows, "w2k8", "windows7Server64Guest"},
		{vmspec.OSWindows, "win7", "windows7_64Guest"},
		{vmspec.OSWindows, "Windows Server 2022", "windows2019srvNext_64Guest"},
		{vmspec.OSWindows, "Windows Server 2019", "windows2019srv_64Guest"},
		{vmspec.OSWindows, "Windows Server 2016", "windows9Server64Guest"},
		{vmspec.OSLinux, "l26", "otherLinux64Guest"},
		{vmspec.OSLinux, "Debian GNU/Linux 12", "debian11_64Guest"},
		{vmspec.OSLinux, "ubuntu", "ubuntu64Guest"},
		{vmspec.OSOther, "solaris", "otherGuest64"},
		{"", "", "otherGuest64"},
	} {
		if got, _ := guestIDs(tc.os, tc.hint); got != tc.want {
			t.Errorf("%s %q: %s, want %s", tc.os, tc.hint, got, tc.want)
		}
	}
}

func TestManualMAC(t *testing.T) {
	for in, want := range map[string]string{"00:50:56:00:00:00": "00:50:56:00:00:00", "00-50-56-3F-FF-FF": "00:50:56:3f:ff:ff",
		"00:50:56:40:00:00": "", "00:0c:29:01:02:03": "", "": "", "00:50:56:01:02:03:04:05": "", "'; rm -rf /": ""} {
		got, ok := manualMAC(in)
		if got != want || ok != (want != "") {
			t.Errorf("%q: %q %v, want %q", in, got, ok, want)
		}
	}
}

func TestSpecVMX(t *testing.T) {
	s := baseSpec()
	s.SecureBoot, s.Sockets, s.Cores = true, 2, 2
	s.Disks = []vmspec.Disk{{Image: 1}, {Image: 0}}
	s.NICs = []vmspec.NIC{{MAC: "00:50:56:00:00:01"}, {}}
	p, err := planSpec(s, specSnapshot(1<<20, 2<<20), SpecOptions{KeepMACs: true, Controller: "pvscsi", NICModel: "vmxnet3"})
	if err != nil {
		t.Fatal(err)
	}
	v := specVMX(p, `LAN "1"`, []string{"web01.vmdk", "web01_1.vmdk"}, "8.0.3")
	for k, want := range map[string]string{"virtualHW.version": "20", "guestOS": "windows9-64", "numvcpus": "4", "cpuid.coresPerSocket": "2",
		"memSize": "2048", "firmware": "efi", "uefi.secureBoot.enabled": "TRUE", "scsi0.virtualDev": "pvscsi",
		"scsi0:0.fileName": "web01.vmdk", "scsi0:1.fileName": "web01_1.vmdk", "bios.hddOrder": "scsi0:0,scsi0:1",
		"ethernet0.virtualDev": "vmxnet3", "ethernet0.addressType": "static", "ethernet0.address": "00:50:56:00:00:01",
		"ethernet1.addressType": "generated", "ethernet1.networkName": `LAN "1"`} {
		if got := v.Get(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	if strings.Contains(string(v.Bytes()), `LAN "1"`) {
		t.Error("quote in a value not escaped")
	}
	p.efi, p.secureBoot, p.pvscsi, p.vmxnet3 = false, false, false, false
	v = specVMX(p, "VM Network", []string{"a.vmdk", "b.vmdk"}, "6.7.0")
	if v.Get("firmware") != "bios" || v.Has("uefi.secureBoot.enabled") || v.Get("scsi0.virtualDev") != "lsisas1068" ||
		v.Get("ethernet0.virtualDev") != "e1000e" || v.Get("virtualHW.version") != "14" {
		t.Errorf("BIOS vmx:\n%s", v.Bytes())
	}
}

func TestHWVersion(t *testing.T) {
	for in, want := range map[string]int{"8.0.3": 20, "9.0": 20, "7.0.3": 17, "6.7.0": 14, "6.5.0": 13, "": 14} {
		if got := hwVersion(in); got != want {
			t.Errorf("%q: %d, want %d", in, got, want)
		}
	}
}

// specSim starts a simulated ESXi host (or vCenter) and replaces the disk
// writer: the simulator cannot convert uploaded sparse disks, so the fake
// creates an empty disk of the image's size and records it.
type specSim struct {
	c     *Client
	model *simulator.Model
	mu    sync.Mutex
	files map[string]uint64 // datastore path -> image size
	fail  int               // fail writing this disk (1-based), 0 = never
	n     int
}

func newSpecSim(t *testing.T, vcenter bool) *specSim {
	t.Helper()
	ctx := context.Background()
	model := simulator.ESX()
	if vcenter {
		model = simulator.VPX()
	}
	t.Cleanup(model.Remove)
	if err := model.Create(); err != nil {
		t.Fatal(err)
	}
	model.Service.TLS = new(tls.Config)
	s := model.Service.NewServer()
	t.Cleanup(s.Close)
	pw, _ := s.URL.User.Password()
	c, err := Connect(ctx, Conn{Host: s.URL.Host, User: s.URL.User.Username(), Password: pw})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Logout)
	sim := &specSim{c: c, model: model, files: map[string]uint64{}}
	old := writeSpecDisk
	t.Cleanup(func() { writeSpecDisk = old })
	writeSpecDisk = func(c *Client, ctx context.Context, _ *repo.Repository, img *repo.DiskImage, p dsPath, _ string, progress func(uint64)) error {
		sim.mu.Lock()
		sim.n++
		n := sim.n
		sim.mu.Unlock()
		if n == sim.fail {
			return errors.New("disk write failed")
		}
		tk, err := object.NewVirtualDiskManager(c.vim).CreateVirtualDisk(ctx, p.String(), c.dc, &types.FileBackedVirtualDiskSpec{
			VirtualDiskSpec: types.VirtualDiskSpec{DiskType: string(types.VirtualDiskTypeThin), AdapterType: string(types.VirtualDiskAdapterTypeLsiLogic)},
			CapacityKb:      int64(img.Size / 1024)}) // #nosec G115 -- test sizes
		if err := c.wait(ctx, tk, err); err != nil {
			return err
		}
		sim.mu.Lock()
		sim.files[p.String()] = img.Size
		sim.mu.Unlock()
		progress(img.Size)
		return nil
	}
	return sim
}

func (sim *specSim) vmConfig(t *testing.T, moid string) *types.VirtualMachineConfigInfo {
	t.Helper()
	var m mo.VirtualMachine
	if err := object.NewVirtualMachine(sim.c.vim, vmRef(moid)).Properties(context.Background(), vmRef(moid), []string{"config"}, &m); err != nil {
		t.Fatal(err)
	}
	return m.Config
}

func TestRestoreSpecSimulator(t *testing.T) {
	ctx := context.Background()
	sim := newSpecSim(t, false)
	c := sim.c
	sn := specSnapshot(1<<20, 2<<20, 3<<20)

	// UEFI + Secure Boot, three disks booting from the third image first,
	// default controller and adapters, MACs kept where VMware allows.
	s := baseSpec()
	s.Sockets, s.Cores, s.SecureBoot, s.OSHint = 2, 2, true, "Windows Server 2019"
	s.Disks = []vmspec.Disk{{Image: 2, Key: "boot"}, {Image: 0, Key: "data1"}, {Image: 1, Key: "data2"}}
	s.NICs = []vmspec.NIC{{MAC: "00:50:56:01:02:03"}, {MAC: "00:15:5d:01:02:03"}}
	var last, total uint64
	res, err := c.RestoreSpec(ctx, nil, sn, s, SpecOptions{Name: "uefi-vm", KeepMACs: true, Start: true,
		Progress: func(d, tt uint64) { last, total = d, tt }})
	if err != nil {
		t.Fatal(err)
	}
	if last != 6<<20 || total != 6<<20 {
		t.Errorf("progress %d of %d", last, total)
	}
	if len(res.Disks) != 3 || sim.files[res.Disks[0]] != 3<<20 || !strings.HasSuffix(res.Disks[0], "uefi-vm/uefi-vm.vmdk") {
		t.Errorf("disks %v (%v)", res.Disks, sim.files)
	}
	if len(res.Notes) != 1 || !strings.Contains(res.Notes[0], "adapter 2") {
		t.Errorf("notes %q", res.Notes)
	}
	cfg := sim.vmConfig(t, res.MoID)
	if cfg.Firmware != "efi" || cfg.BootOptions == nil || cfg.BootOptions.EfiSecureBootEnabled == nil || !*cfg.BootOptions.EfiSecureBootEnabled ||
		cfg.GuestId != "windows2019srv_64Guest" || cfg.Hardware.NumCPU != 4 || cfg.Hardware.NumCoresPerSocket == nil || *cfg.Hardware.NumCoresPerSocket != 2 || cfg.Hardware.MemoryMB != 2048 {
		t.Errorf("config: fw %s guest %s cpu %d/%v mem %d", cfg.Firmware, cfg.GuestId, cfg.Hardware.NumCPU, cfg.Hardware.NumCoresPerSocket, cfg.Hardware.MemoryMB)
	}
	devs := object.VirtualDeviceList(cfg.Hardware.Device)
	files := map[int32]string{}
	for _, d := range devs.SelectByType((*types.VirtualDisk)(nil)) {
		files[d.GetVirtualDevice().Key] = d.GetVirtualDevice().Backing.(types.BaseVirtualDeviceFileBackingInfo).GetVirtualDeviceFileBackingInfo().FileName
	}
	var order []uint64
	for _, b := range cfg.BootOptions.BootOrder {
		order = append(order, sim.files[files[b.(*types.VirtualMachineBootOptionsBootableDiskDevice).DeviceKey]])
	}
	if len(order) != 3 || order[0] != 3<<20 || order[1] != 1<<20 || order[2] != 2<<20 {
		t.Errorf("boot order by image size: %v", order)
	}
	if len(devs.SelectByType((*types.VirtualLsiLogicSASController)(nil))) != 1 {
		t.Error("no LSI Logic SAS controller")
	}
	nics := devs.SelectByType((*types.VirtualE1000e)(nil))
	if len(nics) != 2 {
		t.Fatalf("e1000e adapters: %d", len(nics))
	}
	e0, e1 := nics[0].(types.BaseVirtualEthernetCard).GetVirtualEthernetCard(), nics[1].(types.BaseVirtualEthernetCard).GetVirtualEthernetCard()
	if e0.AddressType != "manual" || e0.MacAddress != "00:50:56:01:02:03" || e1.AddressType != "generated" || e1.MacAddress == "00:15:5d:01:02:03" {
		t.Errorf("MACs: %s %s / %s %s", e0.AddressType, e0.MacAddress, e1.AddressType, e1.MacAddress)
	}
	if st := c.powerState(ctx, res.MoID); st != "poweredOn" || !res.Started {
		t.Errorf("not started: %s", st)
	}

	// BIOS, PVSCSI + vmxnet3, Linux, the TPM noted (no key provider).
	s = baseSpec()
	s.Name, s.Firmware, s.OS, s.OSHint, s.TPM = "linux:01", vmspec.BIOS, vmspec.OSLinux, "Ubuntu", true
	s.Disks = []vmspec.Disk{{Image: 0}}
	res, err = c.RestoreSpec(ctx, nil, sn, s, SpecOptions{Controller: "pvscsi", NICModel: "vmxnet3"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Name != "linux_01" || len(res.Notes) != 1 || !strings.Contains(res.Notes[0], "TPM") {
		t.Errorf("name %q notes %q", res.Name, res.Notes)
	}
	cfg = sim.vmConfig(t, res.MoID)
	devs = cfg.Hardware.Device
	if cfg.Firmware != "bios" || cfg.GuestId != "ubuntu64Guest" || len(devs.SelectByType((*types.ParaVirtualSCSIController)(nil))) != 1 ||
		len(devs.SelectByType((*types.VirtualVmxnet3)(nil))) != 1 || len(devs.SelectByType((*types.VirtualTPM)(nil))) != 0 {
		t.Errorf("BIOS VM: fw %s guest %s", cfg.Firmware, cfg.GuestId)
	}
	if st := c.powerState(ctx, res.MoID); st != "poweredOff" || res.Started {
		t.Errorf("started without Start: %s", st)
	}

	// Taken names (any case) and existing folders are refused; nothing is
	// created or removed.
	vms, _ := c.VMs(ctx)
	before := len(vms)
	if _, err := c.RestoreSpec(ctx, nil, sn, baseSpec(), SpecOptions{Name: strings.ToUpper("uefi-vm")}); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("taken name: %v", err)
	}
	if err := c.mkdir(ctx, "LocalDS_0", "leftover"); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"leftover", "LeftOver"} {
		if _, err := c.RestoreSpec(ctx, nil, sn, baseSpec(), SpecOptions{Name: n}); err == nil || !strings.Contains(err.Error(), "folder") {
			t.Errorf("existing folder %s: %v", n, err)
		}
	}
	if ok, _ := c.folderExists(ctx, "LocalDS_0", "leftover"); !ok {
		t.Error("an existing folder was removed")
	}
	if _, err := c.RestoreSpec(ctx, nil, sn, baseSpec(), SpecOptions{Name: "x", Network: "no-such-net"}); err == nil {
		t.Error("unknown network accepted")
	}
	if _, err := c.RestoreSpec(ctx, nil, sn, baseSpec(), SpecOptions{Name: "x", Datastore: "no-such-ds"}); err == nil {
		t.Error("unknown datastore accepted")
	}

	// A failed disk removes the new folder and creates no VM.
	sim.n, sim.fail = 0, 2
	s = baseSpec()
	s.Disks = []vmspec.Disk{{Image: 0}, {Image: 1}}
	if _, err := c.RestoreSpec(ctx, nil, sn, s, SpecOptions{Name: "broken"}); err == nil || !strings.Contains(err.Error(), "disk 2") {
		t.Errorf("failed disk: %v", err)
	}
	if ok, err := c.folderExists(ctx, "LocalDS_0", "broken"); ok || err != nil {
		t.Error("the new folder was left behind")
	}
	if vms, _ = c.VMs(ctx); len(vms) != before {
		t.Errorf("VMs %d, before %d", len(vms), before)
	}
}

// On vCenter with a key provider the VM gets an empty vTPM, on the host
// asked for.
func TestRestoreSpecVCenterTPM(t *testing.T) {
	ctx := context.Background()
	sim := newSpecSim(t, true)
	sim.model.Map().CryptoManager().KmipServers = append(sim.model.Map().CryptoManager().KmipServers,
		types.KmipClusterInfo{ClusterId: types.KeyProviderId{Id: "kp"}, UseAsDefault: true})
	hosts, err := sim.c.Hosts(ctx)
	if err != nil || len(hosts) < 2 {
		t.Fatalf("hosts %v %v", hosts, err)
	}
	node := hosts[len(hosts)-1].Name
	s := baseSpec()
	s.TPM = true
	res, err := sim.c.RestoreSpec(ctx, nil, specSnapshot(1<<20), s, SpecOptions{Node: node})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Notes) != 1 || !strings.Contains(res.Notes[0], "empty virtual TPM") {
		t.Errorf("notes %q", res.Notes)
	}
	cfg := sim.vmConfig(t, res.MoID)
	if len(object.VirtualDeviceList(cfg.Hardware.Device).SelectByType((*types.VirtualTPM)(nil))) != 1 {
		t.Error("no vTPM")
	}
	vms, _ := sim.c.VMs(ctx)
	for _, v := range vms {
		if v.MoID == res.MoID && v.Host != node {
			t.Errorf("placed on %s, want %s", v.Host, node)
		}
	}
	if _, err := sim.c.RestoreSpec(ctx, nil, specSnapshot(1<<20), baseSpec(), SpecOptions{Name: "y", Node: "no-such-host"}); err == nil {
		t.Error("unknown host accepted")
	}
}

// Without a chosen datastore the one with most free space is used, never an
// instant recovery NFS datastore ("backupzit-<agent>"), even with more.
func TestRestoreSpecSkipsInstantDatastore(t *testing.T) {
	ctx := context.Background()
	sim := newSpecSim(t, false)
	c := sim.c
	hosts, err := c.find.HostSystemList(ctx, "*")
	if err != nil || len(hosts) == 0 {
		t.Fatalf("hosts %v", err)
	}
	dss, err := hosts[0].ConfigManager().DatastoreSystem(ctx)
	if err != nil {
		t.Fatal(err)
	}
	nfs, err := dss.CreateLocalDatastore(ctx, InstantDatastore("proxy"), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sd := sim.model.Map().Get(nfs.Reference()).(*simulator.Datastore)
	sd.Summary.FreeSpace = sd.Summary.Capacity * 4
	sd.Summary.Capacity *= 4
	res, err := c.RestoreSpec(ctx, nil, specSnapshot(1<<20), baseSpec(), SpecOptions{Name: "pick"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(res.VMX, "[LocalDS_0]") {
		t.Errorf("restored to %s", res.VMX)
	}
}

// The restore's folder is created exclusively: one that exists already
// (a parallel restore's) is an error and stays as it is.
func TestMkdirNewExclusive(t *testing.T) {
	ctx := context.Background()
	c := newSpecSim(t, false).c
	if err := c.mkdirNew(ctx, "LocalDS_0", "race"); err != nil {
		t.Fatal(err)
	}
	if err := c.mkdirNew(ctx, "LocalDS_0", "race"); err == nil {
		t.Error("an existing folder was accepted")
	}
	if ok, err := c.folderExists(ctx, "LocalDS_0", "race"); !ok || err != nil {
		t.Errorf("folder gone: %v %v", ok, err)
	}
}

// A native restore as new never shares an existing folder: a folder of
// the same name (another restore's, also one started in the same minute)
// makes it take the next free name, which it creates itself.
func TestNewDirNeverShares(t *testing.T) {
	ctx := context.Background()
	c := newSpecSim(t, false).c
	if err := c.mkdirNew(ctx, "LocalDS_0", "web-restored"); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"web-restored_2", "web-restored_3"} {
		got, err := c.newDir(ctx, "LocalDS_0", "web-restored")
		if err != nil || got != want {
			t.Fatalf("newDir = %q, %v; want %q", got, err, want)
		}
		if ok, err := c.folderExists(ctx, "LocalDS_0", got); !ok || err != nil {
			t.Fatalf("%s not created: %v %v", got, ok, err)
		}
	}
}
