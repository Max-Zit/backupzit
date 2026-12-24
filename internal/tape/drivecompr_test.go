package tape

import "testing"

// #124: the drive compresses data that are not encrypted, and only those.
func TestDriveCompression(t *testing.T) {
	d := NewFakeDrive(nil)
	if driveCompression(d, "key") || d.Compression {
		t.Fatal("compression of the drive turned on for encrypted data")
	}
	if !driveCompression(d, "") || !d.Compression {
		t.Fatal("compression of the drive not turned on")
	}
	d = NewFakeDrive(nil)
	d.NoCompression = true
	if driveCompression(d, "") {
		t.Fatal("a drive without compression counted as compressing")
	}
}
