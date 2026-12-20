package tape

// SetSpoolSizes sets the spool's burst start and limit for a test and
// returns a function that restores them.
func SetSpoolSizes(start, max int64) func() {
	s, m := spoolStart, spoolMax
	spoolStart, spoolMax = start, max
	return func() { spoolStart, spoolMax = s, m }
}
