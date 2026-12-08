package server

import (
	"regexp"
	"testing"
)

// Recovery codes have 16 base32 characters (80 bits) in four groups; codes
// of the old 8-character format, stored as their hash, keep matching, and
// dashes, spaces and case do not matter.
func TestRecoveryCodes(t *testing.T) {
	plain, hashed := newRecoveryCodes()
	if len(plain) != 10 || len(hashed) != 10 {
		t.Fatalf("%d codes, %d hashes", len(plain), len(hashed))
	}
	format := regexp.MustCompile(`^[A-Z2-7]{4}-[A-Z2-7]{4}-[A-Z2-7]{4}-[A-Z2-7]{4}$`)
	seen := map[string]bool{}
	for i, c := range plain {
		if !format.MatchString(c) {
			t.Errorf("code %q", c)
		}
		if hashCode(c) != hashed[i] {
			t.Errorf("hash of %q does not match", c)
		}
		if seen[c] {
			t.Errorf("duplicate %q", c)
		}
		seen[c] = true
	}
	stored := hashCode("K7QM-2XRD-5P3F-AB9W")
	for _, typed := range []string{"K7QM2XRD5P3FAB9W", "k7qm-2xrd-5p3f-ab9w", " K7QM 2XRD 5P3F AB9W "} {
		if hashCode(typed) != stored {
			t.Errorf("%q does not match", typed)
		}
	}
	old := hashCode("K7QM-2XRD") // an 8-character code of an earlier version
	for _, typed := range []string{"K7QM-2XRD", "k7qm2xrd", "K7QM 2XRD"} {
		if hashCode(typed) != old {
			t.Errorf("old code %q does not match", typed)
		}
	}
}
