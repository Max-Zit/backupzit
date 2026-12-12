package agent

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/archiver"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/fsutil"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/tape"
)

// fakeTapeWaiter plays the operator: a blank tape is inserted, or the tape
// asked for is put back into the drive.
type fakeTapeWaiter struct {
	mu    sync.Mutex
	drive *tape.FakeDrive
	tapes []*tape.FakeTape
	waits []api.TapeWait
}

func (w *fakeTapeWaiter) Wait(ctx context.Context, tw api.TapeWait) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.waits = append(w.waits, tw)
	if tw.Reason == tape.WantBlank {
		t := tape.NewFakeTape(fmt.Sprintf("BZ%04dL5", len(w.tapes)+1), 3<<20, 256<<10)
		w.tapes = append(w.tapes, t)
		w.drive.Remove()
		w.drive.Insert(t)
		return nil
	}
	for _, t := range w.tapes {
		if lb, _, err := tape.ReadLabel(tape.NewFakeDrive(t)); err == nil && lb.Seq == tw.WantSeq && (tw.WantUUID == "" || lb.UUID == tw.WantUUID) {
			w.drive.Remove()
			w.drive.Insert(t)
			return nil
		}
	}
	return errors.New("the operator has no such tape")
}

func writeRandom(t *testing.T, path string, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	_, _ = rand.Read(b)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return b
}

