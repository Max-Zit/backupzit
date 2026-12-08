//go:build !windows

package trayhide

import "errors"

// Supported reports whether this system has the setting.
const Supported = false

// Hidden is always false: only Windows has the setting.
func Hidden() bool { return false }

// Set is refused: only Windows has the setting.
func Set(bool) error { return errors.New("the tray icon setting exists on Windows only") }

// Clear does nothing: only Windows has the setting.
func Clear() {}
