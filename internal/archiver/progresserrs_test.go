package archiver

import (
	"slices"
	"testing"

	"github.com/max-zit/backupzit/internal/repo"
)

// The Progress callback gets the error list without a copy of it. Elements
// are only ever appended, so what it saw stays valid; and an append by the
// callback must not write into the archiver's own list.
func TestProgressErrorListIsShared(t *testing.T) {
	a := &Archiver{inflight: map[*curFile]struct{}{}}
	a.stats.Errors = make([]string, 3, 16) // spare capacity: the risky case
	copy(a.stats.Errors, []string{"a", "b", "c"})
	var seen []string
	a.opts.Progress = func(_ string, st *repo.SnapshotStats) {
		seen = st.Errors
		st.Errors = append(st.Errors, "callback's own") // must land in a new array
		st.CloudOnly = append(st.CloudOnly, repo.CloudOnlyFolder{Path: "x"})
	}
	a.progressLocked("p")
	if !slices.Equal(seen, []string{"a", "b", "c"}) {
		t.Fatalf("callback saw %v", seen)
	}
	a.stats.Errors = append(a.stats.Errors, "d") // the archiver goes on
	if !slices.Equal(a.stats.Errors, []string{"a", "b", "c", "d"}) {
		t.Errorf("a callback's append leaked into the archiver's list: %v", a.stats.Errors)
	}
	if !slices.Equal(seen, []string{"a", "b", "c"}) {
		t.Errorf("a later error changed what the callback saw: %v", seen)
	}
	if len(a.stats.CloudOnly) != 0 {
		t.Errorf("callback changed the cloud-only list: %v", a.stats.CloudOnly)
	}
}
