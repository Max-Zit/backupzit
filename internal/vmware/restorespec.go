package vmware

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/vmware/govmomi/crypto"
	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/property"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/types"

	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/vmspec"
)

// SpecOptions are the options of a restore of a VM backed up on another
// hypervisor (0.74).
type SpecOptions struct {
	Name       string // "" = the source VM's name, made valid
	Datastore  string // "" = the datastore with the most free space
	Node       string // ESXi host under vCenter ("" = first connected)
	Network    string // port group ("" = "VM Network" or the first)
	Controller string // "lsisas" or "pvscsi"; "" = by OS family (specDefaults)
	NICModel   string // "e1000e" or "vmxnet3"; "" = by OS family (specDefaults)
	KeepMACs   bool
	Start      bool
	Progress   func(done, total uint64)
	Log        func(msg string, kv ...any)
}

// Limits of a VM created from a Spec (vSphere 7/8 maxima, kept lower where
// a converted VM never needs more).
const (
	specMaxVCPUs    = 768
	specMaxMemoryMB = 24 << 20 // 24 TB
	specMaxNICs     = 10
	specBusDisks    = 15 // SCSI units per controller (unit 7 is the controller)
	specMaxBuses    = 4
	specMaxDisks    = specBusDisks * specMaxBuses
)

// specPlan is a validated Spec with the choices of the restore: only values
// in it reach a vSphere configuration or a .vmx file.
type specPlan struct {
	name       string
	guestID    string // API guestId
	guestVMX   string // the same for a .vmx file (guestOS)
	sockets    int32
	cores      int32
	memoryMB   int64
	efi        bool
	secureBoot bool
	tpm        bool // the source had a TPM: add an empty one if possible
	pvscsi     bool
	vmxnet3    bool
	disks      []specDisk
	macs       []string // per NIC: manual address, "" = generated
	notes      []string
}

type specDisk struct {
	image int
	src   string // source disk name, for messages
	bus   int32
	unit  int32
	size  uint64
}

// key is the disk's vmx device name (scsi0:0).
func (d specDisk) key() string { return fmt.Sprintf("scsi%d:%d", d.bus, d.unit) }

// specName is the name of the new VM: the one asked for (which must be
// valid), or the source's name made valid.
func specName(asked, source string) (string, error) {
	if asked != "" {
		if err := validName(asked); err != nil {
			return "", err
		}
		return asked, nil
	}
	n := strings.TrimLeft(badNameChars.ReplaceAllString(strings.TrimSpace(source), "_"), ".")
	n = strings.ToValidUTF8(n, "_")
	for len(n) > 80 {
		_, size := utf8.DecodeLastRuneInString(n)
		n = n[:len(n)-size]
	}
	n = strings.TrimSpace(n)
	if n == "" {
		n = "restored-vm"
	}
	if err := validName(n); err != nil {
		return "", err
	}
	return n, nil
}

// guestIDs maps an OS family and the source's type string to a vSphere
// guest type: the API guestId and the .vmx guestOS. Only ids known since
// ESXi 7.0 U2 are used; the exact Windows or Linux version only changes
// defaults, not whether the guest boots.
func guestIDs(osFamily, hint string) (api, vmxID string) {
	h := strings.ToLower(hint)
	has := func(s ...string) bool {
		for _, x := range s {
			if strings.Contains(h, x) {
				return true
			}
		}
		return false
	}
	switch osFamily {
	case vmspec.OSWindows:
		switch {
		case has("srvnext", "2022", "2025"):
			return string(types.VirtualMachineGuestOsIdentifierWindows2019srvNext_64Guest), "windows2019srvnext-64"
		case has("2019"):
			return string(types.VirtualMachineGuestOsIdentifierWindows2019srv_64Guest), "windows2019srv-64"
		case has("w2k8", "2008", "windows7srv"):
			return string(types.VirtualMachineGuestOsIdentifierWindows7Server64Guest), "windows7srv-64"
		case has("srv", "server", "2016"):
			return string(types.VirtualMachineGuestOsIdentifierWindows9Server64Guest), "windows9srv-64"
		case has("win11", "windows11"):
			return string(types.VirtualMachineGuestOsIdentifierWindows11_64Guest), "windows11-64"
		case has("win7", "windows7"):
			return string(types.VirtualMachineGuestOsIdentifierWindows7_64Guest), "windows7-64"
		}
		return string(types.VirtualMachineGuestOsIdentifierWindows9_64Guest), "windows9-64"
	case vmspec.OSLinux:
		switch {
		case has("debian"):
			return string(types.VirtualMachineGuestOsIdentifierDebian11_64Guest), "debian11-64"
		case has("ubuntu"):
			return string(types.VirtualMachineGuestOsIdentifierUbuntu64Guest), "ubuntu-64"
		}
		return string(types.VirtualMachineGuestOsIdentifierOtherLinux64Guest), "otherlinux-64"
	}
	return string(types.VirtualMachineGuestOsIdentifierOtherGuest64), "other-64"
}

