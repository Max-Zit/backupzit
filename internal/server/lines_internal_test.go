package server

import (
	"slices"
	"testing"
)

// #188: paths and excludes are saved without the invisible characters a
// line copied from a code block may carry at its start or end; inside a
// name they stay (X6): a zero-width joiner of a Persian name or an emoji, a
// no-break space a folder, database or VM name really has.
func TestLinesCleansInvisible(t *testing.T) {
	got := lines("\uFEFF{users}/Documents\r\n\u00a0{users}/Desktop\n  \u200b\n/srv/my\u00a0data\u2060\nDB\u200dName\u200b\n")
	want := []string{"{users}/Documents", "{users}/Desktop", "/srv/my\u00a0data", "DB\u200dName"}
	if !slices.Equal(got, want) {
		t.Fatalf("lines = %q, want %q", got, want)
	}
}
