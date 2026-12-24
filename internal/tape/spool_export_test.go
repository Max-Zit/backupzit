package tape

// SetSpoolSizes sets the spool's burst start and limit for a test and
// returns a function that restores them.
func SetSpoolSizes(start, max int64) func() {
	s, m := spoolStart, spoolMax
	spoolStart, spoolMax = start, max
	return func() { spoolStart, spoolMax = s, m }
}

// UseSmallBuffer makes buffer folders below /tmp usable with chunks of a
// few KiB and returns a function that restores the limits.
func UseSmallBuffer(segment int64) func() {
	g, m, c := segmentSize, bufferMargin, checkBufferDir
	segmentSize, bufferMargin, checkBufferDir = segment, 0, func(string) error { return nil }
	return func() { segmentSize, bufferMargin, checkBufferDir = g, m, c }
}
