package netcfg

import "io/fs"

// ownedByRoot: there is no appliance on Windows.
func ownedByRoot(fs.FileInfo) bool { return false }
