//go:build !linux

package hardened

// lockLog: the repository server runs on Linux only.
func (s *Store) lockLog() (unlock func()) { return func() {} }
