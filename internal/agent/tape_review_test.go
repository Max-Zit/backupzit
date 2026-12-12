package agent

import (
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/tape"
)

// tapeOfSet writes session 1 of a new set on tp and returns its label.
func tapeOfSet(t *testing.T, tp *tape.FakeTape) *tape.Label {
	t.Helper()
	ctx := context.Background()
	d := tape.NewFakeDrive(tp)
	w, err := tape.NewTapeWriter(ctx, tape.WriterConfig{BlockSize: tape.MinBlockSize, Pool: "weekly", SetID: tape.NewUUID(),
		Key: []byte("0123456789abcdef0123456789abcdef"), Session: 1, Full: true}, d, tp.Barcode, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := w.Finish(ctx); err != nil {
		t.Fatal(err)
	}
	lb, _, err := tape.ReadLabel(d)
	if err != nil {
		t.Fatal(err)
	}
	return lb
}

// Review H3: a forced labeling overwrites only the tape the console let go:
// the label UUID must match; a standalone drive without one refuses; with
// a changer a tape without a label is taken by its barcode, a labelled one
// is not.
func TestTapeLabelForceOnlyExpectedTape(t *testing.T) {
	ctx := context.Background()
	a := &Agent{log: slog.New(slog.DiscardHandler), client: &Client{cfg: &Config{}}}
	rs := api.Repository{URL: "tape:", TapeDrive: "/dev/nst0", TapePool: "weekly", TapeBlockSize: tape.MinBlockSize, TapeMirrorDir: t.TempDir()}
	label := func(force bool, barcode, expect string) api.RunResult {
		return a.tapeLabel(ctx, api.Run{ID: 3, Kind: api.RunTapeLabel, Repository: rs, TapeBarcode: barcode, TapePool: "weekly", TapeForce: force, TapeExpectUUID: expect})
	}
	tp := tape.NewFakeTape("BZ0001L5", 3<<20, 256<<10)
	old := tapeOfSet(t, tp)
	d := tape.NewFakeDrive(tp)
	useFakeTape(t, d)
	unchanged := func(what string) {
		t.Helper()
		if lb, _, err := tape.ReadLabel(tape.NewFakeDrive(tp)); err != nil || lb.UUID != old.UUID {
			t.Fatalf("%s: the tape was overwritten", what)
		}
	}
	if res := label(true, "BZ0001L5", "another-uuid"); res.Status != api.StatusFailed || !strings.Contains(res.Message, "not the recyclable tape") {
		t.Fatalf("other label: %s %s", res.Status, res.Message)
	}
	unchanged("other label")
	if res := label(true, "BZ0001L5", ""); res.Status != api.StatusFailed || !strings.Contains(res.Message, "not overwritten") {
		t.Fatalf("standalone without a label to compare: %s %s", res.Status, res.Message)
	}
	unchanged("standalone")
	if res := label(false, "BZ0001L5", ""); res.Status != api.StatusFailed {
		t.Fatalf("without force: %s", res.Status)
	}
	unchanged("without force")
	if res := label(true, "BZ0001L5", old.UUID); res.Status != api.StatusSuccess {
		t.Fatalf("expected tape: %s", res.Message)
	}
	if lb, _, err := tape.ReadLabel(tape.NewFakeDrive(tp)); err != nil || lb.SetID != "" || lb.UUID == old.UUID {
		t.Fatalf("relabelled: %+v %v", lb, err)
	}

	// A changer: a tape with data of another program is overwritten by its
	// barcode; a tape with a BackupZit label is not, without its UUID.
	foreign := tape.NewFakeTape("FOR001L5", 3<<20, 256<<10)
	fd := tape.NewFakeDrive(foreign)
	_ = fd.WriteBlock(make([]byte, tape.MinBlockSize))
	_ = fd.WriteFilemarks(1)
	labelled := tape.NewFakeTape("BZ0002L5", 3<<20, 256<<10)
	old2 := tapeOfSet(t, labelled)
	cd := tape.NewFakeDrive(nil)
	ch := tape.NewFakeChanger([]*tape.FakeTape{foreign, labelled, nil}, cd)
	prev := openTapeDevices
	openTapeDevices = func(api.Repository) (tape.Drive, tape.Changer, error) { return cd.Reopen(), ch, nil }
	t.Cleanup(func() { openTapeDevices = prev })
	rs.TapeChanger = "/dev/sg3"
	if res := label(true, "BZ0002L5", ""); res.Status != api.StatusFailed {
		t.Fatalf("labelled tape by barcode: %s", res.Status)
	}
	if lb, _, err := tape.ReadLabel(tape.NewFakeDrive(labelled)); err != nil || lb.UUID != old2.UUID {
		t.Fatal("the labelled tape was overwritten")
	}
	if res := label(true, "FOR001L5", ""); res.Status != api.StatusSuccess {
		t.Fatalf("foreign tape by barcode: %s", res.Message)
	}
	if lb, _, err := tape.ReadLabel(tape.NewFakeDrive(foreign)); err != nil || lb.Barcode != "FOR001L5" {
		t.Fatalf("foreign tape not labelled: %v", err)
	}
}
