package server_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/server"
)

// tapeTestAgent is an enrolled agent the tests speak the agent API for.
type tapeTestAgent struct {
	id           int64
	uuid, secret string
	host         string
}

func enrollTapeAgent(t *testing.T, e *env, host, osName, arch string) tapeTestAgent {
	t.Helper()
	token, _, _ := e.store.CreateEnrollmentToken(e.ctx, time.Hour)
	cfg, err := agent.Enroll(e.ctx, e.ts.URL, token, e.fp, "0.75.0")
	if err != nil {
		t.Fatal(err)
	}
	var id int64
	if err := e.pool.QueryRow(e.ctx, `SELECT id FROM agents WHERE uuid=$1`, cfg.AgentUUID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if err := e.store.TouchAgent(e.ctx, id, api.PollRequest{Hostname: host, OS: osName, Arch: arch, Version: "0.75.0"}, ""); err != nil {
		t.Fatal(err)
	}
	return tapeTestAgent{id: id, uuid: cfg.AgentUUID, secret: cfg.Secret, host: host}
}

func (a tapeTestAgent) call(t *testing.T, e *env, method, path string, body []byte) (int, []byte) {
	t.Helper()
	req, _ := http.NewRequest(method, e.ts.URL+path, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+a.uuid+":"+a.secret)
	req.Header.Set("Content-Type", "application/json")
	resp, err := e.ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

// poll polls once and returns the run handed out (nil: none).
func (a tapeTestAgent) poll(t *testing.T, e *env) map[string]any {
	t.Helper()
	body, _ := json.Marshal(api.PollRequest{Hostname: a.host, OS: "Debian GNU/Linux 13", Arch: "amd64", Version: "0.75.0", Instance: "inst-" + a.host})
	code, b := a.call(t, e, "POST", api.PathPoll, body)
	if code != 200 {
		t.Fatalf("poll: %d %s", code, b)
	}
	var resp struct {
		Run map[string]any `json:"run"`
	}
	if err := json.Unmarshal(b, &resp); err != nil {
		t.Fatalf("poll answer %s: %v", b, err)
	}
	return resp.Run
}

func (a tapeTestAgent) finish(t *testing.T, e *env, runID int64, res api.RunResult) {
	t.Helper()
	body, _ := json.Marshal(res)
	if code, b := a.call(t, e, "POST", fmt.Sprintf("%s%d/finish", api.PathRunsPrefix, runID), body); code != 200 {
		t.Fatalf("finish run %d: %d %s", runID, code, b)
	}
}

func runID(t *testing.T, run map[string]any) int64 {
	t.Helper()
	if run == nil {
		t.Fatal("no run handed out")
	}
	return int64(run["id"].(float64))
}

func tapeDetails(key string, v any) json.RawMessage {
	b, _ := json.Marshal(map[string]any{key: v})
	return b
}

// A tape target is bound to a Linux agent, with checked device paths and
// numbers; adding it in the form queues an inventory on that agent, whose
// result fills the catalog and the tape page. Only copy jobs of that agent
// write to it. The catalog tables exist on a fresh database.
func TestTapeTargetAndInventory(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	for _, table := range []string{"tape_media", "tape_sets", "tape_sessions", "tape_waits"} {
		var n int
		if err := e.pool.QueryRow(ctx, `SELECT count(*) FROM `+table).Scan(&n); err != nil {
			t.Fatalf("migration 901: %s: %v", table, err)
		}
	}
	lin := enrollTapeAgent(t, e, "tapehost", "Debian GNU/Linux 13 (trixie)", "amd64")
	win := enrollTapeAgent(t, e, "winhost", "Windows Server 2022 Standard", "amd64")
	arm := enrollTapeAgent(t, e, "pi", "Debian GNU/Linux 13 (trixie)", "arm64")
	good := server.TapeTarget{TapeAgentID: lin.id, TapeDrive: "/dev/nst0", TapeChanger: "/dev/sg3", TapeDriveIndex: 1}
	for name, c := range map[string]func(*server.TapeTarget){
		"no agent":           func(x *server.TapeTarget) { x.TapeAgentID = 0 },
		"windows agent":      func(x *server.TapeTarget) { x.TapeAgentID = win.id },
		"arm agent":          func(x *server.TapeTarget) { x.TapeAgentID = arm.id },
		"rewinding drive":    func(x *server.TapeTarget) { x.TapeDrive = "/dev/st0" },
		"drive with command": func(x *server.TapeTarget) { x.TapeDrive = "/dev/nst0;reboot" },
		"disk as changer":    func(x *server.TapeTarget) { x.TapeChanger = "/dev/sda" },
		"drive index":        func(x *server.TapeTarget) { x.TapeDriveIndex = 300 },
		"block size":         func(x *server.TapeTarget) { x.TapeBlockSize = 100000 },
		"pool name":          func(x *server.TapeTarget) { x.TapePools = []string{"we/ekly"} },
		"mirror relative":    func(x *server.TapeTarget) { x.TapeMirrorDir = "tape" },
		"mirror dots":        func(x *server.TapeTarget) { x.TapeMirrorDir = "/var/lib/../../etc" },
		"mirror in /etc":     func(x *server.TapeTarget) { x.TapeMirrorDir = "/etc/backupzit" },
		"keep sets":          func(x *server.TapeTarget) { x.TapeKeepSets = 5000 },
	} {
		x := good
		c(&x)
		if _, err := e.store.CreateTarget(ctx, server.Target{Name: "bad " + name, Kind: "tape", TapeTarget: x}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}

	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	if _, _, body := admin.do("GET", "/targets", nil); !strings.Contains(body, `value="tape"`) || !strings.Contains(body, "tapehost") {
		t.Error("the storage page offers no tape target with the Linux agent")
	}
	_, loc, _ := admin.do("POST", "/targets", url.Values{"name": {"LTO"}, "kind": {"tape"}, "tape_agent": {fmt.Sprint(lin.id)}, "tape_drive": {"/dev/nst0"},
		"tape_changer": {"/dev/sg3"}, "tape_drive_index": {"0"}, "tape_block_kib": {"256"}, "tape_pools": {"weekly, monthly"}, "tape_keep_sets": {"1"}, "encrypted": {"on"}})
	var tid int64
	if _, err := fmt.Sscanf(loc, "/targets/%d/tape", &tid); err != nil {
		msg, _ := url.QueryUnescape(loc)
		t.Fatalf("tape target not added: %s", msg)
	}
	tg, err := e.store.GetTarget(ctx, tid)
	if err != nil || tg.URL != "tape:///dev/nst0" || tg.TapeAgentID != lin.id || tg.TapeBlockSize != 262144 || strings.Join(tg.TapePools, ",") != "weekly,monthly" || tg.TapeKeepSets != 1 || !tg.Encrypted {
		t.Fatalf("stored target: %+v %v", tg, err)
	}

	// The inventory runs on the agent of the drive, with the tape fields.
	if run := win.poll(t, e); run != nil {
		t.Fatalf("another agent got %v", run)
	}
	run := lin.poll(t, e)
	id := runID(t, run)
	repo, _ := run["repository"].(map[string]any)
	if run["kind"] != api.RunTapeInventory || repo["tape_drive"] != "/dev/nst0" || repo["tape_changer"] != "/dev/sg3" || repo["tape_block_size"] != float64(262144) ||
		repo["tape_pool"] != "weekly" || repo["tape_mirror_dir"] != "/var/lib/backupzit/tape" || repo["tape_drive_index"] != nil || repo["url"] != "tape:///dev/nst0" {
		t.Fatalf("inventory run: %v", run)
	}
	inv := api.TapeInventory{Changer: true, Slots: 8, DriveLoaded: true, Media: []api.TapeMedia{
		{Barcode: "A00001L5", Slot: 1},
		{Barcode: "A00002L5", Slot: 2, Labeled: true, Pool: "weekly", UUID: "1111-aaaa"},
		{Barcode: "FOR001L5", Slot: 3, Labeled: true, Foreign: true},
		{Barcode: "bad barcode!", Slot: 4},
		{Barcode: "A00003L5", InDrive: true, Labeled: true, UUID: "2222-bbbb", SetID: "old-set", Seq: 1},
	}}
	lin.finish(t, e, id, api.RunResult{Status: api.StatusSuccess, Details: tapeDetails("tape_inventory", inv)})
	states := map[string]string{}
	rows, _ := e.pool.Query(ctx, `SELECT barcode, state || '/' || location FROM tape_media WHERE target_id=$1`, tid)
	for rows.Next() {
		var b, s string
		rows.Scan(&b, &s)
		states[b] = s
	}
	rows.Close()
	want := map[string]string{"A00001L5": "blank/slot", "A00002L5": "blank/slot", "FOR001L5": "foreign/slot", "A00003L5": "in_set/drive"}
	if fmt.Sprint(states) != fmt.Sprint(want) {
		t.Errorf("catalog after the inventory: %v, want %v", states, want)
	}
	_, _, body := admin.do("GET", fmt.Sprintf("/targets/%d/tape", tid), nil)
	for _, s := range []string{"A00002L5", "FOR001L5", "8 slots", "Inventory now", "Label a tape"} {
		if !strings.Contains(body, s) {
			t.Errorf("tape page lacks %q", s)
		}
	}
	// A second inventory leaves out tape 1: it left the library.
	if _, loc, _ := admin.do("POST", fmt.Sprintf("/targets/%d/tape/inventory", tid), url.Values{}); !strings.Contains(loc, "msg=") {
		t.Fatalf("inventory now: %s", loc)
	}
	id = runID(t, lin.poll(t, e))
	inv.Media = inv.Media[1:]
	lin.finish(t, e, id, api.RunResult{Status: api.StatusSuccess, Details: tapeDetails("tape_inventory", inv)})
	var loc1 string
	e.pool.QueryRow(ctx, `SELECT location FROM tape_media WHERE barcode='A00001L5'`).Scan(&loc1)
	if loc1 != "offline" {
		t.Errorf("tape no longer in the library: %q", loc1)
	}

	// Labeling: barcode and pool go to the agent; force only for a
	// recyclable tape.
	if _, loc, _ := admin.do("POST", fmt.Sprintf("/targets/%d/tape/label", tid), url.Values{"barcode": {"A00001L5"}, "pool": {"nope"}}); !strings.Contains(loc, "err=") {
		t.Errorf("unknown pool accepted: %s", loc)
	}
	if _, loc, _ := admin.do("POST", fmt.Sprintf("/targets/%d/tape/label", tid), url.Values{"barcode": {"A00001L5"}, "pool": {"monthly"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("label: %s", loc)
	}
	run = lin.poll(t, e)
	if run["kind"] != api.RunTapeLabel || run["tape_barcode"] != "A00001L5" || run["tape_force"] != nil || run["tape_pool"] != "monthly" || run["repository"].(map[string]any)["tape_pool"] != "monthly" {
		t.Fatalf("label run: %v", run)
	}
	lin.finish(t, e, runID(t, run), api.RunResult{Status: api.StatusSuccess, Details: tapeDetails("tape_label", api.TapeMedia{Barcode: "A00001L5", UUID: "3333-cccc", Labeled: true, Pool: "monthly", Slot: 1})})
	var pool, uuid string
	e.pool.QueryRow(ctx, `SELECT pool, uuid FROM tape_media WHERE barcode='A00001L5'`).Scan(&pool, &uuid)
	if pool != "monthly" || uuid != "3333-cccc" {
		t.Errorf("labeled tape: pool %q uuid %q", pool, uuid)
	}

	// Jobs: only copy jobs of the drive's agent write to tape.
	disk, _ := e.store.CreateTarget(ctx, server.Target{Name: "disk", Kind: "local", URL: t.TempDir()})
	if _, err := e.store.CreateJob(ctx, server.Job{AgentID: lin.id, TargetID: tid, Name: "files to tape", Paths: []string{"/etc"}, Enabled: true}); err == nil {
		t.Error("a files job writes to tape")
	}
	src, err := e.store.CreateJob(ctx, server.Job{AgentID: win.id, TargetID: disk, Name: "win files", Paths: []string{`C:\data`}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.CreateJob(ctx, server.Job{Kind: server.JobCopy, AgentID: win.id, TargetID: tid, SourceJobID: &src, Name: "to tape", Enabled: true}); err == nil {
		t.Error("a copy by another agent than the drive's accepted")
	}
}

// Copies to tape: rotation of tape sets (tape_set_id, tape_full_every),
// the session in the catalog, recycling past "keep N sets" with the
// recyclable tapes handed to the next copy; restores read the tapes of the
// set, listed in the restore form, and run on the drive's agent only.
func TestTapeCopyRotationAndRestore(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	lin := enrollTapeAgent(t, e, "tapehost", "Debian GNU/Linux 13 (trixie)", "amd64")
	other := enrollTapeAgent(t, e, "other", "Ubuntu 24.04.1 LTS", "amd64")
	disk, _ := e.store.CreateTarget(ctx, server.Target{Name: "disk", Kind: "local", URL: t.TempDir()})
	tid, err := e.store.CreateTarget(ctx, server.Target{Name: "LTO", Kind: "tape", TapeTarget: server.TapeTarget{TapeAgentID: lin.id, TapeDrive: "/dev/nst0", TapeKeepSets: 1}})
	if err != nil {
		t.Fatal(err)
	}
	src, err := e.store.CreateJob(ctx, server.Job{AgentID: lin.id, TargetID: disk, Name: "etc", Paths: []string{"/etc"}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	cj, err := e.store.CreateJob(ctx, server.Job{Kind: server.JobCopy, AgentID: lin.id, TargetID: tid, SourceJobID: &src, Name: "etc to tape", Enabled: true,
		Options: server.JobOptions{TapeFullEvery: 2}})
	if err != nil {
		t.Fatal(err)
	}
	if j, _ := e.store.GetJob(ctx, cj); j.Options.TapePool != "default" || j.Options.TapeFullEvery != 2 {
		t.Fatalf("tape options: %+v", j.Options)
	}
	copyRun := func(wantSet string, session int, set string, tapes []api.TapeMedia, snap string) (int64, map[string]any) {
		t.Helper()
		if _, err := e.store.QueueBackup(ctx, cj, "manual"); err != nil {
			t.Fatal(err)
		}
		run := lin.poll(t, e)
		id := runID(t, run)
		if got, _ := run["tape_set_id"].(string); run["kind"] != api.KindCopy || got != wantSet || run["tape_full_every"] != float64(2) || run["retention"] != nil {
			t.Fatalf("copy %d: tape_set_id %v (want %q), full every %v, retention %v", session, run["tape_set_id"], wantSet, run["tape_full_every"], run["retention"])
		}
		lin.finish(t, e, id, api.RunResult{Status: api.StatusSuccess, SnapshotID: snap, Details: tapeDetails("tape",
			api.TapeSession{SetID: set, Session: session, Full: session == 1, Tapes: tapes, Records: 10, Bytes: 1 << 30, Snapshots: []string{snap}})})
		return id, run
	}
	t1 := []api.TapeMedia{{Barcode: "A00001L5", UUID: "1111-aaaa", Seq: 1, Labeled: true, Full: true}, {Barcode: "A00002L5", UUID: "2222-bbbb", Seq: 2, Labeled: true}}
	first, run := copyRun("", 1, "set-one", t1, "aaaaaaaa11111111")
	if rec, _ := run["tape_recyclable"].([]any); len(rec) != 0 {
		t.Errorf("recyclable tapes of the first copy: %v", run["tape_recyclable"])
	}
	second, _ := copyRun("set-one", 2, "set-one", t1[1:], "bbbbbbbb22222222")
	// The set has two sessions: the next copy starts a new set, and the old
	// one is recycled (keep 1 set).
	third, _ := copyRun("", 1, "set-two", []api.TapeMedia{{Barcode: "A00003L5", UUID: "3333-cccc", Seq: 1, Labeled: true}}, "cccccccc33333333")
	var state string
	e.pool.QueryRow(ctx, `SELECT state FROM tape_sets WHERE id='set-one'`).Scan(&state)
	if state != "expired" {
		t.Errorf("old set: %s", state)
	}
	for _, r := range []int64{first, second} {
		if run, _ := e.store.GetRun(ctx, r); !run.Expired {
			t.Errorf("restore point %d of the recycled set not expired", r)
		}
	}
	if run, _ := e.store.GetRun(ctx, third); run.Expired {
		t.Error("restore point of the new set expired")
	}
	var recyclable int
	e.pool.QueryRow(ctx, `SELECT count(*) FROM tape_media WHERE target_id=$1 AND state='recyclable'`, tid).Scan(&recyclable)
	if recyclable != 2 {
		t.Errorf("%d recyclable tapes, want 2", recyclable)
	}
	_, run = copyRun("set-two", 2, "set-two", nil, "dddddddd44444444")
	rec := fmt.Sprint(run["tape_recyclable"])
	for _, v := range []string{"uuid:1111-aaaa", "uuid:2222-bbbb"} {
		if !strings.Contains(rec, v) {
			t.Errorf("recyclable tapes %s lack %s", rec, v)
		}
	}
	// Labelled tapes are never named by their barcode alone (review H2).
	if strings.Contains(rec, "A00001L5") || strings.Contains(rec, "A00002L5") {
		t.Errorf("recyclable tapes %s name labelled tapes by barcode", rec)
	}

	// The run page and the restore form name the tapes of the set.
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	_, _, body := admin.do("GET", fmt.Sprintf("/runs/%d", third), nil)
	if !strings.Contains(body, "This backup is on tape") || !strings.Contains(body, "A00003L5") || !strings.Contains(body, "set-two") {
		t.Errorf("run page of a copy on tape: tapes not listed")
	}
	if _, _, body := admin.do("GET", fmt.Sprintf("/targets/%d/tape", tid), nil); !strings.Contains(body, "set-two") || !strings.Contains(body, "recycled") {
		t.Error("tape page lacks the sets")
	}
	// A restore runs on the drive's agent with the set; on another agent it
	// fails with why.
	rid, err := e.store.QueueRestore(ctx, third, lin.id, "/srv/restore", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	run = lin.poll(t, e)
	if runID(t, run) != rid || run["kind"] != api.KindRestore || run["tape_set_id"] != "set-two" || run["repository"].(map[string]any)["tape_drive"] != "/dev/nst0" {
		t.Fatalf("restore run: %v", run)
	}
	lin.finish(t, e, rid, api.RunResult{Status: api.StatusSuccess})
	rid, err = e.store.QueueRestore(ctx, third, other.id, "/srv/restore", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if run := other.poll(t, e); run != nil {
		t.Fatalf("restore from tape handed to another agent: %v", run)
	}
	if r, _ := e.store.GetRun(ctx, rid); r.Status != api.StatusFailed || !strings.Contains(r.Message, "tape drive") {
		t.Errorf("restore on another agent: %s %q", r.Status, r.Message)
	}
	// Tapes restore files and folders only: no system or VM restore, no
	// restore test, no data check.
	for _, kind := range []string{"system", "vm", "image"} {
		if _, loc, _ := admin.do("POST", fmt.Sprintf("/runs/%d/restore", third), url.Values{"kind": {kind}}); !strings.Contains(loc, "err=") || !strings.Contains(loc, "tape") {
			t.Errorf("%s restore from tape: %s", kind, loc)
		}
	}
	if _, err := e.store.QueueRestoreTest(ctx, cj, "manual"); err == nil {
		t.Error("restore test of a tape copy queued")
	}
	if _, err := e.store.QueueRepoCheck(ctx, cj, "manual"); err == nil {
		t.Error("data check of a tape copy queued")
	}
	// Mark recyclable: the whole set, with the password.
	var mid int64
	e.pool.QueryRow(ctx, `SELECT id FROM tape_media WHERE barcode='A00003L5'`).Scan(&mid)
	if _, loc, _ := admin.do("POST", fmt.Sprintf("/targets/%d/tape/media/%d/recycle", tid, mid), url.Values{}); !strings.Contains(loc, "err=") {
		t.Errorf("recycled without the password: %s", loc)
	}
	if _, loc, _ := admin.do("POST", fmt.Sprintf("/targets/%d/tape/media/%d/recycle", tid, mid), url.Values{"reauth_password": {"admin-pass-123"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("recycle: %s", loc)
	}
	if run, _ := e.store.GetRun(ctx, third); !run.Expired {
		t.Error("restore point of the recycled set not expired")
	}
}

// Waiting for a tape: only the run's agent reports and polls it, the
// fields are checked, the run page and the dashboard show it, "Tape
// inserted, continue" answers continue, a cancel answers cancel; with
// four-eyes approval recycling a tape waits for the second user.
func TestTapeWait(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	lin := enrollTapeAgent(t, e, "tapehost", "Debian GNU/Linux 13 (trixie)", "amd64")
	other := enrollTapeAgent(t, e, "other", "Debian GNU/Linux 13 (trixie)", "amd64")
	tid, err := e.store.CreateTarget(ctx, server.Target{Name: "LTO", Kind: "tape", TapeTarget: server.TapeTarget{TapeAgentID: lin.id, TapeDrive: "/dev/nst1"}})
	if err != nil {
		t.Fatal(err)
	}
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	admin.do("POST", fmt.Sprintf("/targets/%d/tape/inventory", tid), url.Values{})
	id := runID(t, lin.poll(t, e))
	path := fmt.Sprintf("%s%d/tape-wait", api.PathRunsPrefix, id)
	wait, _ := json.Marshal(api.TapeWait{RunID: id, Pool: "default", Reason: "blank"})
	if code, _ := other.call(t, e, "POST", path, wait); code != 404 {
		t.Errorf("another agent reported a wait: %d", code)
	}
	if code, _ := other.call(t, e, "GET", path, nil); code != 404 {
		t.Errorf("another agent polled a wait: %d", code)
	}
	for name, w := range map[string]api.TapeWait{
		"reason":       {Pool: "default", Reason: "coffee"},
		"other run":    {RunID: id + 1, Pool: "default", Reason: "blank"},
		"barcode":      {Reason: "tape", WantBarcode: "<script>"},
		"no tape name": {Reason: "tape", WantSeq: 2},
	} {
		b, _ := json.Marshal(w)
		if code, _ := lin.call(t, e, "POST", path, b); code != 400 {
			t.Errorf("%s: %d", name, code)
		}
	}
	if code, _ := lin.call(t, e, "POST", path, bytes.Repeat([]byte(" "), 20<<10)); code != 400 {
		t.Errorf("large body: %d", code)
	}
	tapeWait, _ := json.Marshal(api.TapeWait{RunID: id, Pool: "default", Reason: "tape", WantBarcode: "A00007L5", WantSeq: 2})
	if code, b := lin.call(t, e, "POST", path, tapeWait); code != 200 {
		t.Fatalf("report a wait: %d %s", code, b)
	}
	if code, b := lin.call(t, e, "GET", path, nil); code != 200 || strings.TrimSpace(string(b)) != "{}" {
		t.Errorf("waiting: %d %s", code, b)
	}
	if _, _, body := admin.do("GET", "/", nil); !strings.Contains(body, "Waiting for a tape") || !strings.Contains(body, "insert tape A00007L5 (number 2 of its set)") {
		t.Error("dashboard does not show the wait")
	}
	if _, _, body := admin.do("GET", fmt.Sprintf("/runs/%d", id), nil); !strings.Contains(body, "Tape inserted, continue") {
		t.Error("run page has no continue button")
	}
	viewer := newClient(t, e)
	admin.do("POST", "/users", url.Values{"reauth_password": {"admin-pass-123"}, "username": {"view1"}, "role": {"viewer"}, "password": {"correct-horse-9"}, "password2": {"correct-horse-9"}})
	viewer.login("view1", "correct-horse-9")
	if code, loc, _ := viewer.do("POST", fmt.Sprintf("/runs/%d/tape-continue", id), url.Values{}); code != 403 && !strings.Contains(loc, "err=") {
		t.Errorf("a viewer continued: %d %s", code, loc)
	}
	if _, loc, _ := admin.do("POST", fmt.Sprintf("/runs/%d/tape-continue", id), url.Values{}); !strings.Contains(loc, "msg=") {
		t.Fatalf("continue: %s", loc)
	}
	if _, b := lin.call(t, e, "GET", path, nil); !strings.Contains(string(b), `"continue":true`) {
		t.Errorf("after continue: %s", b)
	}
	// The next tape: waits again, then the run is cancelled.
	if code, _ := lin.call(t, e, "POST", path, wait); code != 200 {
		t.Fatal("second wait")
	}
	if _, _, body := admin.do("GET", "/", nil); !strings.Contains(body, "insert a blank or recyclable tape of pool default") {
		t.Error("dashboard does not show the second wait")
	}
	admin.do("POST", fmt.Sprintf("/runs/%d/cancel", id), url.Values{})
	if _, b := lin.call(t, e, "GET", path, nil); !strings.Contains(string(b), `"cancel":true`) {
		t.Errorf("after cancel: %s", b)
	}
	lin.finish(t, e, id, api.RunResult{Status: api.StatusFailed, Message: "cancelled"})
	var n int
	e.pool.QueryRow(ctx, `SELECT count(*) FROM tape_waits`).Scan(&n)
	if n != 0 {
		t.Errorf("%d waits left after the run", n)
	}

	// Four-eyes: recycling a tape waits for the second user.
	e.pool.Exec(ctx, `INSERT INTO tape_media(target_id, barcode, state) VALUES($1,'A00009L5','full')`, tid)
	var mid int64
	e.pool.QueryRow(ctx, `SELECT id FROM tape_media WHERE barcode='A00009L5'`).Scan(&mid)
	if _, loc, _ := admin.do("POST", "/users", url.Values{"reauth_password": {"admin-pass-123"}, "username": {"admin2"}, "role": {"admin"},
		"password": {"correct-horse-9"}, "password2": {"correct-horse-9"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("admin2: %s", loc)
	}
	admin.do("POST", "/settings/four-eyes", url.Values{"four_eyes": {"on"}})
	if _, loc, _ := admin.do("POST", fmt.Sprintf("/targets/%d/tape/media/%d/recycle", tid, mid), url.Values{"reauth_password": {"admin-pass-123"}}); !strings.Contains(loc, "msg=Waiting") {
		t.Fatalf("not held: %s", loc)
	}
	var st string
	e.pool.QueryRow(ctx, `SELECT state FROM tape_media WHERE id=$1`, mid).Scan(&st)
	if st != "full" {
		t.Errorf("recycled before the approval: %s", st)
	}
	var aid int64
	e.pool.QueryRow(ctx, `SELECT id FROM approvals WHERE status='pending' AND action='tape.recycle'`).Scan(&aid)
	admin2 := newClient(t, e)
	admin2.login("admin2", "correct-horse-9")
	admin2.do("POST", fmt.Sprintf("/approvals/%d/approve", aid), url.Values{"reauth_password": {"correct-horse-9"}})
	e.pool.QueryRow(ctx, `SELECT state FROM tape_media WHERE id=$1`, mid).Scan(&st)
	if st != "recyclable" {
		t.Errorf("after the approval: %s", st)
	}
}