// manualMAC checks a MAC address for a manual (static) address on VMware,
// which allows only 00:50:56:00:00:00 – 00:50:56:3F:FF:FF; it returns the
// address in vSphere's form.
func manualMAC(s string) (string, bool) {
	hw, err := net.ParseMAC(strings.TrimSpace(s))
	if err != nil || len(hw) != 6 {
		return "", false
	}
	if hw[0] != 0x00 || hw[1] != 0x50 || hw[2] != 0x56 || hw[3] > 0x3f {
		return "", false
	}
	return hw.String(), true
}

// specDefaults reports whether a restore that leaves the disk controller and
// network adapter on automatic gets PVSCSI and VMXNET3: Linux does (every
// current Linux kernel has both drivers; cloud-image kernels often lack the
// LSI Logic SAS one and then hang at boot); Windows and unknown families get
// LSI Logic SAS and e1000e, whose drivers Windows has built in.
func specDefaults(osFamily string) (pvscsi, vmxnet3 bool) {
	l := osFamily == vmspec.OSLinux
	return l, l
}

// planSpec validates s against the backup and the options. The stored
// configuration is untrusted (a backup can come from another console):
// every value is checked or mapped to a fixed set here.
func planSpec(s vmspec.Spec, sn *repo.Snapshot, o SpecOptions) (*specPlan, error) {
	p := &specPlan{}
	var err error
	if p.name, err = specName(o.Name, s.Name); err != nil {
		return nil, err
	}
	defPV, defVMX := specDefaults(s.OS)
	switch o.Controller {
	case "":
		p.pvscsi = defPV
	case "lsisas":
	case "pvscsi":
		p.pvscsi = true
	default:
		return nil, fmt.Errorf("unknown disk controller %q (lsisas or pvscsi)", o.Controller)
	}
	switch o.NICModel {
	case "":
		p.vmxnet3 = defVMX
	case "e1000e":
	case "vmxnet3":
		p.vmxnet3 = true
	default:
		return nil, fmt.Errorf("unknown network adapter model %q (e1000e or vmxnet3)", o.NICModel)
	}
	if s.Sockets < 0 || s.Cores < 0 {
		return nil, fmt.Errorf("invalid CPU count %d × %d", s.Sockets, s.Cores)
	}
	sockets, cores := max(s.Sockets, 1), max(s.Cores, 1)
	if sockets > specMaxVCPUs || cores > specMaxVCPUs || sockets*cores > specMaxVCPUs {
		return nil, fmt.Errorf("%d × %d virtual CPUs are more than VMware allows (%d)", sockets, cores, specMaxVCPUs)
	}
	p.sockets, p.cores = int32(sockets), int32(cores) // #nosec G115 -- checked above
	if s.MemoryMB <= 0 || s.MemoryMB > specMaxMemoryMB {
		return nil, fmt.Errorf("invalid memory size %d MB", s.MemoryMB)
	}
	// vSphere wants a multiple of 4 MB.
	p.memoryMB = int64((s.MemoryMB + 3) / 4 * 4)
	switch s.Firmware {
	case vmspec.BIOS:
		if s.SecureBoot {
			p.notes = append(p.notes, "Secure Boot needs UEFI; the VM boots with BIOS without it")
		}
	case vmspec.UEFI:
		p.efi, p.secureBoot = true, s.SecureBoot
	default:
		return nil, fmt.Errorf("unknown firmware %q", s.Firmware)
	}
	p.tpm = s.TPM
	switch s.OS {
	case vmspec.OSWindows, vmspec.OSLinux, vmspec.OSOther, "":
	default:
		return nil, fmt.Errorf("unknown OS family %q", s.OS)
	}
	p.guestID, p.guestVMX = guestIDs(s.OS, s.OSHint)

	if len(s.Disks) == 0 {
		return nil, errors.New("the backup has no disks of this VM")
	}
	if len(s.Disks) > specMaxDisks {
		return nil, fmt.Errorf("the VM has %d disks; at most %d can be restored to VMware", len(s.Disks), specMaxDisks)
	}
	used := map[int]bool{}
	for i, d := range s.Disks {
		if d.Image < 0 || d.Image >= len(sn.Images) || used[d.Image] {
			return nil, fmt.Errorf("disk %d (%.40q) has no data in the backup", i+1, d.Key)
		}
		used[d.Image] = true
		size := sn.Images[d.Image].Size
		if size == 0 {
			return nil, fmt.Errorf("disk %d (%.40q) is empty in the backup", i+1, d.Key)
		}
		bus, k := i/specBusDisks, i%specBusDisks
		unit := k
		if k >= 7 {
			unit = k + 1 // unit 7 is the controller's own
		}
		p.disks = append(p.disks, specDisk{image: d.Image, src: d.Key, bus: int32(bus), unit: int32(unit), size: size}) // #nosec G115 -- at most 4 × 16
	}

	if len(s.NICs) > specMaxNICs {
		return nil, fmt.Errorf("the VM has %d network adapters; VMware allows %d", len(s.NICs), specMaxNICs)
	}
	seen := map[string]bool{}
	for i, n := range s.NICs {
		mac := ""
		if o.KeepMACs {
			m, ok := manualMAC(n.MAC)
			switch {
			case n.MAC == "":
				p.notes = append(p.notes, fmt.Sprintf("network adapter %d had no recorded MAC address; it gets a new one", i+1))
			case !ok:
				p.notes = append(p.notes, fmt.Sprintf("network adapter %d: MAC address %.20q is outside the range VMware allows for fixed addresses (00:50:56:00:00:00 – 00:50:56:3F:FF:FF); it gets a new one", i+1, n.MAC))
			case seen[m]:
				p.notes = append(p.notes, fmt.Sprintf("network adapter %d: MAC address %s is used twice; it gets a new one", i+1, m))
			default:
				mac = m
				seen[m] = true
			}
		}
		p.macs = append(p.macs, mac)
	}
	return p, nil
}

