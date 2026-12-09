package vmware

import (
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/repo"
)

// An independent disk warns once: when the previous restore point of the
// VM did not record it as left out for being independent (0.73 review M3).
func TestNewIndependent(t *testing.T) {
	ind := func(key, p string) repo.ExcludedDisk {
		return repo.ExcludedDisk{Key: key, Path: p, Reason: ReasonIndependent}
	}
	g := repo.Guest{Name: "sql1", ExcludedDisks: []repo.ExcludedDisk{
		ind("scsi0:1", "[ds1] sql1/sql1_1.vmdk"),
		{Key: "scsi0:2", Path: "[ds1] sql1/sql1_2.vmdk"}, // excluded by the job
	}}
	for _, c := range []struct {
		name    string
		prev    repo.Guest
		hadPrev bool
		exclude []string
		warns   int
	}{
		{"first backup of the VM", repo.Guest{}, false, nil, 1},
		{"read before 0.73", repo.Guest{Disks: []repo.GuestDisk{{Key: "scsi0:1"}}}, true, nil, 1},
		{"excluded by the job before", repo.Guest{ExcludedDisks: []repo.ExcludedDisk{{Key: "scsi0:1", Path: "[ds1] sql1/sql1_1.vmdk"}}}, true, nil, 1},
		{"already independent", repo.Guest{ExcludedDisks: []repo.ExcludedDisk{ind("scsi0:1", "[DS1] sql1/SQL1_1.vmdk")}}, true, nil, 0},
		{"another disk was independent", repo.Guest{ExcludedDisks: []repo.ExcludedDisk{ind("scsi0:1", "[ds1] sql1/old.vmdk")}}, true, nil, 1},
		{"named in Exclude disks", repo.Guest{}, false, []string{"sql1_1.vmdk"}, 0},
	} {
		w := newIndependent(g, c.prev, c.hadPrev, c.exclude)
		if len(w) != c.warns {
			t.Errorf("%s: %d warnings %v, want %d", c.name, len(w), w, c.warns)
			continue
		}
		if c.warns == 1 && !strings.Contains(w[0], "disk scsi0:1 ([ds1] sql1/sql1_1.vmdk) of VM sql1 is independent and is not backed up") {
			t.Errorf("%s: %q", c.name, w[0])
		}
	}
}
