package server_test

import (
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/server"
)

// Review H3: whether a labeling overwrites a tape is decided when the agent
// takes the run, with the label the recyclable tape had.
func TestTapeLabelForceAtDispatch(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	lin := enrollTapeAgent(t, e, "tapehost", "Debian GNU/Linux 13 (trixie)", "amd64")
	tid, err := e.store.CreateTarget(ctx, server.Target{Name: "LTO", Kind: "tape", TapeTarget: server.TapeTarget{TapeAgentID: lin.id, TapeDrive: "/dev/nst0", TapeChanger: "/dev/sg3"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(ctx, `INSERT INTO tape_media(target_id, barcode, uuid, set_id, state) VALUES($1,'A00001L5','1111-aaaa','old-set','recyclable'), ($1,'A00002L5','','','recyclable')`, tid); err != nil {
		t.Fatal(err)
	}
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	label := func(barcode string) {
		t.Helper()
		if _, loc, _ := admin.do("POST", fmt.Sprintf("/targets/%d/tape/label", tid), url.Values{"barcode": {barcode}}); !strings.Contains(loc, "msg=") {
			t.Fatalf("label %s: %s", barcode, loc)
		}
	}
	// Still recyclable when taken: force, with the label's UUID.
	label("A00001L5")
	run := lin.poll(t, e)
	if run["tape_force"] != true || run["tape_expect_uuid"] != "1111-aaaa" {
		t.Fatalf("recyclable tape: %v", run)
	}
	lin.finish(t, e, runID(t, run), api.RunResult{Status: api.StatusFailed, Message: "test"})
	// A tape without a label: force by its barcode, no UUID.
	label("A00002L5")
	run = lin.poll(t, e)
	if run["tape_force"] != true || run["tape_expect_uuid"] != nil {
		t.Fatalf("recyclable tape without a label: %v", run)
	}
	lin.finish(t, e, runID(t, run), api.RunResult{Status: api.StatusFailed, Message: "test"})
	// Queued while recyclable, in a set again before the agent took it: no
	// force.
	label("A00001L5")
	if _, err := e.pool.Exec(ctx, `UPDATE tape_media SET state='in_set' WHERE barcode='A00001L5'`); err != nil {
		t.Fatal(err)
	}
	run = lin.poll(t, e)
	if run["kind"] != api.RunTapeLabel || run["tape_force"] != nil || run["tape_expect_uuid"] != nil {
		t.Fatalf("tape no longer recyclable: %v", run)
	}
}

// Review M1: one library (or standalone drive) of an agent is one tape
// target.
func TestTapeTargetOnePerLibrary(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	lin := enrollTapeAgent(t, e, "tapehost", "Debian GNU/Linux 13 (trixie)", "amd64")
	lin2 := enrollTapeAgent(t, e, "tapehost2", "Debian GNU/Linux 13 (trixie)", "amd64")
	mk := func(name string, agent int64, drive, changer string, idx int) error {
		_, err := e.store.CreateTarget(ctx, server.Target{Name: name, Kind: "tape", TapeTarget: server.TapeTarget{TapeAgentID: agent, TapeDrive: drive, TapeChanger: changer, TapeDriveIndex: idx}})
		return err
	}
	if err := mk("lib", lin.id, "/dev/nst0", "/dev/sg3", 0); err != nil {
		t.Fatal(err)
	}
	if err := mk("standalone", lin.id, "/dev/nst2", "", 0); err != nil {
		t.Fatal(err)
	}
	for name, err := range map[string]error{
		"same changer, other drive": mk("lib2", lin.id, "/dev/nst1", "/dev/sg3", 1),
		"same drive, no changer":    mk("lib3", lin.id, "/dev/nst0", "", 0),
		"same standalone drive":     mk("standalone2", lin.id, "/dev/nst2", "", 0),
	} {
		if err == nil || !strings.Contains(err.Error(), "already uses") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := mk("other agent", lin2.id, "/dev/nst0", "/dev/sg3", 0); err != nil {
		t.Errorf("the same devices on another agent: %v", err)
	}
}