// specTarget is where the new VM goes.
type specTarget struct {
	host     *object.HostSystem
	pool     *object.ResourcePool
	ds       string
	network  string
	netRef   types.ManagedObjectReference
	keyOK    bool // a key provider for a vTPM is set up
	dsFree   uint64
	hostName string
}

// target chooses the host, the datastore and the port group.
func (c *Client) specTarget(ctx context.Context, o SpecOptions, needNet bool) (*specTarget, error) {
	node := ""
	if c.VCenter {
		node = o.Node
	}
	h, pool, err := c.hostAndPool(ctx, node)
	if err != nil {
		return nil, err
	}
	t := &specTarget{host: h, pool: pool}
	var hm mo.HostSystem
	pc := property.DefaultCollector(c.vim)
	if err := pc.RetrieveOne(ctx, h.Reference(), []string{"name", "datastore", "network"}, &hm); err != nil {
		return nil, err
	}
	t.hostName = hm.Name

	// Datastores the host can reach.
	var dss []mo.Datastore
	if len(hm.Datastore) > 0 {
		if err := pc.Retrieve(ctx, hm.Datastore, []string{"summary"}, &dss); err != nil {
			return nil, err
		}
	}
	sort.Slice(dss, func(i, j int) bool { return dss[i].Summary.Name < dss[j].Summary.Name })
	var best *types.DatastoreSummary
	for i := range dss {
		sm := &dss[i].Summary
		if !sm.Accessible {
			continue
		}
		if o.Datastore != "" {
			if sm.Name == o.Datastore {
				best = sm
				break
			}
			continue
		}
		// Never pick an instant recovery NFS datastore (served by a proxy
		// agent for a while only) on its own.
		if strings.HasPrefix(sm.Name, instantDSPrefix) {
			continue
		}
		if best == nil || sm.FreeSpace > best.FreeSpace {
			best = sm
		}
	}
	if best == nil {
		if o.Datastore != "" {
			return nil, fmt.Errorf("datastore %q is not available on %s", o.Datastore, hm.Name)
		}
		return nil, fmt.Errorf("%s has no available datastore", hm.Name)
	}
	t.ds, t.dsFree = best.Name, uint64(max(best.FreeSpace, 0)) // #nosec G115 -- not negative

	// Port groups of the host.
	if needNet {
		var nets []mo.Network
		if len(hm.Network) > 0 {
			if err := pc.Retrieve(ctx, hm.Network, []string{"name"}, &nets); err != nil {
				return nil, err
			}
		}
		sort.Slice(nets, func(i, j int) bool { return nets[i].Name < nets[j].Name })
		want := o.Network
		if want == "" {
			want = "VM Network"
		}
		for _, n := range nets {
			if n.Name == want {
				t.network, t.netRef = n.Name, n.Self
			}
		}
		if t.network == "" {
			if o.Network != "" || len(nets) == 0 {
				if o.Network == "" {
					return nil, fmt.Errorf("%s has no network for the VM's adapters", hm.Name)
				}
				return nil, fmt.Errorf("network %q is not available on %s", o.Network, hm.Name)
			}
			t.network, t.netRef = nets[0].Name, nets[0].Self
		}
	}
	// A virtual TPM needs a key provider, which only vCenter has.
	if c.VCenter && c.useAPI {
		if m, err := crypto.GetManagerKmip(c.vim); err == nil {
			if id, err := m.GetDefaultKmsClusterID(ctx, nil, true); err == nil && id != "" {
				t.keyOK = true
			}
		}
	}
	return t, nil
}

