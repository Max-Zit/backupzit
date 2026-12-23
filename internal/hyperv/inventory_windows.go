package hyperv

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// invVM is what the inventory needs to know about a VM. The full
// description (psVMInfo) reads network adapters, firmware and TPM of every
// VM with a cmdlet each: on a host with 55 VMs that took two minutes, the
// inventory ran out of time and the host never showed up in the console
// (#197).
type invVM struct {
	ID        string   `json:"id"`
	Name      string   `json:"name"`
	State     string   `json:"state"`
	Memory    uint64   `json:"memory"`
	Clustered bool     `json:"clustered"`
	Disks     []string `json:"disks"`
	size      uint64
}

// psInventory lists the VMs with the paths of their disks: one call for the
// VMs and one for the disks of all of them. A VM whose disks cannot be read
// (deleted meanwhile) stays in the list without them.
const psInventory = `$vms = @(Get-VM); $d = @{}; if ($vms.Count -gt 0) { Get-VMHardDiskDrive -VM $vms -ErrorAction SilentlyContinue | ForEach-Object { $k = "$($_.VMId)"; if (-not $d.ContainsKey($k)) { $d[$k] = @() }; if ($_.Path) { $d[$k] += "$($_.Path)" } } }; ` +
	`ConvertTo-Json -Depth 4 -Compress -InputObject @($vms | ForEach-Object { [pscustomobject]@{ id=$_.Id.Guid; name=$_.Name; state="$($_.State)"; memory=$_.MemoryStartup; clustered=[bool]$_.IsClustered; disks=@($d["$($_.Id)"] | Where-Object { $_ }) } })`

func inventoryVMs(ctx context.Context) ([]invVM, error) {
	out, err := ps(ctx, psInventory)
	if err != nil {
		return nil, fmt.Errorf("list the VMs: %w", err)
	}
	var vms []invVM
	if s := strings.TrimSpace(string(out)); s != "" {
		if err := json.Unmarshal([]byte(s), &vms); err != nil {
			return nil, fmt.Errorf("parse VM list: %w", err)
		}
	}
	addDiskSizes(ctx, vms)
	return vms, nil
}

// addDiskSizes sums the virtual sizes of each VM's disks. The Virtual Disk
// API answers at once, also for the disks of running VMs; only what it
// cannot open is asked from PowerShell, in one call. The size is for display
// only: a disk that neither knows counts as 0, and the list is sent anyway.
func addDiskSizes(ctx context.Context, vms []invVM) {
	sizes := map[string]uint64{}
	var ask []string
	for _, vm := range vms {
		for _, p := range vm.Disks {
			k := strings.ToLower(p)
			if _, ok := sizes[k]; ok {
				continue
			}
			n, err := diskFileSize(p)
			sizes[k] = n
			if err != nil && isDiskFile(p) {
				ask = append(ask, p)
			}
		}
	}
	for p, n := range psDiskSizes(ctx, ask) {
		sizes[strings.ToLower(p)] = n
	}
	for i := range vms {
		for _, p := range vms[i].Disks {
			vms[i].size += sizes[strings.ToLower(p)]
		}
	}
}

// isDiskFile tells a virtual disk file from a physical disk passed through
// to a VM ("Disk 2 …"), which has no file to ask about.
func isDiskFile(p string) bool {
	p = strings.ToLower(p)
	for _, ext := range []string{".vhd", ".vhdx", ".avhd", ".avhdx", ".vhds"} {
		if strings.HasSuffix(p, ext) {
			return true
		}
	}
	return false
}

func psDiskSizes(ctx context.Context, paths []string) map[string]uint64 {
	if len(paths) == 0 {
		return nil
	}
	q := make([]string, len(paths))
	for i, p := range paths {
		q[i] = psq(p)
	}
	out, err := ps(ctx, `ConvertTo-Json -Compress -InputObject @(@(`+strings.Join(q, ",")+`) | ForEach-Object { $p = $_; try { [pscustomobject]@{ path=$p; size=[uint64](Get-VHD -Path $p).Size } } catch { } })`)
	if err != nil {
		return nil
	}
	var list []struct {
		Path string `json:"path"`
		Size uint64 `json:"size"`
	}
	if json.Unmarshal([]byte(strings.TrimSpace(string(out))), &list) != nil {
		return nil
	}
	m := map[string]uint64{}
	for _, d := range list {
		m[d.Path] = d.Size
	}
	return m
}

// diskFileSize reads the virtual size of a VHD/VHDX file without attaching
// it (OPEN_VIRTUAL_DISK_PARAMETERS version 2 with GetInfoOnly).
var diskFileSize = func(file string) (uint64, error) {
	if !isDiskFile(file) {
		return 0, fmt.Errorf("%s is not a virtual disk file", file)
	}
	if err := procOpenVirtualDisk.Find(); err != nil {
		return 0, err
	}
	p, err := windows.UTF16PtrFromString(file)
	if err != nil {
		return 0, err
	}
	st := virtualStorageType{}
	params := make([]byte, 28)
	binary.LittleEndian.PutUint32(params[0:], 2)
	binary.LittleEndian.PutUint32(params[4:], 1) // GetInfoOnly
	binary.LittleEndian.PutUint32(params[8:], 1) // ReadOnly
	var h windows.Handle
	r, _, _ := procOpenVirtualDisk.Call(uintptr(unsafe.Pointer(&st)), uintptr(unsafe.Pointer(p)), virtualDiskAccessNone, 0, // #nosec G103 -- structure passed to the Virtual Disk API
		uintptr(unsafe.Pointer(&params[0])), uintptr(unsafe.Pointer(&h))) // #nosec G103 -- structure passed to the Virtual Disk API
	if err := callErr(r); err != nil {
		return 0, err
	}
	defer func() { _ = windows.CloseHandle(h) }()
	return virtualSize(h)
}

// virtualSize is GET_VIRTUAL_DISK_INFO with version SIZE: VirtualSize is at
// offset 8.
func virtualSize(h windows.Handle) (uint64, error) {
	info := make([]byte, 32)
	binary.LittleEndian.PutUint32(info[0:], getVirtualDiskInfoSize)
	isz := uint32(len(info))                                                                                                // #nosec G115 -- length of a small buffer for a Windows API call
	r, _, _ := procGetVirtualDiskInfo.Call(uintptr(h), uintptr(unsafe.Pointer(&isz)), uintptr(unsafe.Pointer(&info[0])), 0) // #nosec G103 -- structure passed to the Virtual Disk API
	if err := callErr(r); err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint64(info[8:]), nil
}
