package units

import "testing"

func TestBytes(t *testing.T) {
	for _, c := range []struct {
		b     uint64
		comma bool
		want  string
	}{
		{0, false, "0 B"},
		{1023, false, "1023 B"},
		{1024, false, "1.0 KiB"},
		{42658168832, false, "39.7 GiB"},
		{42658168832, true, "39,7 GiB"},
		{1 << 40, false, "1.0 TiB"},
		{1 << 60, false, "1.0 EiB"},
		{(1 << 60) * 4, false, "4.0 EiB"},
	} {
		if got := Bytes(c.b, c.comma); got != c.want {
			t.Errorf("Bytes(%d, %v) = %q, want %q", c.b, c.comma, got, c.want)
		}
	}
}