// writeSpecDisk writes one disk image (the VMware restore's own path; a
// variable for tests, as the simulator cannot convert uploaded disks).
var writeSpecDisk = func(c *Client, ctx context.Context, r *repo.Repository, img *repo.DiskImage, p dsPath, key string, progress func(uint64)) error {
	return c.writeDisk(ctx, r, img, p, key, progress)
}

// RestoreSpec creates a new VM from s on the host and uploads the disk
// images of sn as VMDK files. It never touches an existing VM.
func (c *Client) RestoreSpec(ctx context.Context, r *repo.Repository, sn *repo.Snapshot, s vmspec.Spec, o SpecOptions) (res *RestoreResult, err error) {
	if o.Log == nil {
		o.Log = func(string, ...any) {}
	}
	p, err := planSpec(s, sn, o)
	if err != nil {
		return nil, err
	}
	if err := c.needSSH(ctx); err != nil {
		return nil, err
	}
	vms, err := c.VMs(ctx)
	if err != nil {
		return nil, err
	}
	for _, v := range vms {
		if strings.EqualFold(v.Name, p.name) {
			return nil, fmt.Errorf("a VM named %q already exists", p.name)
		}
	}
	t, err := c.specTarget(ctx, o, len(p.macs) > 0)
	if err != nil {
		return nil, err
	}
	dir := p.name
	taken, err := c.folderExists(ctx, t.ds, dir)
	if err != nil {
		return nil, fmt.Errorf("check datastore %s: %w", t.ds, err)
	}
	if taken {
		return nil, fmt.Errorf("the folder %q already exists on datastore %s; choose another name", dir, t.ds)
	}
	var total uint64
	for _, d := range p.disks {
		total += d.size
	}
	data := make([]uint64, len(p.disks))
	for i, d := range p.disks {
		data[i] = restoreData(&sn.Images[d.image])
	}
	if err := c.checkSpace(ctx, t.ds, data); err != nil {
		return nil, err
	}
	if total > t.dsFree {
		p.notes = append(p.notes, fmt.Sprintf("the disks can grow to %d GB, more than the %d GB datastore %s has free", total>>30, t.dsFree>>30, t.ds))
	}
	vmxPath := dsPath{DS: t.ds, Path: dir + "/" + dir + ".vmx"}
	res = &RestoreResult{Name: p.name, VMX: vmxPath.String()}

	// Created exclusively: a parallel restore of the same name that got
	// past the checks above fails here, before it can register a clean-up
	// that would remove the other restore's folder.
	if err := c.mkdirNew(ctx, t.ds, dir); err != nil {
		return nil, fmt.Errorf("create folder %q on datastore %s (it may exist already; choose another name): %w", dir, t.ds, err)
	}
	moid := ""
	defer func() {
		if err == nil {
			return
		}
		// Remove only what this restore created.
		cctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		if moid != "" {
			_ = c.destroyVM(cctx, moid)
		}
		_ = c.removeDir(cctx, t.ds, dir)
	}()

	var done uint64
	progress := func(n uint64) {
		done += n
		if o.Progress != nil {
			o.Progress(done, max(total, done))
		}
	}
	files := make([]string, len(p.disks))
	for i, d := range p.disks {
		files[i] = dir + ".vmdk"
		if i > 0 {
			files[i] = fmt.Sprintf("%s_%d.vmdk", dir, i)
		}
		dp := vmxPath.join(files[i])
		o.Log("restoring disk", "disk", d.src, "file", dp.String())
		img := sn.Images[d.image]
		if err := writeSpecDisk(c, ctx, r, &img, dp, d.key(), progress); err != nil {
			return nil, fmt.Errorf("disk %d: %w", i+1, err)
		}
		res.Disks = append(res.Disks, dp.String())
	}

	if p.tpm && !(c.useAPI && t.keyOK) {
		p.tpm = false
		p.notes = append(p.notes, "the source VM had a virtual TPM; this host has no key provider (vCenter), so the VM has none: BitLocker or other keys sealed to the old TPM need their recovery key")
	}
	if c.useAPI {
		moid, err = c.createSpecVM(ctx, p, t, vmxPath, files)
	} else {
		if err = c.put(ctx, vmxPath, specVMX(p, t.network, files, c.Version).Bytes()); err != nil {
			return nil, fmt.Errorf("write configuration: %w", err)
		}
		moid, err = c.registerVM(ctx, vmxPath, p.name, "")
	}
	if err != nil {
		return nil, fmt.Errorf("create VM: %w", err)
	}
	res.MoID = moid
	res.Notes = append(res.Notes, p.notes...)
	if o.Start {
		if err := c.powerOn(ctx, moid); err != nil {
			res.Notes = append(res.Notes, "the VM could not be started: "+err.Error())
		} else {
			res.Started = true
		}
	}
	return res, nil
}

