package archiver

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/repo"
)

// G2: the change time decides only where both backups recorded it.
func TestSameChangeTime(t *testing.T) {
	for _, c := range []struct {
		prev, cur int64
		want      bool
	}{{0, 0, true}, {0, 5, true}, {5, 0, true}, {5, 5, true}, {5, 6, false}} {
		if got := sameChangeTime(c.prev, c.cur); got != c.want {
			t.Errorf("sameChangeTime(%d, %d) = %v", c.prev, c.cur, got)
		}
	}
	b, _ := json.Marshal(repo.Node{Name: "a", Type: repo.NodeFile})
	if strings.Contains(string(b), "ctime") {
		t.Errorf("node without a change time: %s", b)
	}
}
