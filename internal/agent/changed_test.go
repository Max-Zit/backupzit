package agent

import "testing"

// G4: files that changed while they were read are a note of the run.
func TestChangedMessage(t *testing.T) {
	if got := addSentence("Done", changedMessage(1)); got != "Done. 1 file changed while it was read; it may be inconsistent." {
		t.Errorf("%q", got)
	}
	if got := addSentence("", changedMessage(3)); got != "3 files changed while they were read; they may be inconsistent." {
		t.Errorf("%q", got)
	}
}
