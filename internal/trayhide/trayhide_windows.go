package trayhide

import "golang.org/x/sys/windows/registry"

// Supported reports whether this system has the setting.
const Supported = true

// Hidden reports whether the tray icon is hidden (false when the value is
// missing or cannot be read).
func Hidden() bool { return hiddenIn(registry.LOCAL_MACHINE, Key) }

// Set hides or shows the tray icon (needs administrator rights).
func Set(hidden bool) error { return setIn(registry.LOCAL_MACHINE, Key, hidden) }

// Clear removes the value (uninstall), so a new installation shows the icon
// unless it is told otherwise.
func Clear() { clearIn(registry.LOCAL_MACHINE, Key) }

func hiddenIn(root registry.Key, path string) bool {
	k, err := registry.OpenKey(root, path, registry.QUERY_VALUE|registry.WOW64_64KEY)
	if err != nil {
		return false
	}
	defer k.Close()
	v, _, err := k.GetIntegerValue(Value)
	return err == nil && v != 0
}

func setIn(root registry.Key, path string, hidden bool) error {
	k, _, err := registry.CreateKey(root, path, registry.SET_VALUE|registry.WOW64_64KEY)
	if err != nil {
		return err
	}
	defer k.Close()
	var v uint32
	if hidden {
		v = 1
	}
	return k.SetDWordValue(Value, v)
}

func clearIn(root registry.Key, path string) {
	k, err := registry.OpenKey(root, path, registry.SET_VALUE|registry.WOW64_64KEY)
	if err != nil {
		return
	}
	defer k.Close()
	_ = k.DeleteValue(Value)
}
