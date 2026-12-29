//go:build !windows

package recovery

import (
	"os"
	"path/filepath"
	"strings"
)

// BootMediumPaths returns nothing outside Windows: only the Windows
// recovery environment restores from a medium with a drive of its own.
func BootMediumPaths() []string { return nil }

// liveMedium is where the Linux recovery system mounts its own medium.
const liveMedium = "/run/live/medium"

// OnBootMedium reports whether path is on the medium the Linux recovery
// system was started from, and that medium is a CD or a USB device. The
// system looks for its medium on every disk, so a folder on a built-in disk
// may be taken for it: settings from there are not used without a question.
func OnBootMedium(path string) bool {
	if !strings.HasPrefix(filepath.Clean(path), liveMedium+"/") {
		return false
	}
	b, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return false
	}
	dev := mountDevice(string(b), liveMedium)
	if dev == "" {
		return false
	}
	return removableDevice("/sys", dev)
}

// mountDevice returns the device number ("8:1") of what is mounted at dir,
// the last mount when there are several.
func mountDevice(mountinfo, dir string) string {
	dev := ""
	for _, l := range strings.Split(mountinfo, "\n") {
		if f := strings.Fields(l); len(f) > 4 && f[4] == dir {
			dev = f[2]
		}
	}
	return dev
}

// removableDevice reports whether block device dev ("8:1", a disk or a
// partition of it) is a CD, a stick or a disk on USB.
func removableDevice(sys, dev string) bool {
	p, err := filepath.EvalSymlinks(filepath.Join(sys, "dev", "block", dev))
	if err != nil {
		return false
	}
	for _, part := range strings.Split(filepath.ToSlash(p), "/") {
		if strings.HasPrefix(part, "usb") {
			return true
		}
	}
	for _, d := range []string{p, filepath.Dir(p)} { // the disk, or the disk of the partition
		if b, err := os.ReadFile(filepath.Join(d, "removable")); err == nil { // #nosec G304 G703 -- below /sys, from a device number of the kernel
			return strings.TrimSpace(string(b)) == "1"
		}
	}
	return false
}