// destroyVM deletes a VM this restore created, with its files.
func (c *Client) destroyVM(ctx context.Context, moid string) error {
	if c.useAPI {
		t, err := object.NewVirtualMachine(c.vim, vmRef(moid)).Destroy(ctx)
		return c.wait(ctx, t, err)
	}
	_, err := c.run(ctx, "vim-cmd vmsvc/destroy "+sq(moid))
	return err
}

// folderExists reports whether the top-level folder dir exists on datastore
// ds (in any case, as some datastores ignore it). Through the API the
// datastore browser answers; a search that fails is an error, never "free".
func (c *Client) folderExists(ctx context.Context, ds, dir string) (bool, error) {
	if !c.useAPI {
		return c.exists(ctx, ds, dir), nil
	}
	if c.exists(ctx, ds, dir) {
		return true, nil
	}
	d, err := c.find.Datastore(ctx, ds)
	if err != nil {
		return false, err
	}
	b, err := d.Browser(ctx)
	if err != nil {
		return false, err
	}
	t, err := b.SearchDatastore(ctx, dsPath{DS: ds}.String(), &types.HostDatastoreBrowserSearchSpec{
		Query: []types.BaseFileQuery{&types.FolderFileQuery{}}, MatchPattern: []string{"*"}})
	if err != nil {
		return false, err
	}
	info, err := t.WaitForResult(ctx)
	if err != nil {
		return false, err
	}
	res, ok := info.Result.(types.HostDatastoreBrowserSearchResults)
	if !ok {
		return false, errors.New("unexpected answer of the datastore browser")
	}
	for _, f := range res.File {
		if strings.EqualFold(strings.TrimSuffix(f.GetFileInfo().Path, "/"), dir) {
			return true, nil
		}
	}
	return false, nil
}

