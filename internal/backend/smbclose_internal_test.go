package backend

import "testing"

// A repository closes its backend and the code that opened the backend
// closes it again: the second Close must not unmount the share again,
// which hung every console backup to SMB after the first one (#156).
func TestSMBCloseOnce(t *testing.T) {
	n := 0
	s := &SMB{closeFn: func() error { n++; return nil }}
	for range 3 {
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if n != 1 {
		t.Fatalf("closed the share %d times, want 1", n)
	}
}
