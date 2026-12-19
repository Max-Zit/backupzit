//go:build !linux && !darwin && !freebsd

package archiver

import "io/fs"

// changeTime: not recorded on Windows (the change time needs a handle per
// file, too slow on millions of files; VSS jobs read a fixed snapshot) and
// on other systems. Files are compared by size and modification time.
func changeTime(fs.FileInfo) int64 { return 0 }
