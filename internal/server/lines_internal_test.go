package server

import (
	"slices"
	"testing"
)

// #188: paths and excludes are saved without the invisible characters a
// line copied from a code block may carry.
func TestLinesCleansInvisible(t *testing.T) {
	got := lines("\uFEFF{users}/Documents\r\n\u00a0{users}/Desktop\n  \u200b\n/srv/my\u00a0data\u2060\n")
	want := []string{"{users}/Documents", "{users}/Desktop", "/srv/my data"}
	if !slices.Equal(got, want) {
		t.Fatalf("lines = %q, want %q", got, want)
	}
}
