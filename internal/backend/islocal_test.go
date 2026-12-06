package backend

import "testing"

func TestIsLocal(t *testing.T) {
	l, err := OpenLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if !IsLocal(l) {
		t.Error("a folder on this disk is local")
	}
	if !IsLocal(&throttled{Backend: l}) {
		t.Error("the throttle hides a local folder")
	}
	if IsLocal(&Local{root: `\\server\share\repo`}) || IsLocal(&Local{root: "//server/share/repo"}) {
		t.Error("a network path is not local")
	}
	if IsLocal(nil) {
		t.Error("nil is not local")
	}
}