// createSpecVM creates the VM through the API with the disks already
// written to the datastore, and sets the boot order to the disks' order.
func (c *Client) createSpecVM(ctx context.Context, p *specPlan, t *specTarget, vmxPath dsPath, files []string) (string, error) {
	var backing types.BaseVirtualDeviceBackingInfo
	if len(p.macs) > 0 {
		var nr object.NetworkReference
		switch t.netRef.Type {
		case "DistributedVirtualPortgroup":
			nr = object.NewDistributedVirtualPortgroup(c.vim, t.netRef)
		case "OpaqueNetwork":
			nr = object.NewOpaqueNetwork(c.vim, t.netRef)
		default:
			nr = object.NewNetwork(c.vim, t.netRef)
		}
		var err error
		if backing, err = nr.EthernetCardBackingInfo(ctx); err != nil {
			return "", fmt.Errorf("network %s: %w", t.network, err)
		}
	}
	folders, err := c.dc.Folders(ctx)
	if err != nil {
		return "", err
	}
	tpm := p.tpm
	for {
		spec := specConfig(p, vmxPath, files, backing, tpm)
		task, err := folders.VmFolder.CreateVM(ctx, spec, t.pool, t.host)
		var info *types.TaskInfo
		if err == nil {
			info, err = task.WaitForResult(ctx)
		}
		if err != nil {
			if tpm && ctx.Err() == nil {
				// The key provider refused: the VM without a vTPM.
				tpm = false
				p.notes = append(p.notes, "the VM could not get a virtual TPM ("+err.Error()+"); it has none: BitLocker or other keys sealed to the old TPM need their recovery key")
				continue
			}
			return "", err
		}
		ref, ok := info.Result.(types.ManagedObjectReference)
		if !ok {
			return "", errors.New("no VM in the answer")
		}
		if tpm {
			p.notes = append(p.notes, "the VM has a new, empty virtual TPM: BitLocker or other keys sealed to the old TPM need their recovery key")
		}
		if err := c.setSpecBootOrder(ctx, ref, vmxPath, files); err != nil {
			return ref.Value, fmt.Errorf("boot order: %w", err)
		}
		return ref.Value, nil
	}
}

