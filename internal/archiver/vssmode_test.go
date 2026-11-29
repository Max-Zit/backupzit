package archiver

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeSnaps stands for a VSS snapshot set that covers one folder: its
// files are read from a copy, as from a shadow copy device.
type fakeSnaps struct{ from, to string }

func (f fakeSnaps) Map(p string) string {
	if p == f.from || strings.HasPrefix(p, f.from+string(filepath.Separator)) {
		return f.to + p[len(f.from):]
	}
	return p
}
func (f fakeSnaps) Volumes() []string { return []string{"C:"} }
func (f fakeSnaps) Close() error      { return nil }

// useFakeSnapshots makes snapshot creation return snaps and report problem
// for the sources it does not cover.
func useFakeSnapshots(t *testing.T, snaps fakeSnaps, problem string) {
	t.Helper()
	old := makeSnapshots
	t.Cleanup(func() { makeSnapshots = old })
	makeSnapshots = func(_ context.Context, paths []string, _ time.Duration, onErr func(string, error)) snapshotSet {
		for _, p := range paths {
			if snaps.Map(p) == p {
				onErr(p, errors.New(problem))
			}
		}
		return snaps
	}
}

// #90: a job set to "VSS required" fails before it reads anything when a
// source could not be snapshotted; "Automatic" reads it live with a warning
// as before.
func TestVSSRequired(t *testing.T) {
	ctx := context.Background()
	dir := func() string { // as Run sees it (TMP may use forward slashes)
		d, err := filepath.Abs(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	covered, live, shadow := dir(), dir(), dir()
	for _, d := range []string{covered, live} {
		if err := os.WriteFile(filepath.Join(d, "f.txt"), []byte("live "+d), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(shadow, "f.txt"), []byte("from the snapshot"), 0o600); err != nil {
		t.Fatal(err)
	}
	const problem = "VSS_E_PROVIDER_VETO (test)"
	useFakeSnapshots(t, fakeSnaps{from: covered, to: shadow}, problem)

	t.Run("required, a source without snapshot", func(t *testing.T) {
		r := testRepo(t)
		_, err := Run(ctx, r, Options{Paths: []string{covered, live}, NoParent: true, Hostname: "h", VSS: true, VSSRequired: true})
		if err == nil || !strings.Contains(err.Error(), live) || !strings.Contains(err.Error(), problem) || strings.Contains(err.Error(), covered+",") {
			t.Fatalf("error = %v", err)
		}
		if sns, err := r.ListSnapshots(ctx); err != nil || len(sns) != 0 {
			t.Fatalf("a snapshot was saved: %d %v", len(sns), err)
		}
	})
	t.Run("required, all from the snapshot", func(t *testing.T) {
		r := testRepo(t)
		sn, err := Run(ctx, r, Options{Paths: []string{covered}, NoParent: true, Hostname: "h", VSS: true, VSSRequired: true})
		if err != nil || len(sn.Stats.Errors) != 0 {
			t.Fatal(err, sn.Stats.Errors)
		}
		if sn.Stats.Bytes != uint64(len("from the snapshot")) {
			t.Errorf("read %d bytes, not the snapshot's file", sn.Stats.Bytes)
		}
	})
	t.Run("automatic", func(t *testing.T) {
		r := testRepo(t)
		sn, err := Run(ctx, r, Options{Paths: []string{covered, live}, NoParent: true, Hostname: "h", VSS: true})
		if err != nil {
			t.Fatal(err)
		}
		if len(sn.Stats.Errors) != 1 || !strings.Contains(sn.Stats.Errors[0], problem) || sn.ID.IsNull() {
			t.Fatalf("errors %v, saved %v", sn.Stats.Errors, !sn.ID.IsNull())
		}
	})
}
