//go:build !windows

package imaging

import (
	"context"
	"errors"
	"time"

	"github.com/max-zit/backupzit/internal/repo"
)

// ErrUnsupported is returned on platforms without image support yet.
var ErrUnsupported = errors.New("disk imaging is currently only supported on Windows")

// ListDisks returns all physical disks.
func ListDisks() ([]Disk, error) { return nil, ErrUnsupported }

// BackupOptions configure an image backup.
type BackupOptions struct {
	Disk       int
	Key        *JobDisk
	Partitions []int
	Exclude    []DiskKey
	Notes      func(string)
	VSS        bool
	VSSTimeout time.Duration
	Hostname   string
	Version    string
	Tags       []string
	Foreign    func(*repo.Snapshot) bool
	Progress   func(done, total uint64)
}

// Backup is not supported on this platform yet.
func Backup(context.Context, *repo.Repository, BackupOptions) (*repo.Snapshot, error) {
	return nil, ErrUnsupported
}

// Restore is not supported on this platform yet.
func Restore(context.Context, *repo.Repository, *repo.Snapshot, RestoreOptions) (*RestoreStats, error) {
	return nil, ErrUnsupported
}

// DetectFirmware is Windows only; elsewhere the firmware is unknown.
func DetectFirmware() Firmware { return Firmware{} }

// PrepareForNewHardware is Windows only.
func PrepareForNewHardware(context.Context, DiskRef, []string, func(string)) (*HardwareReport, error) {
	return nil, ErrUnsupported
}

// RecoveryDriverDirs is Windows only.
func RecoveryDriverDirs() []string { return nil }

// FinishLayout is Windows only.
func FinishLayout(context.Context, DiskRef, *RestoreStats, func(string)) []string { return nil }

// RebuildBoot is Windows only.
func RebuildBoot(context.Context, DiskRef, uint64, func(string)) (*BootReport, error) {
	return nil, ErrUnsupported
}

// FindWindowsInstalls is Windows only.
func FindWindowsInstalls(context.Context) ([]WindowsInstall, error) { return nil, ErrUnsupported }

// RepairBoot is Windows only.
func RepairBoot(context.Context, WindowsInstall, BootRepairOptions, func(string)) (*BootReport, error) {
	return nil, ErrUnsupported
}

// LoadDrivers is Windows only.
func LoadDrivers(context.Context, string, func(string)) (*LoadDriversResult, error) {
	return nil, ErrUnsupported
}

// ProblemDevices is Windows only.
func ProblemDevices(context.Context) ([]ProblemDevice, error) { return nil, ErrUnsupported }

// AddDriversToWindows is Windows only.
func AddDriversToWindows(context.Context, WindowsInstall, string) (int, error) {
	return 0, ErrUnsupported
}

// RestorePartition is Windows only.
func RestorePartition(context.Context, *repo.Repository, *repo.Snapshot, PartitionRestoreOptions) (*RestoreStats, error) {
	return nil, ErrUnsupported
}

// LockedBitLockerVolumes is Windows only.
func LockedBitLockerVolumes() ([]LockedVolume, error) { return nil, ErrUnsupported }

// UnlockBitLocker is Windows only.
func UnlockBitLocker(context.Context, LockedVolume, string) (string, error) {
	return "", ErrUnsupported
}
