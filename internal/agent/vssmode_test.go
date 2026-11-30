package agent

import (
	"testing"

	"github.com/max-zit/backupzit/internal/api"
)

// #90: the job's VSS mode changes files backups on Windows only; macOS
// keeps its APFS snapshot and an empty mode the agent's default.
func TestVSSChoice(t *testing.T) {
	for _, c := range []struct {
		mode, goos  string
		def         bool
		use, needed bool
	}{
		{"", "windows", true, true, false},
		{api.VSSRequired, "windows", true, true, true},
		{api.VSSDisabled, "windows", true, false, false},
		{"unknown", "windows", true, true, false},
		{api.VSSDisabled, "darwin", true, true, false},
		{api.VSSRequired, "darwin", true, true, false},
		{api.VSSRequired, "linux", false, false, false},
	} {
		use, needed := vssChoice(c.mode, c.def, c.goos)
		if use != c.use || needed != c.needed {
			t.Errorf("%q on %s: VSS %v, required %v", c.mode, c.goos, use, needed)
		}
	}
}
