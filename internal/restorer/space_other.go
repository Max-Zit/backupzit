//go:build !linux && !windows

package restorer

// compressingFS: elsewhere (APFS) files take their size.
func compressingFS(string) bool { return false }
