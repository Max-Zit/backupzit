package server_test

import (
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/server"
)

// #124: stable device names (/dev/tape/by-id) and the changer driver's
// /dev/schN are accepted; anything else is not.
func TestTapeTargetDeviceNames(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	lin := enrollTapeAgent(t, e, "tapehost", "Debian GNU/Linux 13 (trixie)", "amd64")
	n := 0
	mk := func(drive, changer string) error {
		n++
		_, err := e.store.CreateTarget(ctx, server.Target{Name: fmt.Sprintf("LTO %d", n), Kind: "tape", TapeTarget: server.TapeTarget{TapeAgentID: lin.id, TapeDrive: drive, TapeChanger: changer, TapePools: []string{fmt.Sprintf("p%d", n)}}})
		return err
	}
	for _, c := range [][2]string{
		{"/dev/tape/by-id/scsi-10WT036602-nst", "/dev/tape/by-id/scsi-1FUJITSU_ETERNUS_LT_S2_LTDE65315117_LL0-changer"},
		{"/dev/tape/by-path/pci-0000:03:00.0-sas-phy0-lun-0-nst", "/dev/sch0"},
		{"/dev/nst12", "/dev/sg12"},
	} {
		if err := mk(c[0], c[1]); err != nil {
			t.Errorf("%s + %s: %v", c[0], c[1], err)
		}
	}
	for _, c := range [][2]string{
		{"/dev/tape/by-id/scsi-10WT036602", ""},      // the rewinding device
		{"/dev/st0", ""},                             // rewinding
		{"/dev/tape/by-id/../../sda-nst", ""},        // a path, not a name
		{"/dev/nst0", "/dev/sda"},                    // not a changer
		{"/dev/nst0", "/dev/tape/by-id/a/../../sda"}, // a path, not a name
	} {
		if err := mk(c[0], c[1]); err == nil {
			t.Errorf("%s + %s accepted", c[0], c[1])
		}
	}
}

// #124: the tape folder is left to the agent when the target sets none,
// so the agent chooses its own folder (not /var/lib/backupzit, which the
// console's service user owns when the console runs on the same computer).
func TestTapeDefaultFolderLeftToAgent(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	lin := enrollTapeAgent(t, e, "tapehost", "Debian GNU/Linux 13 (trixie)", "amd64")
	tid, err := e.store.CreateTarget(ctx, server.Target{Name: "LTO", Kind: "tape", TapeTarget: server.TapeTarget{TapeAgentID: lin.id, TapeDrive: "/dev/nst0"}})
	if err != nil {
		t.Fatal(err)
	}
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	if _, loc, _ := admin.do("POST", fmt.Sprintf("/targets/%d/tape/inventory", tid), nil); !strings.Contains(loc, "msg=") {
		t.Fatalf("inventory: %s", loc)
	}
	run := lin.poll(t, e)
	repo, _ := run["repository"].(map[string]any)
	if run["kind"] != api.RunTapeInventory || repo["tape_mirror_dir"] != nil {
		t.Fatalf("inventory run: %v", run)
	}
}

// #124: several tapes of a library can be queued for labelling, one run
// per barcode.
func TestTapeLabelQueue(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	lin := enrollTapeAgent(t, e, "tapehost", "Debian GNU/Linux 13 (trixie)", "amd64")
	tid, err := e.store.CreateTarget(ctx, server.Target{Name: "LTO", Kind: "tape", TapeTarget: server.TapeTarget{TapeAgentID: lin.id, TapeDrive: "/dev/nst0", TapeChanger: "/dev/sg3"}})
	if err != nil {
		t.Fatal(err)
	}
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	label := func(barcode string) string {
		_, loc, _ := admin.do("POST", fmt.Sprintf("/targets/%d/tape/label", tid), url.Values{"barcode": {barcode}})
		return loc
	}
	for _, b := range []string{"A00001L7", "A00002L7", "A00003L7"} {
		if loc := label(b); !strings.Contains(loc, "msg=") {
			t.Fatalf("label %s: %s", b, loc)
		}
	}
	if loc := label("A00002L7"); !strings.Contains(loc, "err=") || !strings.Contains(loc, "already+queued") {
		t.Fatalf("the same barcode twice: %s", loc)
	}
	var queued int
	if err := e.pool.QueryRow(ctx, `SELECT count(*) FROM runs WHERE target_id=$1 AND kind=$2 AND status='queued'`, tid, api.RunTapeLabel).Scan(&queued); err != nil || queued != 3 {
		t.Fatalf("queued label runs: %d %v", queued, err)
	}
	// One at a time on the drive: the agent gets the next one after the first.
	first := lin.poll(t, e)
	if first["kind"] != api.RunTapeLabel {
		t.Fatalf("first: %v", first)
	}
	if next := lin.poll(t, e); next != nil && next["kind"] == api.RunTapeLabel {
		t.Fatalf("a second label run while the first runs: %v", next)
	}
	lin.finish(t, e, runID(t, first), api.RunResult{Status: api.StatusSuccess, Message: "labelled"})
	if next := lin.poll(t, e); next == nil || next["kind"] != api.RunTapeLabel {
		t.Fatalf("next label run: %v", next)
	}
	// A standalone drive (no barcode) labels one tape at a time.
	sid, err := e.store.CreateTarget(ctx, server.Target{Name: "HP", Kind: "tape", TapeTarget: server.TapeTarget{TapeAgentID: lin.id, TapeDrive: "/dev/nst5"}})
	if err != nil {
		t.Fatal(err)
	}
	post := func() string {
		_, loc, _ := admin.do("POST", fmt.Sprintf("/targets/%d/tape/label", sid), url.Values{})
		return loc
	}
	if loc := post(); !strings.Contains(loc, "msg=") {
		t.Fatalf("standalone label: %s", loc)
	}
	if loc := post(); !strings.Contains(loc, "err=") {
		t.Fatalf("second standalone label: %s", loc)
	}
}

