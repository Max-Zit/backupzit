package restorer

// SetMaxRunChunks sets maxRunChunks until the returned function is called.
func SetMaxRunChunks(n int) (restore func()) {
	old := maxRunChunks
	maxRunChunks = n
	return func() { maxRunChunks = old }
}

// SetCheckWinNames turns the check of Windows names on or off until the
// returned function is called.
func SetCheckWinNames(on bool) (restore func()) {
	old := checkWinNames
	checkWinNames = on
	return func() { checkWinNames = old }
}
