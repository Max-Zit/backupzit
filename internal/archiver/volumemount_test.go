package archiver

import "testing"

func TestVolumeMountTarget(t *testing.T) {
	for s, want := range map[string]bool{
		`\\?\Volume{0f1e2d3c-0000-0000-0000-100000000000}\`:       true,
		`\??\Volume{0F1E2D3C-0000-0000-0000-100000000000}\`:       true,
		`\\?\Volume{0f1e2d3c-0000-0000-0000-100000000000}`:        true,
		`Volume{0f1e2d3c-0000-0000-0000-100000000000}\`:           true,
		`\\?\Volume{0f1e2d3c-0000-0000-0000-100000000000}\Data\x`: false,
		`D:\Data`:   false,
		`..\x`:      false,
		`volume{`:   false,
		`/mnt/data`: false,
	} {
		if got := volumeMountTarget(s); got != want {
			t.Errorf("%s: %v", s, got)
		}
	}
}