func backupInto(t *testing.T, repoDir, src string) {
	t.Helper()
	ctx := context.Background()
	be, err := backend.OpenLocal(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Open(ctx, be, repo.Password("src"))
	if errors.Is(err, repo.ErrNotInitialized) {
		r, err = repo.Init(ctx, be, repo.Password("src"))
	}
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := archiver.Run(ctx, r, archiver.Options{Paths: []string{src}, Version: "test", Tags: []string{jobTag(1)}, NoParent: true}); err != nil {
		t.Fatal(err)
	}
}

func useFakeTape(t *testing.T, d *tape.FakeDrive) {
	old := openTapeDevices
	openTapeDevices = func(api.Repository) (tape.Drive, tape.Changer, error) { return d.Reopen(), nil, nil }
	t.Cleanup(func() { openTapeDevices = old })
}

func tapeDetails(t *testing.T, res api.RunResult, key string, v any) {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal(res.Details, &m); err != nil {
		t.Fatalf("details %s: %v", res.Details, err)
	}
	if err := json.Unmarshal(m[key], v); err != nil {
		t.Fatalf("details[%s]: %v", key, err)
	}
}

func TestCopyToTapeAndRestore(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	src := filepath.Join(base, "src")
	files := map[string][]byte{}
	files["a/one.txt"] = writeRandom(t, filepath.Join(src, "a", "one.txt"), 1000)
	files["a/b/two.bin"] = writeRandom(t, filepath.Join(src, "a", "b", "two.bin"), 300<<10)
	files["c/three.bin"] = writeRandom(t, filepath.Join(src, "c", "three.bin"), 4<<20)
	srcRepo := filepath.Join(base, "srcrepo")
	backupInto(t, srcRepo, src)

	d := tape.NewFakeDrive(nil)
	w := &fakeTapeWaiter{drive: d}
	useFakeTape(t, d)
	a := &Agent{log: slog.New(slog.DiscardHandler), client: &Client{cfg: &Config{}}, tapeWait: w}
	root := filepath.Join(base, "tape")
	target := api.Repository{URL: "tape:", TapeDrive: "/dev/nst0", TapePool: "weekly", TapeBlockSize: tape.MinBlockSize, TapeMirrorDir: root, Password: "copy-key"}
	run := api.Run{ID: 11, Kind: api.KindCopy, JobID: 2, Source: &api.Repository{URL: srcRepo, Password: "src"}, SourceTag: jobTag(1), Repository: target}

	res := a.copyRun(ctx, run)
	if res.Status != api.StatusSuccess {
		t.Fatalf("copy 1: %s %s", res.Status, res.Message)
	}
	var ts api.TapeSession
	tapeDetails(t, res, "tape", &ts)
	if !ts.Full || ts.Session != 1 || len(ts.Tapes) < 2 || len(ts.Snapshots) != 1 || ts.SetID == "" {
		t.Fatalf("session 1: %+v (%s)", ts, res.Message)
	}
	if len(w.waits) < 2 || w.waits[0].Reason != "blank" || w.waits[0].Pool != "weekly" || w.waits[0].RunID != 11 {
		t.Fatalf("waits: %+v", w.waits)
	}

	// Incremental: one file changed.
	files["a/one.txt"] = writeRandom(t, filepath.Join(src, "a", "one.txt"), 2000)
	backupInto(t, srcRepo, src)
	run.ID, run.TapeSetID = 12, ts.SetID
	res = a.copyRun(ctx, run)
	if res.Status != api.StatusSuccess {
		t.Fatalf("copy 2: %s %s", res.Status, res.Message)
	}
	var ts2 api.TapeSession
	tapeDetails(t, res, "tape", &ts2)
	if ts2.Full || ts2.Session != 2 || ts2.SetID != ts.SetID || len(ts2.Snapshots) != 1 {
		t.Fatalf("session 2: %+v", ts2)
	}
	if ts2.Bytes > 1<<20 {
		t.Fatalf("session 2 wrote %d bytes: not incremental", ts2.Bytes)
	}
	latest := res.SnapshotID

	// Restore one file, then a folder; the tapes are out of the drive and
	// asked for.
	d.Remove()
	waits := len(w.waits)
	restore := func(id int64, include string) string {
		dir := filepath.Join(base, fmt.Sprintf("restore-%d", id))
		rr := a.restore(ctx, api.Run{ID: id, Kind: api.KindRestore, Repository: target, TapeSetID: ts.SetID, SnapshotID: latest,
			Includes: []string{include}, RestoreTarget: dir})
		if rr.Status != api.StatusSuccess {
			t.Fatalf("restore %s: %s %s", include, rr.Status, rr.Message)
		}
		return dir
	}
	at := func(dir, rel string) string {
		comps, err := fsutil.ParseSnapshotPath(filepath.Join(src, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatal(err)
		}
		return filepath.Join(append([]string{dir}, comps...)...)
	}
	dir := restore(21, filepath.Join(src, "a", "b", "two.bin"))
	if got, err := os.ReadFile(at(dir, "a/b/two.bin")); err != nil || !bytes.Equal(got, files["a/b/two.bin"]) {
		t.Fatalf("restored file: %v", err)
	}
	if _, err := os.Stat(at(dir, "c/three.bin")); err == nil {
		t.Fatal("a file outside the selection was restored")
	}
	if len(w.waits) == waits || w.waits[waits].Reason != "tape" {
		t.Fatalf("restore did not ask for its tape: %+v", w.waits[waits:])
	}
	dir = restore(22, filepath.Join(src, "c"))
	if got, err := os.ReadFile(at(dir, "c/three.bin")); err != nil || !bytes.Equal(got, files["c/three.bin"]) {
		t.Fatalf("restored folder: %v", err)
	}
	dir = restore(23, filepath.Join(src, "a"))
	if got, err := os.ReadFile(at(dir, "a/one.txt")); err != nil || !bytes.Equal(got, files["a/one.txt"]) {
		t.Fatalf("restored changed file: %v", err)
	}
	if left, _ := filepath.Glob(filepath.Join(root, ts.SetID, "staging-*")); len(left) != 0 {
		t.Fatalf("staging folders left: %v", left)
	}

	// Inventory of the standalone drive reads the label of its tape.
	ir := a.tapeInventory(ctx, api.Run{ID: 30, Kind: api.RunTapeInventory, Repository: target})
	var inv api.TapeInventory
	tapeDetails(t, ir, "tape_inventory", &inv)
	if ir.Status != api.StatusSuccess || inv.Changer || !inv.DriveLoaded || len(inv.Media) != 1 || !inv.Media[0].Labeled || inv.Media[0].SetID != ts.SetID {
		t.Fatalf("inventory: %s %+v", ir.Message, inv)
	}

	// Labelling: a tape of the set only with force.
	lr := a.tapeLabel(ctx, api.Run{ID: 31, Kind: api.RunTapeLabel, Repository: target, TapeBarcode: "BZ0099L5"})
	if lr.Status != api.StatusFailed {
		t.Fatalf("a tape of a set was labelled without force: %s", lr.Message)
	}
	d.Remove()
	d.Insert(tape.NewFakeTape("", 3<<20, 0))
	lr = a.tapeLabel(ctx, api.Run{ID: 32, Kind: api.RunTapeLabel, Repository: target, TapeBarcode: "BZ0099L5"})
	var tm api.TapeMedia
	tapeDetails(t, lr, "tape_label", &tm)
	if lr.Status != api.StatusSuccess || !tm.Labeled || tm.Pool != "weekly" || tm.UUID == "" {
		t.Fatalf("label: %s %+v", lr.Message, tm)
	}
}

func TestTapeNeedsLinux(t *testing.T) {
	if runtime.GOOS == "linux" {
		t.Skip("tape devices are supported here")
	}
	a := &Agent{log: slog.New(slog.DiscardHandler), client: &Client{cfg: &Config{}}}
	res := a.tapeInventory(context.Background(), api.Run{ID: 1, Repository: api.Repository{URL: "tape:", TapeDrive: "/dev/nst0", TapeMirrorDir: t.TempDir()}})
	if res.Status != api.StatusFailed || !strings.Contains(res.Message, "Linux agent") {
		t.Fatalf("%s %s", res.Status, res.Message)
	}
}

func TestConsoleTapeWaiter(t *testing.T) {
	var mu sync.Mutex
	var posted api.TapeWait
	polls := 0
	answer := tapeWaitAnswer{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/agent/runs/5/tape-wait" || r.Header.Get("Authorization") != "Bearer u:s" {
			http.Error(w, `{"error":"bad"}`, http.StatusBadRequest)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case http.MethodPost:
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &posted)
			w.WriteHeader(http.StatusNoContent)
		case http.MethodGet:
			polls++
			if polls == 3 {
				_ = json.NewEncoder(w).Encode(answer)
				return
			}
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer srv.Close()
	c := &Client{cfg: &Config{ServerURL: srv.URL, AgentUUID: "u", Secret: "s"}, http: srv.Client()}
	wt := &consoleTapeWaiter{c: c, interval: time.Millisecond, timeout: time.Minute}
	tw := api.TapeWait{RunID: 5, Pool: "weekly", WantSeq: 2, WantBarcode: "BZ0002L5", Reason: "tape"}
	answer.Continue = true
	if err := wt.Wait(context.Background(), tw); err != nil {
		t.Fatal(err)
	}
	if posted != tw || polls != 3 {
		t.Fatalf("posted %+v, %d polls", posted, polls)
	}
	polls, answer = 0, tapeWaitAnswer{Cancel: true}
	if err := wt.Wait(context.Background(), tw); err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Fatalf("cancel: %v", err)
	}
	polls, answer = 0, tapeWaitAnswer{}
	wt.timeout = 20 * time.Millisecond
	if err := wt.Wait(context.Background(), tw); err == nil || !strings.Contains(err.Error(), "within") {
		t.Fatalf("timeout: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := wt.Wait(ctx, tw); err == nil {
		t.Fatal("a cancelled run kept waiting")
	}
}
