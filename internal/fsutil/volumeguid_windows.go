package fsutil

import "golang.org/x/sys/windows"

// VolumeGUID is the \\?\Volume{…}\ name of the volume with the drive letter
// drive ("D:"), "" when it has none (a network drive).
func VolumeGUID(drive string) string {
	root, err := windows.UTF16PtrFromString(drive + `\`)
	if err != nil {
		return ""
	}
	var buf [64]uint16
	if err := windows.GetVolumeNameForVolumeMountPoint(root, &buf[0], uint32(len(buf))); err != nil {
		return ""
	}
	return windows.UTF16ToString(buf[:])
}
