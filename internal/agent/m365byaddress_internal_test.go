package agent

import (
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/m365"
)

// A restore that knew only the address of an account says so.
func TestM365RestoreByAddressTold(t *testing.T) {
	res := &m365.RestoreResult{Account: "r@t.test", Total: 1, Items: 1}
	if m := m365RestoreResult(res, nil).Message; strings.Contains(m, "by address") {
		t.Error(m)
	}
	res.ByAddress = []string{"a@t.test", "b@t.test", "c@t.test", "d@t.test", "e@t.test", "f@t.test", "g@t.test"}
	if m := m365RestoreResult(res, nil).Message; !strings.Contains(m, "Restored by address only (a@t.test, b@t.test, c@t.test, d@t.test, e@t.test, 2 more)") {
		t.Error(m)
	}
}
