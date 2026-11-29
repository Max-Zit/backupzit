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

// fakeSnaps reads the paths below covered from a "snapshot" (the same
// folder: only Map's answer matters).
type fakeSnaps struct{ covered string }

func (f fakeSnaps) Map(p string) string {
	if strings.HasPrefix(p, f.covered) {
		return p + string(filepath.Separator) + "."
	}
	return p
}
func (f fakeSnaps) Volumes() []string { return []string{f.covered} }
func (f fakeSnaps) Close() error      { return nil }

// #90: a job that requires snapshots fails, without a backup, when a
// source cannot be read from one; by default that source is read live.
func TestRequiredSnapshots(t *testing.T) {
	inSnap, live := t.TempDir(), t.TempDir()
	for _, d := range []string{inSnap, live} {
		if err := os.WriteFile(filepath.Join(d, "f.txt"), []byte("data"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	orig := makeSnapshots
	t.Cleanup(func() { makeSnapshots = orig })
	makeSnapshots = func(_ context.Context, paths []string, _ time.Duration, onErr func(string, error)) snapshotSet {
		for _, p := range paths {
			if p == live {
				onErr(p, errors.New("VSS snapshot failed: VSS_E_PROVIDER_VETO"))
			}
		}
		return fakeSnaps{covered: inSnap}
	}
	ctx := context.Background()

	t.Run("required, every source in a snapshot", func(t *testing.T) {
		sn, err := Run(ctx, testRepo(t), Options{Paths: []string{inSnap}, VSS: true, VSSRequired: true})
		if err != nil || sn.ID.IsNull() {
			t.Fatalf("backup: %v", err)
		}
	})
	t.Run("required, a source read live", func(t *testing.T) {
		r := testRepo(t)
		_, err := Run(ctx, r, Options{Paths: []string{inSnap, live}, VSS: true, VSSRequired: true})
		if err == nil || !strings.Contains(err.Error(), "requires snapshots") || !strings.Contains(err.Error(), live) || !strings.Contains(err.Error(), "VSS_E_PROVIDER_VETO") {
			t.Fatalf("want the run to fail naming %s and why, got %v", live, err)
		}
		if ids, err := r.ListSnapshots(ctx); err != nil || len(ids) != 0 {
			t.Fatalf("a snapshot was saved: %v, %v", ids, err)
		}
	})
	t.Run("automatic reads it live with a warning", func(t *testing.T) {
		sn, err := Run(ctx, testRepo(t), Options{Paths: []string{inSnap, live}, VSS: true})
		if err != nil || sn.ID.IsNull() {
			t.Fatalf("backup: %v", err)
		}
		if len(sn.Stats.Errors) == 0 || !strings.Contains(strings.Join(sn.Stats.Errors, " "), "VSS_E_PROVIDER_VETO") {
			t.Fatalf("no warning: %v", sn.Stats.Errors)
		}
	})
}
