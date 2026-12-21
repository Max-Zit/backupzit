//go:build windows

package imaging

import (
	"errors"
	"fmt"
	"testing"

	"golang.org/x/sys/windows"
)

// #193: a drive without a medium is skipped, other disk errors are not.
func TestNoMedia(t *testing.T) {
	for _, err := range []error{windows.ERROR_NOT_READY, windows.ERROR_NO_MEDIA_IN_DRIVE, windows.ERROR_DEV_NOT_EXIST, windows.ERROR_INVALID_FUNCTION,
		fmt.Errorf("x: %w", windows.ERROR_NOT_READY)} {
		if !noMedia(err) {
			t.Errorf("%v is not seen as a missing medium", err)
		}
	}
	for _, err := range []error{windows.ERROR_ACCESS_DENIED, windows.ERROR_CRC, errors.New("other")} {
		if noMedia(err) {
			t.Errorf("%v is seen as a missing medium", err)
		}
	}
	wrapped := fmt.Errorf("geometry: %w (%w)", errNoMedia, windows.ERROR_NOT_READY)
	if !errors.Is(wrapped, errNoMedia) {
		t.Error("the geometry error does not carry errNoMedia")
	}
}
