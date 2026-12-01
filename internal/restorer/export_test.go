package restorer

// SetMaxRunChunks sets maxRunChunks until the returned function is called.
func SetMaxRunChunks(n int) (restore func()) {
	old := maxRunChunks
	maxRunChunks = n
	return func() { maxRunChunks = old }
}
