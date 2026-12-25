package imaging

import (
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/repo"
)

func TestGoneDisks(t *testing.T) {
	a := repo.DiskImage{Number: 0, Serial: "A1", GPTDiskID: "{aa}", Size: 100}
	b := repo.DiskImage{Number: 1, Serial: "B2", GPTDiskID: "{bb}", Size: 200}
	old := repo.DiskImage{Number: 2, MBRSignature: 7, Size: 300} // no serial number
	t0 := time.Now()
	sns := []*repo.Snapshot{
		{Time: t0.Add(-2 * time.Hour), Tags: []string{"image", "run:1", "job:5"}, Images: []repo.DiskImage{a}},
		{Time: t0.Add(-time.Hour), Tags: []string{"image", "run:2", "job:5"}, Images: []repo.DiskImage{a, b, old}},
		{Time: t0, Tags: []string{"image", "run:3", "job:6"}, Images: []repo.DiskImage{a}},
	}
	prev := previousImage(sns, []string{"run:9", "job:5"})
	if prev != sns[1] {
		t.Fatal("previous backup of the job")
	}
	if previousImage(sns, []string{"x"}) != nil || GoneDisks(nil, AllDisksChoice{}, nil) != nil {
		t.Error("a backup outside a job has no previous one")
	}
	// Larger now, another number, a new partition table: the same disk.
	d := func(serial, gpt string, mbr uint32, size uint64) *Disk {
		return &Disk{Number: 9, Serial: serial, GPTDiskID: gpt, MBRSignature: mbr, Size: size}
	}
	all := AllDisksChoice{Disks: []*Disk{d("A1", "{aa}", 0, 150), d("B2", "{new}", 0, 200), d("", "", 7, 300)}}
	if g := GoneDisks(prev, all, nil); len(g) != 0 {
		t.Errorf("nothing is gone: %+v", g)
	}
	one := AllDisksChoice{Disks: []*Disk{d("A1", "{aa}", 0, 100)}}
	if g := GoneDisks(prev, one, nil); len(g) != 2 || g[0].Serial != "B2" || g[1].MBRSignature != 7 {
		t.Errorf("gone: %+v", g)
	}
	// Left out by the job, connected or not.
	if g := GoneDisks(prev, one, []DiskKey{{Serial: "B2"}, {MBRSignature: 7}}); len(g) != 0 {
		t.Errorf("left out disks count as gone: %+v", g)
	}
}

// Every backup without the disk records it, for 90 days: with only the first
// one naming it, retention let the last backup of the disk go right after
// that one (0.82 review).
func TestGoneDiskIsHeldForNinetyDays(t *testing.T) {
	a, b := repo.DiskImage{Serial: "A1"}, repo.DiskImage{Serial: "B2"}
	now := time.Now()
	present := AllDisksChoice{Disks: []*Disk{{Serial: "A1"}}}
	var sns []*repo.Snapshot
	for day := 100; day > 0; day-- {
		at := now.AddDate(0, 0, -day)
		sn := &repo.Snapshot{ID: repo.Hash([]byte{byte(day)}), Time: at, Tags: []string{"job:5"}, Images: []repo.DiskImage{a}}
		if day > 98 {
			sn.Images = append(sn.Images, b)
		} else {
			sn.Stats.Missing = goneKeys(jobImages(sns, []string{"job:5"}, nil), present, nil, at)
		}
		sns = append(sns, sn)
		remove, _, _ := repo.RetentionPlan(sns, repo.RetentionPolicy{KeepLast: 5}, nil)
		drop := map[repo.ID]bool{}
		for _, x := range remove {
			drop[x.ID] = true
		}
		var left []*repo.Snapshot
		for _, x := range sns {
			if !drop[x.ID] {
				left = append(left, x)
			}
		}
		sns = left
		holds := len(sns[0].Images) == 2
		if day > 15 && !holds {
			t.Fatalf("the last backup of the disk is gone %d days after it", 99-day)
		}
		if day == 1 && holds {
			t.Error("still held after 90 days")
		}
	}
	foreign := func(*repo.Snapshot) bool { return true }
	if len(jobImages(sns, []string{"job:5"}, foreign)) != 0 {
		t.Error("another console's backups count")
	}
}
