//go:build !linux

package tape

const noFollow = 0

// CheckMirrorRoot checks the tape folder: tape drives are used on Linux
// only.
func CheckMirrorRoot(string) error { return nil }
