//go:build !linux

package tape

// totalMemory is not known here (tape drives are used on Linux only).
func totalMemory() int64 { return 0 }
