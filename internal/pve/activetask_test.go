package pve

import (
	"context"
	"testing"
)

// A vzdump of several guests is one task without a number.
func TestActiveTask(t *testing.T) {
	old := command
	defer func() { command = old }()
	for tasks, busy := range map[string]bool{
		`[]`: false, `[{"type":"vzdump","id":""}]`: true, `[{"type":"vzdump","id":"101"}]`: false, `[{"type":"qmigrate","id":"100"}]`: true,
		`[{"type":"aptupdate","id":""}]`: false, `x`: true,
	} {
		command = func(context.Context, string, ...string) ([]byte, error) { return []byte(tasks), nil }
		if activeTask(context.Background(), 100) != busy {
			t.Errorf("%s: busy is not %v", tasks, busy)
		}
	}
}
