package repo

import (
	"bytes"
	"context"
	"errors"
	"testing"
)

// Test round 4 (#04): a pack whose header cannot be read is named as
// damaged in plain words, without the raw decryption or JSON error, and
// stays ErrPackDamaged.
func TestVerifyPackSaysTheHeaderCannotBeRead(t *testing.T) {
	ctx := context.Background()
	be := newMemBackend()
	r := newTestRepo(t, be, 1<<20)
	junk := append(bytes.Repeat([]byte{'~'}, 196), 100, 0, 0, 0) // a header of 100 bytes that is no header
	id := Hash(junk)
	be.objs[packName(id)] = junk
	_, err := r.VerifyPack(ctx, id)
	if !errors.Is(err, ErrPackDamaged) {
		t.Fatalf("not damaged: %v", err)
	}
	if want := "pack " + id.Short() + " is damaged on the storage: its header cannot be read"; err.Error() != want {
		t.Errorf("error %q, want %q", err, want)
	}
}