// specConfig is the vSphere configuration of the new VM.
func specConfig(p *specPlan, vmxPath dsPath, files []string, backing types.BaseVirtualDeviceBackingInfo, tpm bool) types.VirtualMachineConfigSpec {
	fw := types.GuestOsDescriptorFirmwareTypeBios
	if p.efi {
		fw = types.GuestOsDescriptorFirmwareTypeEfi
	}
	spec := types.VirtualMachineConfigSpec{
		Name:              p.name,
		GuestId:           p.guestID,
		NumCPUs:           p.sockets * p.cores,
		NumCoresPerSocket: types.NewInt32(p.cores),
		MemoryMB:          p.memoryMB,
		Firmware:          string(fw),
		Files:             &types.VirtualMachineFileInfo{VmPathName: vmxPath.String()},
	}
	if p.efi {
		spec.BootOptions = &types.VirtualMachineBootOptions{EfiSecureBootEnabled: types.NewBool(p.secureBoot)}
	}
	add := func(d types.BaseVirtualDevice) {
		spec.DeviceChange = append(spec.DeviceChange, &types.VirtualDeviceConfigSpec{
			Operation: types.VirtualDeviceConfigSpecOperationAdd, Device: d})
	}
	buses := int32(0)
	for _, d := range p.disks {
		buses = max(buses, d.bus+1)
	}
	for b := int32(0); b < buses; b++ {
		sc := types.VirtualSCSIController{
			VirtualController: types.VirtualController{VirtualDevice: types.VirtualDevice{Key: -100 - b}, BusNumber: b},
			SharedBus:         types.VirtualSCSISharingNoSharing,
		}
		if p.pvscsi {
			add(&types.ParaVirtualSCSIController{VirtualSCSIController: sc})
		} else {
			add(&types.VirtualLsiLogicSASController{VirtualSCSIController: sc})
		}
	}
	for i, d := range p.disks {
		unit := d.unit
		add(&types.VirtualDisk{VirtualDevice: types.VirtualDevice{
			Key: -200 - int32(i), ControllerKey: -100 - d.bus, UnitNumber: &unit, // #nosec G115 -- at most 60 disks
			Backing: &types.VirtualDiskFlatVer2BackingInfo{
				VirtualDeviceFileBackingInfo: types.VirtualDeviceFileBackingInfo{FileName: vmxPath.join(files[i]).String()},
				DiskMode:                     string(types.VirtualDiskModePersistent),
				ThinProvisioned:              types.NewBool(true),
			}}})
	}
	for i, mac := range p.macs {
		card := types.VirtualEthernetCard{
			VirtualDevice: types.VirtualDevice{Key: -300 - int32(i), Backing: backing, // #nosec G115 -- at most 10 adapters
				Connectable: &types.VirtualDeviceConnectInfo{StartConnected: true, AllowGuestControl: true, Connected: true}},
			AddressType: string(types.VirtualEthernetCardMacTypeGenerated),
		}
		if mac != "" {
			card.AddressType, card.MacAddress = string(types.VirtualEthernetCardMacTypeManual), mac
		}
		if p.vmxnet3 {
			add(&types.VirtualVmxnet3{VirtualVmxnet: types.VirtualVmxnet{VirtualEthernetCard: card}})
		} else {
			add(&types.VirtualE1000e{VirtualEthernetCard: card})
		}
	}
	if tpm {
		add(&types.VirtualTPM{VirtualDevice: types.VirtualDevice{Key: -400}})
	}
	return spec
}

// setSpecBootOrder makes the VM boot from its disks in the Spec's order.
func (c *Client) setSpecBootOrder(ctx context.Context, ref types.ManagedObjectReference, vmxPath dsPath, files []string) error {
	vm := object.NewVirtualMachine(c.vim, ref)
	devs, err := vm.Device(ctx)
	if err != nil {
		return err
	}
	keys := map[string]int32{}
	for _, d := range devs.SelectByType((*types.VirtualDisk)(nil)) {
		if b, ok := d.GetVirtualDevice().Backing.(types.BaseVirtualDeviceFileBackingInfo); ok {
			keys[b.GetVirtualDeviceFileBackingInfo().FileName] = d.GetVirtualDevice().Key
		}
	}
	var order []types.BaseVirtualMachineBootOptionsBootableDevice
	for _, f := range files {
		k, ok := keys[vmxPath.join(f).String()]
		if !ok {
			return fmt.Errorf("disk %s is not attached", f)
		}
		order = append(order, &types.VirtualMachineBootOptionsBootableDiskDevice{DeviceKey: k})
	}
	var m mo.VirtualMachine
	if err := vm.Properties(ctx, ref, []string{"config.bootOptions"}, &m); err != nil {
		return err
	}
	bo := types.VirtualMachineBootOptions{}
	if m.Config != nil && m.Config.BootOptions != nil {
		bo = *m.Config.BootOptions
	}
	bo.BootOrder = order
	t, err := vm.Reconfigure(ctx, types.VirtualMachineConfigSpec{BootOptions: &bo})
	return c.wait(ctx, t, err)
}

