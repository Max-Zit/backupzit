package pve

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// The script that froze the guest died, or could not thaw it: it is thawed when
// the view is taken back, and the run says it when that fails.
func TestCloseThaws(t *testing.T) {
	oldQ, oldC := qmp, command
	defer func() { qmp, command = oldQ, oldC }()
	command = func(context.Context, string, ...string) ([]byte, error) { return []byte("status: running\n"), nil }
	for _, c := range []struct {
		held         bool
		status, fail string
		asked        bool
		thaws        int
		warns        string
	}{
		{false, "frozen", "", false, 0, ""},
		{true, "thawed", "", true, 0, ""},
		{true, "frozen", "", true, 1, ""},
		{true, "frozen", "got timeout", true, 1, "still frozen"},
		{true, "", "", true, 0, "could not be asked"},
	} {
		asked, thaws := false, 0
		qmp = func(_ context.Context, _ int, cmds ...qmpCmd) ([]qmpResult, error) {
			switch cmds[0].Execute {
			case "guest-fsfreeze-status":
				if asked = true; c.status == "" {
					return []qmpResult{{Error: "no answer"}}, nil
				}
				return []qmpResult{{Return: []byte(`"` + c.status + `"`)}}, nil
			case "guest-fsfreeze-thaw":
				thaws++
				return []qmpResult{{Return: []byte("1"), Error: c.fail}}, nil
			case "query-named-block-nodes":
				return []qmpResult{{Return: []byte("[]")}}, nil
			}
			return []qmpResult{{Return: []byte("{}")}}, nil
		}
		a := &access{g: Guest{VMID: 100, Type: "qemu", Status: "running"}, log: func(string, ...any) {}, setup: true, held: c.held, stopGuard: func() {}}
		w := strings.Join(a.close(), "\n")
		if asked != c.asked || thaws != c.thaws || (w == "") != (c.warns == "") || !strings.Contains(w, c.warns) {
			t.Errorf("%+v: asked %v, %d thaws, %q", c, asked, thaws, w)
		}
	}
}

// The freeze script that was cut off leaves it to openAccess to thaw the guest.
func TestOpenAccessThawsAfterADeadScript(t *testing.T) {
	oldQ, oldC, oldDir := qmp, command, tempDir
	defer func() { qmp, command, tempDir = oldQ, oldC, oldDir }()
	for _, freeze := range []bool{true, false} {
		tempDir = t.TempDir()
		thaws := 0
		qmp = func(_ context.Context, _ int, cmds ...qmpCmd) ([]qmpResult, error) {
			out := `{}`
			switch cmds[0].Execute {
			case "query-proxmox-support":
				out = `{"backup-access-api":true}`
			case "query-block":
				out = `[{"device":"drive-scsi0","inserted":{"node-name":"n","image":{"virtual-size":4096}}}]`
			case "query-named-block-nodes":
				out = `[]`
			case "guest-fsfreeze-status":
				out = `"frozen"`
			case "guest-fsfreeze-thaw":
				thaws++
			}
			return []qmpResult{{Return: []byte(out)}}, nil
		}
		command = func(_ context.Context, name string, _ ...string) ([]byte, error) {
			if name == "perl" {
				return nil, errors.New("signal: killed")
			}
			return []byte("status: running\n"), nil
		}
		if _, _, err := openAccess(context.Background(), Guest{VMID: 100, Type: "qemu"}, []string{"scsi0"}, &tempStorage{}, freeze, func(string, ...any) {}); err == nil || (thaws == 1) != freeze {
			t.Errorf("freeze %v: %v, %d thaws", freeze, err, thaws)
		}
	}
}
