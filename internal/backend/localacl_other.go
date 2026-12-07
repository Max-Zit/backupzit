//go:build !windows

package backend

// protectNewFolder: folders are created with mode 0700 (root's own).
func protectNewFolder(string) error { return nil }

// openToAllUsers: the access of Unix folders is not checked here.
func openToAllUsers(string) bool { return false }
