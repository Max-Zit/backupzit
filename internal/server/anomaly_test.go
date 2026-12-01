package server

import (
	"testing"

	"github.com/max-zit/backupzit/internal/anomaly"
	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/repo"
)

func TestDetectAnomaly(t *testing.T) {
	normal := repo.SnapshotStats{Files: 1000, FilesChanged: 10, FilesNew: 2, BytesAdded: 20 << 20, BytesStored: 8 << 20}
	hist := []repo.SnapshotStats{normal, normal, normal}
	if r := detectAnomaly(api.KindBackup, normal, hist); len(r) != 0 {
		t.Errorf("normal backup flagged: %v", r)
	}
	if r := detectAnomaly(api.KindBackup, normal, hist[:2]); len(r) != 0 {
		t.Error("flagged without enough history")
	}
	encrypted := repo.SnapshotStats{Files: 1000, FilesChanged: 950, BytesAdded: 900 << 20, BytesStored: 899 << 20}
	if r := detectAnomaly(api.KindBackup, encrypted, hist); len(r) < 2 {
		t.Errorf("ransomware not detected: %v", r)
	}
	deleted := repo.SnapshotStats{Files: 400, FilesChanged: 1, BytesAdded: 1 << 20, BytesStored: 1 << 19}
	if r := detectAnomaly(api.KindBackup, deleted, hist); len(r) != 1 {
		t.Errorf("mass deletion not detected: %v", r)
	}
	img := repo.SnapshotStats{BytesAdded: 30 << 30, BytesStored: 30 << 30}
	if r := detectAnomaly(api.KindImageBackup, img, hist); len(r) == 0 {
		t.Error("image data spike not detected")
	}
}

// #111: the first backup after a job grew is not flagged for its new data or
// new files; encrypted (changed, incompressible) data still is.
func TestDetectAnomalyScopeGrew(t *testing.T) {
	grew := anomaly.Options{ScopeGrew: true}
	vmHist := []repo.SnapshotStats{{BytesAdded: 345 << 20, BytesStored: 200 << 20}, {BytesAdded: 300 << 20, BytesStored: 180 << 20}, {BytesAdded: 400 << 20, BytesStored: 230 << 20}}
	addedVMs := repo.SnapshotStats{BytesAdded: 28 << 30, BytesStored: 15 << 30}
	if r := detectAnomaly(api.KindVMBackup, addedVMs, vmHist); len(r) != 1 {
		t.Fatalf("without the option the new VMs' data is flagged: %v", r)
	}
	if r := anomaly.DetectWith(api.KindVMBackup, addedVMs, vmHist, grew); len(r) != 0 {
		t.Errorf("VMs added to the job flagged: %v", r)
	}
	encrypted := repo.SnapshotStats{BytesAdded: 28 << 30, BytesStored: 28 << 30}
	if r := anomaly.DetectWith(api.KindVMBackup, encrypted, vmHist, grew); len(r) == 0 {
		t.Error("incompressible new data not flagged after the job grew")
	}
	normal := repo.SnapshotStats{Files: 1000, FilesChanged: 10, FilesNew: 2, BytesAdded: 20 << 20, BytesStored: 8 << 20}
	hist := []repo.SnapshotStats{normal, normal, normal}
	folderAdded := repo.SnapshotStats{Files: 5000, FilesChanged: 12, FilesNew: 4000, BytesAdded: 3 << 30, BytesStored: 1 << 30}
	if r := anomaly.DetectWith(api.KindBackup, folderAdded, hist, grew); len(r) != 0 {
		t.Errorf("folder added to the job flagged: %v", r)
	}
	ransom := repo.SnapshotStats{Files: 1000, FilesChanged: 950, BytesAdded: 900 << 20, BytesStored: 899 << 20}
	if r := anomaly.DetectWith(api.KindBackup, ransom, hist, grew); len(r) < 2 {
		t.Errorf("changed and incompressible files not flagged after the job grew: %v", r)
	}
	if !anomaly.NewGuests([]string{"101", "102"}, []string{"101", "102", "103"}) || anomaly.NewGuests([]string{"101", "102"}, []string{"102"}) || anomaly.NewGuests(nil, []string{"101"}) {
		t.Error("NewGuests")
	}
}

func TestScopeGrew(t *testing.T) {
	for _, c := range []struct {
		name     string
		old, cur Job
		want     bool
	}{
		{"same", Job{Kind: JobFiles, Paths: []string{"/a"}}, Job{Kind: JobFiles, Paths: []string{"/a"}}, false},
		{"folder added", Job{Kind: JobFiles, Paths: []string{"/a"}}, Job{Kind: JobFiles, Paths: []string{"/a", "/b"}}, true},
		{"folder removed", Job{Kind: JobFiles, Paths: []string{"/a", "/b"}}, Job{Kind: JobFiles, Paths: []string{"/a"}}, false},
		{"VMs added", Job{Kind: JobVM, Paths: []string{"100"}}, Job{Kind: JobVM, Paths: []string{"100", "101"}}, true},
		{"list to all VMs", Job{Kind: JobVM, Paths: []string{"100"}}, Job{Kind: JobVM, Paths: []string{"*"}}, true},
		{"exclusion removed", Job{Kind: JobVM, Paths: []string{"*"}, Excludes: []string{"102"}}, Job{Kind: JobVM, Paths: []string{"*"}}, true},
		{"exclusion added", Job{Kind: JobFiles, Paths: []string{"/a"}}, Job{Kind: JobFiles, Paths: []string{"/a"}, Excludes: []string{"*.tmp"}}, false},
		{"VM disk taken back", Job{Kind: JobVM, Paths: []string{"*"}, Options: JobOptions{ExcludeDisks: []string{"data.vhdx"}}}, Job{Kind: JobVM, Paths: []string{"*"}}, true},
		{"one database to all", Job{Kind: JobSQL, Paths: []string{"shop"}}, Job{Kind: JobSQL}, true},
	} {
		if got := scopeGrew(c.old, c.cur); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}
