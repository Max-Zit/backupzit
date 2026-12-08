package archiver

import (
	"runtime"
	"testing"
)

// The compression workers grow with the CPUs and the files read at once
// (#88 P4), bounded by both and by maxWriteWorkers; one file read alone
// keeps the default; every reader hashes as far ahead as before.
func TestWriteWorkersScale(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(0))
	for _, c := range []struct {
		cpus, readers, workers, ahead int
	}{
		{1, 1, 1, 1},
		{2, 1, 2, 2},
		{4, 2, 4, 4},
		{8, 1, 4, 4},   // one file at a time: the default, as before
		{8, 4, 8, 4},   // the default readers of 8 CPUs
		{12, 6, 12, 6}, // was 6 workers
		{16, 8, 16, 8}, // was 8
		{32, 8, 16, 8}, // capped at maxWriteWorkers
		{64, 16, 16, 16},
		{4, 16, 4, 4}, // never more than the CPUs
	} {
		runtime.GOMAXPROCS(c.cpus)
		w := writeWorkers(c.readers)
		if w != c.workers {
			t.Errorf("%d CPUs, %d readers: %d workers, want %d", c.cpus, c.readers, w, c.workers)
		}
		if a := hashAhead(w, c.readers); a != c.ahead {
			t.Errorf("%d CPUs, %d readers: hashes %d ahead, want %d", c.cpus, c.readers, a, c.ahead)
		}
	}
	runtime.GOMAXPROCS(8)
	if w := writeWorkers(0); w != 8 { // FileReaders(): 4 on 8 CPUs
		t.Errorf("automatic readers on 8 CPUs: %d workers, want 8", w)
	}
}
