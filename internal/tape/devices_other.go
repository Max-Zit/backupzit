//go:build !linux

package tape

// OpenDrive opens a tape drive: Linux only.
func OpenDrive(path string) (Drive, error) { return nil, ErrNeedsLinux }

// OpenChanger opens a SCSI medium changer: Linux only.
func OpenChanger(path string) (Changer, error) { return nil, ErrNeedsLinux }
