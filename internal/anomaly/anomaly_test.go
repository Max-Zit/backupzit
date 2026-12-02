package anomaly

import (
	"reflect"
	"testing"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/repo"
)

const mb = 1 << 20

func TestChecked(t *testing.T) {
	for _, kind := range []string{api.KindBackup, api.KindImageBackup, api.KindSystemBackup, api.KindVMBackup} {
		if !Checked(kind) {
			t.Errorf("%s is not checked", kind)
		}
	}
	for _, kind := range []string{api.KindRestore, api.KindSQLBackup, "check", ""} {
		if Checked(kind) {
			t.Errorf("%s is checked", kind)
		}
	}
}

func TestNewGuests(t *testing.T) {
	if NewGuests(nil, []string{"web"}) {
		t.Error("no known guests: nothing is new")
	}
	if !NewGuests([]string{"web", "db"}, []string{"web", "db", "evil"}) {
		t.Error("a new guest was not reported")
	}
	if NewGuests([]string{"web", "db"}, []string{"db", "web"}) {
		t.Error("the same guests in another order are not new")
	}
	if NewGuests([]string{"web"}, nil) {
		t.Error("no guests at all are not new")
	}
}

// stableHistory is a job whose backups always add little and change few
// files: 10 000 files, 1 % of them new or changed, 100 MiB added, 40 MiB
// stored.
func stableHistory(n int) []repo.SnapshotStats {
	var out []repo.SnapshotStats
	for range n {
		out = append(out, repo.SnapshotStats{Files: 10000, FilesNew: 50, FilesChanged: 50,
			BytesAdded: 100 * mb, BytesStored: 40 * mb})
	}
	return out
}

func TestDetectQuiet(t *testing.T) {
	cur := repo.SnapshotStats{Files: 10000, FilesNew: 50, FilesChanged: 50, BytesAdded: 100 * mb, BytesStored: 40 * mb}
	if r := Detect(api.KindBackup, cur, stableHistory(MinHistory)); r != nil {
		t.Errorf("a quiet backup looks suspicious: %v", r)
	}
	if r := Detect(api.KindBackup, cur, stableHistory(MinHistory-1)); r != nil {
		t.Errorf("history below MinHistory looks suspicious: %v", r)
	}
}

func TestDetectMassChange(t *testing.T) {
	cur := repo.SnapshotStats{Files: 10000, FilesNew: 2000, FilesChanged: 2000, BytesAdded: 100 * mb, BytesStored: 40 * mb}
	want := []string{"4000 files (40 %) changed or new — usually 1.0 %"}
	if got := Detect(api.KindBackup, cur, stableHistory(MinHistory)); !reflect.DeepEqual(got, want) {
		t.Errorf("mass change: got %v, want %v", got, want)
	}
	// Just below the ratio threshold: nothing.
	cur.FilesNew, cur.FilesChanged = 1250, 1250
	if r := Detect(api.KindBackup, cur, stableHistory(MinHistory)); len(r) != 0 {
		t.Errorf("25 %% of 10 000 flagged: %v", r)
	}
}

func TestDetectScopeGrewCountsOnlyChanged(t *testing.T) {
	// #111: folders were added, so 4 000 new files are expected; they are
	// not counted, and the run is quiet.
	cur := repo.SnapshotStats{Files: 12000, FilesNew: 4000, FilesChanged: 0, BytesAdded: 500 * mb, BytesStored: 200 * mb}
	if r := DetectWith(api.KindBackup, cur, stableHistory(MinHistory), Options{ScopeGrew: true}); len(r) != 0 {
		t.Errorf("a job whose scope grew flagged for its new files: %v", r)
	}
	// Without the option the same run is flagged for its new files.
	if r := Detect(api.KindBackup, cur, stableHistory(MinHistory)); len(r) != 1 {
		t.Errorf("the same run without the option was not flagged: %v", r)
	}
	// A drop of the file count still counts (something vanished).
	cur.Files, cur.FilesChanged = 6000, 0
	want := "the number of files dropped from 10000 to 6000"
	if r := DetectWith(api.KindBackup, cur, stableHistory(MinHistory), Options{ScopeGrew: true}); len(r) != 1 || r[0] != want {
		t.Errorf("dropped files: got %v, want %q", r, want)
	}
}

func TestDetectNoCompression(t *testing.T) {
	hist := stableHistory(MinHistory)
	cur := repo.SnapshotStats{Files: 10000, FilesNew: 50, FilesChanged: 50,
		BytesAdded: 200 * mb, BytesStored: 196 * mb}
	want := []string{"new data does not compress (98 % vs. usually 40 %) — typical for encrypted files"}
	if got := Detect(api.KindBackup, cur, hist); !reflect.DeepEqual(got, want) {
		t.Errorf("no compression: got %v, want %v", got, want)
	}
	// Compresses as usual: nothing.
	cur.BytesStored = 80 * mb
	if r := Detect(api.KindBackup, cur, hist); len(r) != 0 {
		t.Errorf("normal compression flagged: %v", r)
	}
}

func TestDetectHugeAdded(t *testing.T) {
	hist := stableHistory(MinHistory)
	cur := repo.SnapshotStats{Files: 10000, FilesNew: 50, FilesChanged: 50,
		BytesAdded: 3 << 30, BytesStored: 1200 * mb}
	if r := Detect(api.KindBackup, cur, hist); len(r) != 1 {
		t.Errorf("3 GiB of new data over a 100 MiB history: %v", r)
	}
	// #111: a job whose scope grew may add a lot once.
	if r := DetectWith(api.KindBackup, cur, hist, Options{ScopeGrew: true}); len(r) != 0 {
		t.Errorf("3 GiB of new data flagged although the scope grew: %v", r)
	}
	// Under 1 GiB nothing is said about the volume, however much it is
	// over the usual; normal compression keeps the other rule quiet too.
	cur.BytesAdded, cur.BytesStored = 900*mb, 360*mb
	if r := Detect(api.KindBackup, cur, hist); len(r) != 0 {
		t.Errorf("900 MiB of new data flagged: %v", r)
	}
}
