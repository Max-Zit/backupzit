package agent

import (
	"unsafe"

	"github.com/max-zit/backupzit/internal/api"
	"golang.org/x/sys/windows"
)

var procGlobalMemoryStatusEx = windows.NewLazySystemDLL("kernel32.dll").NewProc("GlobalMemoryStatusEx")

// memoryStatusEx is MEMORYSTATUSEX.
type memoryStatusEx struct {
	Length               uint32
	MemoryLoad           uint32
	TotalPhys            uint64
	AvailPhys            uint64
	TotalPageFile        uint64
	AvailPageFile        uint64
	TotalVirtual         uint64
	AvailVirtual         uint64
	AvailExtendedVirtual uint64
}

// collectResources reports the fixed and removable drives (not network
// shares, CD drives or empty card readers) and the memory.
func collectResources() *api.AgentResources {
	r := &api.AgentResources{}
	if mask, err := windows.GetLogicalDrives(); err == nil {
		for i := 0; i < 26; i++ {
			if mask&(1<<uint(i)) == 0 {
				continue
			}
			root := string(rune('A'+i)) + `:\`
			p, _ := windows.UTF16PtrFromString(root)
			switch windows.GetDriveType(p) {
			case windows.DRIVE_FIXED, windows.DRIVE_REMOVABLE:
			default:
				continue
			}
			var free, total, totalFree uint64
			if windows.GetDiskFreeSpaceEx(p, &free, &total, &totalFree) != nil || total == 0 {
				continue
			}
			r.Disks = append(r.Disks, api.DiskSpace{Mount: root, Total: total, Free: free})
		}
	}
	m := memoryStatusEx{Length: uint32(unsafe.Sizeof(memoryStatusEx{}))}                 // #nosec G103 G115 -- size of a small structure
	if ok, _, _ := procGlobalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&m))); ok != 0 { // #nosec G103 -- structure passed to the Windows API
		r.MemTotal, r.MemAvailable = m.TotalPhys, m.AvailPhys
	}
	return r
}