// specVMX is the .vmx file of the new VM on a host changed over SSH (free
// license, whose API cannot create VMs).
func specVMX(p *specPlan, network string, files []string, version string) *vmx {
	v := &vmx{vals: map[string]string{}}
	v.Set(".encoding", "UTF-8")
	v.Set("config.version", "8")
	v.Set("virtualHW.version", strconv.Itoa(hwVersion(version)))
	v.Set("displayName", p.name)
	v.Set("guestOS", p.guestVMX)
	v.Set("numvcpus", strconv.Itoa(int(p.sockets*p.cores)))
	v.Set("cpuid.coresPerSocket", strconv.Itoa(int(p.cores)))
	v.Set("memSize", strconv.FormatInt(p.memoryMB, 10))
	if p.efi {
		v.Set("firmware", "efi")
		if p.secureBoot {
			v.Set("uefi.secureBoot.enabled", "TRUE")
		}
	} else {
		v.Set("firmware", "bios")
	}
	v.Set("nvram", p.name+".nvram")
	// PCI Express root ports for the PCIe devices (e1000e, vmxnet3, PVSCSI).
	v.Set("pciBridge0.present", "TRUE")
	for _, b := range []string{"4", "5", "6", "7"} {
		v.Set("pciBridge"+b+".present", "TRUE")
		v.Set("pciBridge"+b+".virtualDev", "pcieRootPort")
		v.Set("pciBridge"+b+".functions", "8")
	}
	ctrl := "lsisas1068"
	if p.pvscsi {
		ctrl = "pvscsi"
	}
	buses := int32(0)
	for _, d := range p.disks {
		buses = max(buses, d.bus+1)
	}
	for b := int32(0); b < buses; b++ {
		v.Set(fmt.Sprintf("scsi%d.present", b), "TRUE")
		v.Set(fmt.Sprintf("scsi%d.virtualDev", b), ctrl)
	}
	var order []string
	for i, d := range p.disks {
		k := d.key()
		v.Set(k+".present", "TRUE")
		v.Set(k+".deviceType", "scsi-hardDisk")
		v.Set(k+".fileName", files[i])
		order = append(order, k)
	}
	v.Set("bios.bootOrder", "hdd")
	v.Set("bios.hddOrder", strings.Join(order, ","))
	nic := "e1000e"
	if p.vmxnet3 {
		nic = "vmxnet3"
	}
	for i, mac := range p.macs {
		e := fmt.Sprintf("ethernet%d", i)
		v.Set(e+".present", "TRUE")
		v.Set(e+".virtualDev", nic)
		v.Set(e+".networkName", network)
		v.Set(e+".startConnected", "TRUE")
		if mac != "" {
			v.Set(e+".addressType", "static")
			v.Set(e+".address", mac)
		} else {
			v.Set(e+".addressType", "generated")
		}
	}
	return v
}

// hwVersion is the virtual hardware version for a new VM on an ESXi
// version: the newest the version runs (14 from ESXi 6.7: UEFI Secure Boot).
func hwVersion(esxi string) int {
	major, rest, _ := strings.Cut(esxi, ".")
	minor, _, _ := strings.Cut(rest, ".")
	ma, _ := strconv.Atoi(major)
	mi, _ := strconv.Atoi(minor)
	switch {
	case ma >= 8:
		return 20
	case ma == 7:
		return 17
	case ma == 6 && mi <= 5:
		return 13
	}
	return 14
}
