//go:build !linux

package tape

// OpenDrive opens a tape drive: Linux only.
func OpenDrive(path string) (Drive, error) { return nil, ErrNeedsLinux }

// OpenChanger opens a SCSI medium changer: Linux only.
func OpenChanger(path string) (Changer, error) { return nil, ErrNeedsLinux }

// DeviceKey names the device behind a drive or changer path: the path
// itself outside Linux.
func DeviceKey(path string) string { return path }
