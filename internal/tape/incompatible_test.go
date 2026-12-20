package tape

import (
	"fmt"
	"testing"
)

func TestIncompatibleMedium(t *testing.T) {
	err := fmt.Errorf("load tape BZ0002L7: %w", senseError{key: 0x05, asc: 0x30})
	if !IncompatibleMedium(err) {
		t.Fatalf("not recognised: %v", err)
	}
	if IncompatibleMedium(fmt.Errorf("x: %w", senseError{key: 0x05, asc: 0x24})) {
		t.Fatal("another illegal request taken for an incompatible medium")
	}
}

func TestSpoolSizes(t *testing.T) {
	for _, c := range []struct{ mem, start, max int64 }{
		{0, 256 << 20, 512 << 20},
		{2 << 30, 128 << 20, 256 << 20},
		{64 << 30, 256 << 20, 512 << 20},
		{128 << 20, 16 << 20, 32 << 20},
	} {
		if s, m := spoolSizes(c.mem); s != c.start || m != c.max {
			t.Errorf("mem %d: start %d max %d, want %d %d", c.mem, s, m, c.start, c.max)
		}
	}
}
