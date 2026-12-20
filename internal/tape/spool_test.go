package tape_test

import (
	"testing"

	"github.com/max-zit/backupzit/internal/tape"
)

// With a small spool the packs go to tape in many bursts while the copy
// goes on, also across a tape change (#124): the copy and the restore from
// it work as with a spool that only empties at the end.
func TestTapeSetCopySpoolBursts(t *testing.T) {
	defer tape.SetSpoolSizes(300<<10, 900<<10)()
	TestTapeSetCopyAndRestore(t)
}
