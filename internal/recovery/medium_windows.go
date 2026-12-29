package recovery

import (
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// bootDrive is the drive Windows PE was started from, as Windows PE itself
// found it, or "" (a normal Windows, a network start, an unknown source).
func bootDrive() string { return driveRoot(bootInfo("PEBootRamdiskSourceDrive")) }

// bootInfo is a value Windows PE writes about its own start ("" without it).
func bootInfo(name string) string {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Control`, registry.QUERY_VALUE)
	if err != nil {
		return ""
	}
	defer func() { _ = k.Close() }()
	v, _, err := k.GetStringValue(name)
	if err != nil {
		return ""
	}
	return v
}

func driveType(root string) uint32 {
	p, err := windows.UTF16PtrFromString(root)
	if err != nil {
		return windows.DRIVE_UNKNOWN
	}
	return windows.GetDriveType(p)
}

// BootMediumPaths returns the roots of the medium Windows PE was started
// from, which must never become a restore target. The recovery program
// itself runs from the RAM disk X: and belongs to no disk, so its own path
// protects nothing.
func BootMediumPaths() []string {
	return mediumDrives(bootDrive(), strings.EqualFold(bootInfo("PEBootType"), "Remote"), DriveRoots(), func(root string) bool {
		for _, f := range []string{`sources\boot.wim`, `backupzit\recovery.json`} {
			if _, err := os.Stat(filepath.Join(root, f)); err == nil {
				return true
			}
		}
		return false
	}, func(root string) bool { return driveType(root) == windows.DRIVE_FIXED })
}

// OnBootMedium reports whether path is on the medium this computer was
// started from: the drive Windows PE names, or a CD. Only settings from
// there are used without a question; every user of the computer can put a
// file on its disks.
func OnBootMedium(path string) bool {
	root := driveRoot(path)
	return root != "" && (root == bootDrive() || driveType(root) == windows.DRIVE_CDROM)
}
