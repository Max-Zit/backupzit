//go:build !windows

package archiver

import (
	"errors"
	"testing"

	"golang.org/x/sys/unix"
)

func TestReadXattr(t *testing.T) {
	// The value grew between asking for its size and reading it.
	calls := 0
	v, err := readXattr(func(buf []byte) (int, error) {
		calls++
		switch {
		case buf == nil:
			return calls, nil
		case calls < 4:
			return 0, unix.ERANGE
		}
		return copy(buf, "abc"), nil
	})
	if err != nil || string(v) != "abc" {
		t.Errorf("%q %v", v, err)
	}
	if _, err := readXattr(func([]byte) (int, error) { return 0, unix.EIO }); !errors.Is(err, unix.EIO) {
		t.Error(err)
	}
	// One that is empty is kept as such.
	if v, err := readXattr(func([]byte) (int, error) { return 0, nil }); v == nil || err != nil {
		t.Error("an empty attribute is lost")
	}
	for e, want := range map[error]bool{unix.EIO: true, unix.ERANGE: true, unix.ENOTSUP: false, errNoAttr: false, unix.ENOENT: false, unix.EPERM: false} {
		if got := xattrProblem("user.x", e) != nil; got != want {
			t.Errorf("%v is a problem: %v", e, got)
		}
	}
}
