package vmware

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/ovf"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/soap"
	"github.com/vmware/govmomi/vim25/types"

	"github.com/max-zit/backupzit/internal/repo"
)

// importOVF describes a VM with one disk; ImportVApp creates it with the
// disk thin, and the disk is then detached and moved to its place (#192).
// The VM is never started.
func importOVF(name string, fileSize, capacity int64, adapter string) string {
	controller := `<rasd:ResourceSubType>lsilogic</rasd:ResourceSubType>
        <rasd:ResourceType>6</rasd:ResourceType>`
	if adapter == "ide" {
		controller = `<rasd:ResourceType>5</rasd:ResourceType>`
	}
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<Envelope xmlns="http://schemas.dmtf.org/ovf/envelope/1" xmlns:ovf="http://schemas.dmtf.org/ovf/envelope/1"
  xmlns:rasd="http://schemas.dmtf.org/wbem/wscim/1/cim-schema/2/CIM_ResourceAllocationSettingData"
  xmlns:vssd="http://schemas.dmtf.org/wbem/wscim/1/cim-schema/2/CIM_VirtualSystemSettingData">
  <References>
    <File ovf:href="%[1]s.vmdk" ovf:id="file1" ovf:size="%[2]d"/>
  </References>
  <DiskSection>
    <Info>Restored disk</Info>
    <Disk ovf:capacity="%[3]d" ovf:capacityAllocationUnits="byte" ovf:diskId="disk1" ovf:fileRef="file1"
      ovf:format="http://www.vmware.com/interfaces/specifications/vmdk.html#streamOptimized"/>
  </DiskSection>
  <VirtualSystem ovf:id="%[1]s">
    <Info>Temporary VM of a BackupZit restore</Info>
    <Name>%[1]s</Name>
    <OperatingSystemSection ovf:id="1">
      <Info>Other</Info>
    </OperatingSystemSection>
    <VirtualHardwareSection>
      <Info>Hardware</Info>
      <System>
        <vssd:ElementName>Virtual Hardware Family</vssd:ElementName>
        <vssd:InstanceID>0</vssd:InstanceID>
        <vssd:VirtualSystemIdentifier>%[1]s</vssd:VirtualSystemIdentifier>
        <vssd:VirtualSystemType>vmx-10</vssd:VirtualSystemType>
      </System>
      <Item>
        <rasd:AllocationUnits>hertz * 10^6</rasd:AllocationUnits>
        <rasd:ElementName>1 CPU</rasd:ElementName>
        <rasd:InstanceID>1</rasd:InstanceID>
        <rasd:ResourceType>3</rasd:ResourceType>
        <rasd:VirtualQuantity>1</rasd:VirtualQuantity>
      </Item>
      <Item>
        <rasd:AllocationUnits>byte * 2^20</rasd:AllocationUnits>
        <rasd:ElementName>Memory</rasd:ElementName>
        <rasd:InstanceID>2</rasd:InstanceID>
        <rasd:ResourceType>4</rasd:ResourceType>
        <rasd:VirtualQuantity>32</rasd:VirtualQuantity>
      </Item>
      <Item>
        <rasd:Address>0</rasd:Address>
        <rasd:ElementName>Controller</rasd:ElementName>
        <rasd:InstanceID>3</rasd:InstanceID>
        %[4]s
      </Item>
      <Item>
        <rasd:AddressOnParent>0</rasd:AddressOnParent>
        <rasd:ElementName>Disk</rasd:ElementName>
        <rasd:HostResource>ovf:/disk/disk1</rasd:HostResource>
        <rasd:InstanceID>4</rasd:InstanceID>
        <rasd:Parent>3</rasd:Parent>
        <rasd:ResourceType>17</rasd:ResourceType>
      </Item>
    </VirtualHardwareSection>
  </VirtualSystem>
</Envelope>
`, name, fileSize, capacity, controller)
}

// hostForDatastore is a connected host that mounts datastore ds, with its
// resource pool.
func (c *Client) hostForDatastore(ctx context.Context, ds *object.Datastore) (*object.HostSystem, *object.ResourcePool, error) {
	var m mo.Datastore
	if err := ds.Properties(ctx, ds.Reference(), []string{"host"}, &m); err != nil {
		return nil, nil, err
	}
	mounted := map[string]bool{}
	for _, hm := range m.Host {
		if hm.MountInfo.Accessible == nil || *hm.MountInfo.Accessible {
			mounted[hm.Key.Value] = true
		}
	}
	hs, err := c.Hosts(ctx)
	if err != nil {
		return nil, nil, err
	}
	for _, x := range hs {
		if !x.Connected || !mounted[x.Ref.Value] {
			continue
		}
		h := object.NewHostSystem(c.vim, x.Ref)
		// A host in maintenance mode takes no new VM, not even the
		// temporary one.
		var hm mo.HostSystem
		if err := h.Properties(ctx, x.Ref, []string{"runtime.inMaintenanceMode"}, &hm); err == nil && hm.Runtime.InMaintenanceMode {
			continue
		}
		p, err := h.ResourcePool(ctx)
		return h, p, err
	}
	return nil, nil, fmt.Errorf("no connected ESXi host has datastore %s", ds.Name())
}

// importDisk creates the disk p of the image through vCenter as a thin
// disk: a temporary VM is imported with the disk (a streamOptimized VMDK
// made from the image while it is uploaded), the disk is detached and
// moved to p, and the temporary VM is deleted.
func (c *Client) importDisk(ctx context.Context, r *repo.Repository, img *repo.DiskImage, p dsPath, adapter string, progress func(uint64)) (err error) {
	ids, grains, err := sparseImage(ctx, r, img)
	if err != nil {
		return err
	}
	l, err := newStreamLayout(img.Size, grains, adapter)
	if err != nil {
		return err
	}
	if progress == nil {
		progress = func(uint64) {}
	}
	ds, err := c.find.Datastore(ctx, p.DS)
	if err != nil {
		return err
	}
	host, pool, err := c.hostForDatastore(ctx, ds)
	if err != nil {
		return err
	}
	folders, err := c.dc.Folders(ctx)
	if err != nil {
		return err
	}
	rnd := make([]byte, 4)
	_, _ = rand.Read(rnd)
	name := "bzrestore-" + time.Now().Format("20060102-150405") + "-" + hex.EncodeToString(rnd)
	desc := importOVF(name, l.Size(), int64(l.capacity*512), adapter) // #nosec G115 -- limited by maxSparseCapacity
	spec, err := ovf.NewManager(c.vim).CreateImportSpec(ctx, desc, pool, ds, &types.OvfCreateImportSpecParams{
		DiskProvisioning: string(types.VirtualDiskTypeThin),
		EntityName:       name,
	})
	if err != nil {
		return fmt.Errorf("import spec: %w", err)
	}
	if len(spec.Error) > 0 {
		return fmt.Errorf("import spec: %s", spec.Error[0].LocalizedMessage)
	}
	vmSpec, ok := spec.ImportSpec.(*types.VirtualMachineImportSpec)
	if !ok {
		return errors.New("import spec: not a VM")
	}
	// The temporary VM and its disk get their own folder.
	vmSpec.ConfigSpec.Files = &types.VirtualMachineFileInfo{VmPathName: dsPath{DS: p.DS, Path: name + "/" + name + ".vmx"}.String()}
	if len(spec.FileItem) != 1 {
		return fmt.Errorf("import spec: %d files instead of one disk", len(spec.FileItem))
	}
	lease, err := pool.ImportVApp(ctx, spec.ImportSpec, folders.VmFolder, host)
	if err != nil {
		return fmt.Errorf("import: %w", err)
	}
	info, err := lease.Wait(ctx, spec.FileItem)
	if err == nil && len(info.Items) != 1 {
		err = fmt.Errorf("the import lease has %d files instead of one disk", len(info.Items))
	}
	if err != nil {
		bg, cancel := context.WithTimeout(context.Background(), time.Minute)
		_ = lease.Abort(bg, nil)
		cancel()
		return fmt.Errorf("import: %w", err)
	}
	vm := object.NewVirtualMachine(c.vim, info.Entity)
	done := false
	defer func() {
		// The temporary VM goes, whatever happened; on failure with the
		// disk in its folder.
		bg, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		if !done {
			_ = lease.Abort(bg, nil)
		}
		if t, derr := vm.Destroy(bg); derr == nil {
			_ = t.Wait(bg)
		}
		_ = c.removeDir(bg, p.DS, name)
	}()
	pr, pw := io.Pipe()
	go func() {
		pw.CloseWithError(l.writeStream(pw, imageGrains(ctx, r, &img.Partitions[0], ids, progress)))
	}()
	u := lease.StartUpdater(ctx, info)
	err = lease.Upload(ctx, info.Items[0], pr, soap.Upload{ContentLength: l.Size()})
	u.Done()
	_ = pr.CloseWithError(errors.New("upload ended"))
	if err != nil {
		return fmt.Errorf("upload: %w", err)
	}
	if err := lease.Complete(ctx); err != nil {
		return fmt.Errorf("import: %w", err)
	}
	done = true
	devs, err := vm.Device(ctx)
	if err != nil {
		return err
	}
	disks := devs.SelectByType((*types.VirtualDisk)(nil))
	if len(disks) != 1 {
		return fmt.Errorf("the imported VM has %d disks", len(disks))
	}
	b, ok := disks[0].(*types.VirtualDisk).Backing.(types.BaseVirtualDeviceFileBackingInfo)
	if !ok {
		return errors.New("the imported disk has no file")
	}
	file := b.GetVirtualDeviceFileBackingInfo().FileName
	if err := vm.RemoveDevice(ctx, true, disks...); err != nil {
		return fmt.Errorf("detach the imported disk: %w", err)
	}
	src, err := parseDSPath(file)
	if err != nil {
		return err
	}
	if !strings.EqualFold(src.DS, p.DS) {
		return fmt.Errorf("the disk was imported to %s, not datastore %s", file, p.DS)
	}
	if err := c.moveDisk(ctx, src, p); err != nil {
		return fmt.Errorf("move the imported disk: %w", err)
	}
	return nil
}
