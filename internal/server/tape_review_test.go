package server_test

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"testing"
	"time"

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

// tapeCopyLab is a tape target with a copy job of the drive's agent.
type tapeCopyLab struct {
	e      *env
	lin    tapeTestAgent
	target int64
	job    int64
}

func newTapeCopyLab(t *testing.T, keep int) *tapeCopyLab {
	t.Helper()
	e := setup(t)
	ctx := e.ctx
	lin := enrollTapeAgent(t, e, "tapehost", "Debian GNU/Linux 13 (trixie)", "amd64")
	disk, _ := e.store.CreateTarget(ctx, server.Target{Name: "disk", Kind: "local", URL: t.TempDir()})
	tid, err := e.store.CreateTarget(ctx, server.Target{Name: "LTO", Kind: "tape", TapeTarget: server.TapeTarget{TapeAgentID: lin.id, TapeDrive: "/dev/nst0", TapeChanger: "/dev/sg3", TapeKeepSets: keep}})
	if err != nil {
		t.Fatal(err)
	}
	src, err := e.store.CreateJob(ctx, server.Job{AgentID: lin.id, TargetID: disk, Name: "etc", Paths: []string{"/etc"}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	cj, err := e.store.CreateJob(ctx, server.Job{Kind: server.JobCopy, AgentID: lin.id, TargetID: tid, SourceJobID: &src, Name: "etc to tape", Enabled: true,
		Options: server.JobOptions{TapeFullEvery: 5}})
	if err != nil {
		t.Fatal(err)
	}
	return &tapeCopyLab{e: e, lin: lin, target: tid, job: cj}
}

// copy runs the copy job; the agent reports session x.
func (l *tapeCopyLab) copy(t *testing.T, x api.TapeSession, snap string) (int64, map[string]any) {
	t.Helper()
	if _, err := l.e.store.QueueBackup(l.e.ctx, l.job, "manual"); err != nil {
		t.Fatal(err)
	}
	run := l.lin.poll(t, l.e)
	id := runID(t, run)
	x.Snapshots = []string{snap}
	l.lin.finish(t, l.e, id, api.RunResult{Status: api.StatusSuccess, SnapshotID: snap, Details: tapeDetails("tape", x)})
	return id, run
}

// Review M4: a tape whose label and barcode have two rows in the catalog
// (labelled on a standalone drive, found in the library before its label
// was read; or a cartridge relabelled) is merged; the session is never lost.
func TestTapeSessionMergesMediaRows(t *testing.T) {
	l := newTapeCopyLab(t, 2)
	ctx, pool := l.e.ctx, l.e.pool
	if _, err := pool.Exec(ctx, `INSERT INTO tape_media(target_id, barcode, uuid, state) VALUES
		($1,'','1111-aaaa','blank'), ($1,'A00001L5','','blank'), ($1,'A00002L5','9999-old','recyclable'), ($1,'','2222-bbbb','blank')`, l.target); err != nil {
		t.Fatal(err)
	}
	id, _ := l.copy(t, api.TapeSession{SetID: "set-one", Session: 1, Full: true, Records: 3, Bytes: 100, Tapes: []api.TapeMedia{
		{Barcode: "A00001L5", UUID: "1111-aaaa", Seq: 1, Labeled: true, Full: true},
		{Barcode: "A00002L5", UUID: "2222-bbbb", Seq: 2, Labeled: true},
	}}, "aaaaaaaa11111111")
	var n int
	pool.QueryRow(ctx, `SELECT count(*) FROM tape_sessions WHERE run_id=$1`, id).Scan(&n)
	if n != 1 {
		t.Fatal("the session was not recorded")
	}
	rows, _ := pool.Query(ctx, `SELECT barcode || '/' || uuid || '/' || state || '/' || set_id FROM tape_media WHERE target_id=$1 ORDER BY barcode, uuid`, l.target)
	var got []string
	for rows.Next() {
		var s string
		rows.Scan(&s)
		got = append(got, s)
	}
	rows.Close()
	want := []string{"/9999-old/recyclable/", "A00001L5/1111-aaaa/full/set-one", "A00002L5/2222-bbbb/in_set/set-one"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("catalog: %v, want %v", got, want)
	}
}

// Review M2: an inventory changes the state of a tape of a set only by
// what the agent read: a tape it did not read (a slot tape unknown to it,
// an unreadable label) stays in its set; one read blank becomes blank.
func TestTapeInventoryKeepsUnreadTapes(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	lin := enrollTapeAgent(t, e, "tapehost", "Debian GNU/Linux 13 (trixie)", "amd64")
	tid, err := e.store.CreateTarget(ctx, server.Target{Name: "LTO", Kind: "tape", TapeTarget: server.TapeTarget{TapeAgentID: lin.id, TapeDrive: "/dev/nst0", TapeChanger: "/dev/sg3"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(ctx, `INSERT INTO tape_media(target_id, barcode, uuid, set_id, seq, state) VALUES
		($1,'A00001L5','1111-aaaa','set-one',1,'full'), ($1,'A00002L5','2222-bbbb','set-one',2,'in_set'), ($1,'A00003L5','3333-cccc','set-one',3,'in_set'),
		($1,'A00004L5','4444-dddd','set-one',4,'in_set')`, tid); err != nil {
		t.Fatal(err)
	}
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	admin.do("POST", fmt.Sprintf("/targets/%d/tape/inventory", tid), url.Values{})
	id := runID(t, lin.poll(t, e))
	lin.finish(t, e, id, api.RunResult{Status: api.StatusSuccess, Details: tapeDetails("tape_inventory", api.TapeInventory{Changer: true, Slots: 8, DriveLoaded: true, Media: []api.TapeMedia{
		{Barcode: "A00001L5", Slot: 1},                                   // never read by this agent
		{Barcode: "A00002L5", InDrive: true},                             // label not readable
		{Barcode: "A00003L5", Slot: 3, Blank: true},                      // read: blank
		{Barcode: "A00004L5", Slot: 4, Labeled: true, UUID: "5555-eeee"}, // labelled again for a pool
	}})})
	got := map[string]string{}
	rows, _ := e.pool.Query(ctx, `SELECT barcode, state || '/' || set_id FROM tape_media WHERE target_id=$1`, tid)
	for rows.Next() {
		var b, s string
		rows.Scan(&b, &s)
		got[b] = s
	}
	rows.Close()
	want := map[string]string{"A00001L5": "full/set-one", "A00002L5": "in_set/set-one", "A00003L5": "blank/", "A00004L5": "blank/"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("after the inventory: %v, want %v", got, want)
	}
}

// Review L5: looking at the tape page recycles nothing; the scheduler
// recycles sets whose restore points all expired.
func TestTapeRetentionNotOnPageView(t *testing.T) {
	l := newTapeCopyLab(t, 5)
	ctx, pool := l.e.ctx, l.e.pool
	first, _ := l.copy(t, api.TapeSession{SetID: "set-one", Session: 1, Full: true, Tapes: []api.TapeMedia{{Barcode: "A00001L5", UUID: "1111-aaaa", Seq: 1, Labeled: true}}}, "aaaaaaaa11111111")
	l.copy(t, api.TapeSession{SetID: "set-two", Session: 1, Full: true, Tapes: []api.TapeMedia{{Barcode: "A00002L5", UUID: "2222-bbbb", Seq: 1, Labeled: true}}}, "bbbbbbbb22222222")
	if _, err := pool.Exec(ctx, `UPDATE runs SET expired=true WHERE id=$1`, first); err != nil {
		t.Fatal(err)
	}
	state := func() string {
		var s string
		pool.QueryRow(ctx, `SELECT state FROM tape_sets WHERE id='set-one'`).Scan(&s)
		return s
	}
	admin := newClient(t, l.e)
	admin.login("admin", "admin-pass-123")
	if code, _, _ := admin.do("GET", fmt.Sprintf("/targets/%d/tape", l.target), nil); code != 200 {
		t.Fatalf("tape page: %d", code)
	}
	if s := state(); s != "closed" {
		t.Fatalf("set recycled by a page view: %s", s)
	}
	server.NewScheduler(l.e.store, slog.New(slog.DiscardHandler)).Tick(ctx, time.Now())
	if s := state(); s != "expired" {
		t.Fatalf("set after the scheduler: %s", s)
	}
	// Review L1: the next copy names the sets the console keeps, so the
	// agent removes the mirror of the recycled one.
	_, run := l.copy(t, api.TapeSession{SetID: "set-two", Session: 2, Tapes: []api.TapeMedia{{Barcode: "A00002L5", UUID: "2222-bbbb", Seq: 1, Labeled: true}}}, "cccccccc33333333")
	if run["tape_prune_mirrors"] != true || fmt.Sprint(run["tape_live_sets"]) != "[set-two]" {
		t.Errorf("copy run: prune %v, live sets %v", run["tape_prune_mirrors"], run["tape_live_sets"])
	}
}

// Review L2: an approved recycling acts on the set the requester saw; a
// tape in another set by then is not recycled.
func TestTapeRecycleApprovalSameSet(t *testing.T) {
	l := newTapeCopyLab(t, 5)
	ctx, pool := l.e.ctx, l.e.pool
	l.copy(t, api.TapeSession{SetID: "set-one", Session: 1, Full: true, Tapes: []api.TapeMedia{{Barcode: "A00001L5", UUID: "1111-aaaa", Seq: 1, Labeled: true}}}, "aaaaaaaa11111111")
	l.copy(t, api.TapeSession{SetID: "set-two", Session: 1, Full: true, Tapes: []api.TapeMedia{{Barcode: "A00002L5", UUID: "2222-bbbb", Seq: 1, Labeled: true}}}, "bbbbbbbb22222222")
	admin := newClient(t, l.e)
	admin.login("admin", "admin-pass-123")
	if _, loc, _ := admin.do("POST", "/users", url.Values{"reauth_password": {"admin-pass-123"}, "username": {"admin2"}, "role": {"admin"},
		"password": {"correct-horse-9"}, "password2": {"correct-horse-9"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("admin2: %s", loc)
	}
	admin.do("POST", "/settings/four-eyes", url.Values{"four_eyes": {"on"}})
	var mid int64
	pool.QueryRow(ctx, `SELECT id FROM tape_media WHERE barcode='A00001L5'`).Scan(&mid)
	if _, loc, _ := admin.do("POST", fmt.Sprintf("/targets/%d/tape/media/%d/recycle", l.target, mid), url.Values{"reauth_password": {"admin-pass-123"}}); !strings.Contains(loc, "msg=Waiting") {
		t.Fatalf("not held: %s", loc)
	}
	// Meanwhile the tape went into set two (it was relabelled for it).
	if _, err := pool.Exec(ctx, `UPDATE tape_media SET set_id='set-two', seq=2 WHERE id=$1`, mid); err != nil {
		t.Fatal(err)
	}
	var aid int64
	pool.QueryRow(ctx, `SELECT id FROM approvals WHERE status='pending' AND action='tape.recycle'`).Scan(&aid)
	if aid == 0 {
		t.Fatal("no approval request")
	}
	admin2 := newClient(t, l.e)
	admin2.login("admin2", "correct-horse-9")
	admin2.do("POST", fmt.Sprintf("/approvals/%d/approve", aid), url.Values{"reauth_password": {"correct-horse-9"}})
	var st, two string
	pool.QueryRow(ctx, `SELECT state FROM tape_media WHERE id=$1`, mid).Scan(&st)
	pool.QueryRow(ctx, `SELECT state FROM tape_sets WHERE id='set-two'`).Scan(&two)
	if st == "recyclable" || two == "expired" {
		t.Fatalf("recycled the set the tape is in now: tape %s, set two %s", st, two)
	}
}

// Review L3: the same wait reported again is not a new one (the alert
// channels were told once); reports of a run are capped.
func TestTapeWaitNotifiedOnce(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	lin := enrollTapeAgent(t, e, "tapehost", "Debian GNU/Linux 13 (trixie)", "amd64")
	tid, err := e.store.CreateTarget(ctx, server.Target{Name: "LTO", Kind: "tape", TapeTarget: server.TapeTarget{TapeAgentID: lin.id, TapeDrive: "/dev/nst1"}})
	if err != nil {
		t.Fatal(err)
	}
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	admin.do("POST", fmt.Sprintf("/targets/%d/tape/inventory", tid), url.Values{})
	id := runID(t, lin.poll(t, e))
	path := fmt.Sprintf("%s%d/tape-wait", api.PathRunsPrefix, id)
	blank, _ := json.Marshal(api.TapeWait{RunID: id, Pool: "default", Reason: "blank"})
	other, _ := json.Marshal(api.TapeWait{RunID: id, Pool: "default", Reason: "tape", WantBarcode: "A00007L5", WantSeq: 2})
	post := func(b []byte) int {
		code, _ := lin.call(t, e, "POST", path, b)
		return code
	}
	notified := func() bool {
		var n bool
		e.pool.QueryRow(ctx, `SELECT notified FROM tape_waits WHERE run_id=$1`, id).Scan(&n)
		return n
	}
	if post(blank) != 200 {
		t.Fatal("first report")
	}
	e.pool.Exec(ctx, `UPDATE tape_waits SET notified=true WHERE run_id=$1`, id)
	if post(blank) != 200 || !notified() {
		t.Error("the same wait reported again is notified again")
	}
	if post(other) != 200 || notified() {
		t.Error("another wait is not notified")
	}
	codes := map[int]int{}
	for range 30 {
		codes[post(blank)]++
	}
	if codes[429] == 0 {
		t.Errorf("reports not capped: %v", codes)
	}
}

// Review M1: one library of an agent is one tape target; one drive may
// have several targets (one encrypted, one not; #124) when their pools
// differ.
func TestTapeTargetOnePerLibrary(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	lin := enrollTapeAgent(t, e, "tapehost", "Debian GNU/Linux 13 (trixie)", "amd64")
	lin2 := enrollTapeAgent(t, e, "tapehost2", "Debian GNU/Linux 13 (trixie)", "amd64")
	mk := func(name string, agent int64, drive, changer string, idx int, pools ...string) error {
		_, err := e.store.CreateTarget(ctx, server.Target{Name: name, Kind: "tape", TapeTarget: server.TapeTarget{TapeAgentID: agent, TapeDrive: drive, TapeChanger: changer, TapeDriveIndex: idx, TapePools: pools}})
		return err
	}
	if err := mk("lib", lin.id, "/dev/nst0", "/dev/sg3", 0); err != nil {
		t.Fatal(err)
	}
	if err := mk("standalone", lin.id, "/dev/nst2", "", 0); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		err  error
		want string
	}{
		"same changer, other drive": {mk("lib2", lin.id, "/dev/nst1", "/dev/sg3", 1, "other"), "already uses"},
		"same drive, no changer":    {mk("lib3", lin.id, "/dev/nst0", "", 0, "other"), "already uses"},
		"same drive, same pool":     {mk("standalone2", lin.id, "/dev/nst2", "", 0), "other pool names"},
	} {
		if c.err == nil || !strings.Contains(c.err.Error(), c.want) {
			t.Errorf("%s: %v", name, c.err)
		}
	}
	if err := mk("standalone encrypted", lin.id, "/dev/nst2", "", 0, "enc-weekly"); err != nil {
		t.Errorf("the same drive with other pools: %v", err)
	}
	if err := mk("lib encrypted", lin.id, "/dev/nst0", "/dev/sg3", 0, "enc"); err != nil {
		t.Errorf("the same library drive with other pools: %v", err)
	}
	if err := mk("other agent", lin2.id, "/dev/nst0", "/dev/sg3", 0); err != nil {
		t.Errorf("the same devices on another agent: %v", err)
	}
}

// Two targets on one drive (#124): the inventory of one never lists the
// tapes of the other target's pools, so it cannot recycle or take them.
func TestTapeInventorySkipsOtherTargetsTapes(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	lin := enrollTapeAgent(t, e, "tapehost", "Debian GNU/Linux 13 (trixie)", "amd64")
	plain, err := e.store.CreateTarget(ctx, server.Target{Name: "plain", Kind: "tape", TapeTarget: server.TapeTarget{TapeAgentID: lin.id, TapeDrive: "/dev/nst0", TapePools: []string{"weekly"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.CreateTarget(ctx, server.Target{Name: "encrypted", Kind: "tape", Encrypted: true, TapeTarget: server.TapeTarget{TapeAgentID: lin.id, TapeDrive: "/dev/nst0", TapePools: []string{"enc"}}}); err != nil {
		t.Fatal(err)
	}
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	admin.do("POST", fmt.Sprintf("/targets/%d/tape/inventory", plain), url.Values{})
	id := runID(t, lin.poll(t, e))
	lin.finish(t, e, id, api.RunResult{Status: api.StatusSuccess, Details: tapeDetails("tape_inventory", api.TapeInventory{DriveLoaded: true, Media: []api.TapeMedia{
		{Barcode: "E00001L5", InDrive: true, Labeled: true, UUID: "9999-eeee", Pool: "enc", SetID: "set-enc", Seq: 1},
	}})})
	var n int
	e.pool.QueryRow(ctx, `SELECT count(*) FROM tape_media WHERE target_id=$1`, plain).Scan(&n)
	if n != 0 {
		t.Errorf("the other target's tape is in this target's catalog (%d rows)", n)
	}
}
