package tape_test

import (
	"os"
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

// The same with the packs in a buffer folder on disk, in chunks smaller and
// larger than a segment file; nothing is left in the folder.
func TestTapeSetCopyBufferFolder(t *testing.T) {
	defer tape.SetSpoolSizes(100<<10, 200<<10)()
	for _, segment := range []int64{64 << 10, 4 << 20} {
		func() {
			defer tape.UseSmallBuffer(segment)()
			dir := t.TempDir()
			chunks := 0
			testBuffer = tape.BufferOptions{Dir: dir, Chunk: 700 << 10, Log: func(string, ...any) { chunks++ }}
			defer func() { testBuffer = tape.BufferOptions{} }()
			TestTapeSetCopyAndRestore(t)
			if chunks == 0 {
				t.Error("nothing went through the buffer folder")
			}
			if e, _ := os.ReadDir(dir); len(e) != 0 {
				t.Errorf("%d files left in the buffer folder", len(e))
			}
		}()
	}
}
