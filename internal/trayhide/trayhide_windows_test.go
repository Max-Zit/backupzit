package trayhide

import (
	"fmt"
	"os"
	"testing"

	"golang.org/x/sys/windows/registry"
)

// The value round-trips: missing is shown, 1 hidden, 0 shown, cleared is
// shown again. Under HKEY_CURRENT_USER, so the test needs no
// administrator rights.
func TestHiddenSetClear(t *testing.T) {
	path := fmt.Sprintf(`SOFTWARE\BackupZit\Test-%d`, os.Getpid())
	t.Cleanup(func() { _ = registry.DeleteKey(registry.CURRENT_USER, path) })
	if hiddenIn(registry.CURRENT_USER, path) {
		t.Fatal("hidden without a value")
	}
	if err := setIn(registry.CURRENT_USER, path, true); err != nil {
		t.Fatal(err)
	}
	if !hiddenIn(registry.CURRENT_USER, path) {
		t.Fatal("not hidden after Set(true)")
	}
	if err := setIn(registry.CURRENT_USER, path, false); err != nil {
		t.Fatal(err)
	}
	if hiddenIn(registry.CURRENT_USER, path) {
		t.Fatal("hidden after Set(false)")
	}
	_ = setIn(registry.CURRENT_USER, path, true)
	clearIn(registry.CURRENT_USER, path)
	if hiddenIn(registry.CURRENT_USER, path) {
		t.Fatal("hidden after Clear")
	}
}
