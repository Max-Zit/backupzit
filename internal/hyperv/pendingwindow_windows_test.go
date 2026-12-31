package hyperv

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/leftover"
)

const otherCheckpoint = "11111111-2222-3333-4444-555555555555"

// The tests replace ps, which knows only the scripts of each test.
func init() {
	checkpointIDs = func(context.Context, vmInfo) []string { return []string{otherCheckpoint} }
}

// A creation that took an hour before it was cancelled: the time to look for
// the checkpoint counts from the cancel, and the checkpoints of others that
// were there before are named to the clean-up.
func TestPendingCountsFromTheCancel(t *testing.T) {
	began, ended := time.Now().Add(-90*time.Minute).UTC(), time.Now().Add(-30*time.Minute).UTC()
	it := leftover.Item{Platform: leftover.HyperV, Kind: leftover.KindCheckpoint, VM: "5a86f77b-3849-4ca5-b1d6-292ce1c9d647", Name: "backupzit_1", Created: began, Pending: true, Ended: ended,
		Known: []string{strings.ToUpper(otherCheckpoint), "'; Remove-Item C:\\"}}
	if from, until := pendingWindow(it); from.After(began) || began.Sub(from) > time.Second || until.Before(ended.Add(15*time.Minute)) {
		t.Errorf("window %v to %v", from, until)
	}
	late := it
	late.Name += lateMark + "1"
	if _, until := pendingWindow(late); !until.Equal(ended.Add(5 * time.Minute)) {
		t.Errorf("late window until %v", until)
	}
	old := it
	old.Ended = time.Time{} // of an older agent
	if _, until := pendingWindow(old); until.Before(began.Add(15 * time.Minute)) {
		t.Errorf("old item until %v", until)
	}

	leftover.Open(filepath.Join(t.TempDir(), "leftovers.json"))
	defer leftover.Close()
	leftover.Add(t.Context(), it)
	original := ps
	defer func() { ps = original }()
	script := ""
	ps = func(_ context.Context, s string) ([]byte, error) {
		if strings.Contains(s, "-notlike") {
			script = s
		}
		return []byte("0"), nil
	}
	if _, err := CleanLeftovers(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(script, "@('"+otherCheckpoint+"')") || strings.Contains(script, "Remove-Item") {
		t.Errorf("the clean-up does not leave out the known checkpoints: %s", script)
	}
	if len(leftover.List()) != 1 {
		t.Error("the record was dropped within the hour after the cancel")
	}
}
