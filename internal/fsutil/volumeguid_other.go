//go:build !windows

package fsutil

// VolumeGUID is only for Windows.
func VolumeGUID(string) string { return "" }
