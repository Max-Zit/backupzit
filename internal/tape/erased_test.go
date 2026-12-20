package tape

import (
	"errors"
	"testing"
)

// A tape erased with "mt rewind && mt weof" holds only a filemark: it is
// blank, while a filemark followed by data is a foreign tape (jamasi, #124).
func TestReadLabelErasedTape(t *testing.T) {
	for _, tc := range []struct {
		name  string
		marks int
		data  bool
		want  error
	}{
		{"one filemark", 1, false, ErrBlank},
		{"two filemarks", 2, false, ErrBlank},
		{"filemark then data", 1, true, ErrNotLabel},
		{"many filemarks", maxEraseFilemarks + 1, false, ErrNotLabel},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := NewFakeDrive(NewFakeTape("E1", 1<<30, 0))
			if err := d.WriteFilemarks(tc.marks); err != nil {
				t.Fatal(err)
			}
			if tc.data {
				if err := d.WriteBlock(make([]byte, 4096)); err != nil {
					t.Fatal(err)
				}
			}
			if _, _, err := ReadLabel(d); !errors.Is(err, tc.want) {
				t.Fatalf("ReadLabel = %v, want %v", err, tc.want)
			}
			st, _ := d.Status()
			if !st.BOT {
				t.Fatalf("not rewound after the check: %+v", st)
			}
		})
	}
}