// #124: the drive and the changer of a tape target can change; the agent,
// block size and identity stay, the tape folder only without tape sets.
func TestTapeTargetDevicesEdit(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	lin := enrollTapeAgent(t, e, "tapehost", "Debian GNU/Linux 13 (trixie)", "amd64")
	tid, err := e.store.CreateTarget(ctx, server.Target{Name: "LTO", Kind: "tape", TapeTarget: server.TapeTarget{TapeAgentID: lin.id, TapeDrive: "/dev/nst0", TapeChanger: "/dev/sg3"}})
	if err != nil {
		t.Fatal(err)
	}
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	edit := func(v url.Values) string {
		_, loc, _ := admin.do("POST", fmt.Sprintf("/targets/%d/tape/devices", tid), v)
		return loc
	}
	by := url.Values{"drive": {"/dev/tape/by-id/scsi-10WT036602-nst"}, "changer": {"/dev/tape/by-id/scsi-LIB-changer"}, "drive_index": {"1"}, "mirror": {"/srv/tape"}}
	if loc := edit(by); !strings.Contains(loc, "msg=") {
		t.Fatalf("edit: %s", loc)
	}
	got, err := e.store.GetTarget(ctx, tid)
	if err != nil {
		t.Fatal(err)
	}
	if got.TapeDrive != "/dev/tape/by-id/scsi-10WT036602-nst" || got.TapeChanger != "/dev/tape/by-id/scsi-LIB-changer" || got.TapeDriveIndex != 1 ||
		got.TapeMirrorDir != "/srv/tape" || got.URL != "tape:///dev/nst0" {
		t.Fatalf("after the edit: %+v", got.TapeTarget)
	}
	// The edit queued an inventory: while it is queued, no edit.
	if loc := edit(by); !strings.Contains(loc, "err=") || !strings.Contains(loc, "queued+or+running") {
		t.Fatalf("edit while a run is queued: %s", loc)
	}
	run := lin.poll(t, e)
	repo, _ := run["repository"].(map[string]any)
	if run["kind"] != api.RunTapeInventory || repo["tape_drive"] != "/dev/tape/by-id/scsi-10WT036602-nst" || repo["tape_mirror_dir"] != "/srv/tape" {
		t.Fatalf("inventory after the edit: %v", run)
	}
	lin.finish(t, e, runID(t, run), api.RunResult{Status: api.StatusSuccess, Message: "ok"})
	if loc := edit(url.Values{"drive": {"/dev/st0"}, "mirror": {"/srv/tape"}}); !strings.Contains(loc, "err=") {
		t.Fatalf("rewinding drive accepted: %s", loc)
	}
	// With a tape set the folder stays.
	if _, err := e.pool.Exec(ctx, `INSERT INTO tape_sets(id, target_id, pool, state) VALUES('set-1', $1, 'default', 'open')`, tid); err != nil {
		t.Fatal(err)
	}
	if loc := edit(url.Values{"drive": {"/dev/nst0"}, "changer": {"/dev/sg3"}, "mirror": {"/srv/other"}}); !strings.Contains(loc, "err=") || !strings.Contains(loc, "no+tape+sets") {
		t.Fatalf("folder changed with a tape set: %s", loc)
	}
	if loc := edit(url.Values{"drive": {"/dev/nst0"}, "changer": {"/dev/sg3"}, "mirror": {"/srv/tape"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("devices back with a tape set: %s", loc)
	}
}
