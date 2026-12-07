package server

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/api"
)

// Users who may not see the commands do not see their output either, on
// the run page nor through the REST API (S22).
func TestRunWithoutCommandOutput(t *testing.T) {
	cmds, _ := json.Marshal([]api.CommandResult{{Stage: "pre", Output: "secret=hunter2", Error: "exit status 4"}, {Stage: "post", Output: "done"}})
	r := Run{ID: 7, Commands: cmds, Errors: []string{"a.txt: access denied", "command output: secret=hunter2"}}

	full := toAPIRunJSON(r, true)
	if !strings.Contains(string(full.Commands), "hunter2") || len(full.Errors) != 2 {
		t.Fatalf("admin view lost the output: %s %v", full.Commands, full.Errors)
	}
	for _, x := range []apiRun{toAPIRunJSON(r, false), func() apiRun { v := r.withoutCommandOutput(); return toAPIRunJSON(v, true) }()} {
		if strings.Contains(string(x.Commands), "hunter2") || strings.Contains(string(x.Commands), "done") || strings.Contains(strings.Join(x.Errors, "\n"), "hunter2") {
			t.Errorf("output shown: %s %v", x.Commands, x.Errors)
		}
		if len(x.Errors) != 1 || x.Errors[0] != "a.txt: access denied" {
			t.Errorf("other errors lost: %v", x.Errors)
		}
		var c []api.CommandResult
		if err := json.Unmarshal(x.Commands, &c); err != nil || len(c) != 2 || c[0].Error != "exit status 4" {
			t.Errorf("stage and status lost: %s", x.Commands)
		}
	}
	// The run itself is not changed.
	if !strings.Contains(string(r.Commands), "hunter2") || len(r.Errors) != 2 {
		t.Error("withoutCommandOutput changed the original run")
	}
}
