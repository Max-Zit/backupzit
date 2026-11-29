package repo

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/backend"
)

// Test round 4 (#85): a pack whose header cannot be read is named as
// damaged in plain words, once, without the raw decryption or JSON error,
// and stays ErrPackDamaged.
func TestVerifyPackSaysTheHeaderCannotBeRead(t *testing.T) {
	ctx := context.Background()
	be := newMemBackend()
	r := newTestRepo(t, be, 1<<20)
	for name, junk := range map[string][]byte{
		"not decryptable": append(bytes.Repeat([]byte{'~'}, 196), 100, 0, 0, 0), // a header of 100 bytes that is no header
		"length beyond":   append(bytes.Repeat([]byte{'~'}, 196), 0xe8, 0x03, 0, 0),
		"length zero":     append(bytes.Repeat([]byte{'~'}, 196), 0, 0, 0, 0),
	} {
		id := Hash(junk)
		be.objs[packName(id)] = junk
		_, err := r.VerifyPack(ctx, id)
		if !errors.Is(err, ErrPackDamaged) {
			t.Fatalf("%s: not damaged: %v", name, err)
		}
		if want := "pack " + id.Short() + " is damaged on the storage: its header cannot be read"; err.Error() != want {
			t.Errorf("%s: error %q, want %q", name, err, want)
		}
	}
}

// ReadPackHeader says the same for every kind of bad header content and
// keeps errPackHeader (the index rebuild and prune decide on it); a storage
// error names the pack too but is no verdict.
func TestReadPackHeaderSaysTheHeaderCannotBeRead(t *testing.T) {
	ctx := context.Background()
	be := newMemBackend()
	r := newTestRepo(t, be, 1<<20)
	for name, junk := range map[string][]byte{
		"not decryptable": append(bytes.Repeat([]byte{'~'}, 196), 100, 0, 0, 0),
		"length beyond":   append(bytes.Repeat([]byte{'~'}, 196), 0xe8, 0x03, 0, 0),
		"length zero":     append(bytes.Repeat([]byte{'~'}, 196), 0, 0, 0, 0),
		"length too big":  append(bytes.Repeat([]byte{'~'}, 196), 0xff, 0xff, 0xff, 0x7f),
	} {
		id := Hash(junk)
		be.objs[packName(id)] = junk
		_, err := r.ReadPackHeader(ctx, id)
		if !errors.Is(err, errPackHeader) {
			t.Fatalf("%s: not bad header content: %v", name, err)
		}
		want := "pack " + id.Short() + " is damaged: its header cannot be read (the file is cut short or overwritten)"
		if err.Error() != want {
			t.Errorf("%s: error %q, want %q", name, err, want)
		}
	}
	_, err := (&Repository{be: &failHeaderBackend{be}}).ReadPackHeader(ctx, ID{9})
	if err == nil || errors.Is(err, errPackHeader) || !strings.HasPrefix(err.Error(), "pack "+(ID{9}).Short()+": read header: ") {
		t.Errorf("storage error: %v", err)
	}
	// A pack that is gone stays ErrNotFound (prune deletes on it).
	if _, err := r.ReadPackHeader(ctx, ID{8}); !errors.Is(err, backend.ErrNotFound) {
		t.Errorf("missing pack: %v", err)
	}
}
