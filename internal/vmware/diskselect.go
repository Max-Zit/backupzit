package vmware

import (
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/max-zit/backupzit/internal/repo"
)

// Reasons of repo.ExcludedDisk for VMware disks that are not backed up.
const (
	// ReasonIndependent: the disk is independent; vSphere does not snapshot
	// it, so the backup leaves it out by itself.
	ReasonIndependent = "independent"
)

// baseFile is the disk's base file: the file itself, or for a delta of
// the VM's own snapshots the base disk at the end of its chain.
func (d Disk) baseFile() string {
	if d.Delta && d.Base != "" {
		return d.Base
	}
	return d.File
}

// DiskExcluded reports whether one of the job's "Exclude disks" entries
// names a VMware disk file "[datastore] folder/name.vmdk" (#152). An entry
// is the full datastore path (as the job page's choice of disks stores it),
// a path in any datastore (folder/name.vmdk, folder/*_1.vmdk) or a file name
// pattern (name_1.vmdk, *_1.vmdk). Case is ignored; * and ? are wildcards
// within one folder level.
func DiskExcluded(patterns []string, file string) bool {
	f, err := parseDSPath(file)
	if err != nil {
		return false
	}
	ds, rel := strings.ToLower(f.DS), strings.ToLower(f.Path)
	base := path.Base(rel)
	match := func(p, target string) bool {
		ok, err := path.Match(p, target)
		return ok || (err != nil && p == target)
	}
	for _, p := range patterns {
		p = strings.ToLower(strings.TrimSpace(p))
		switch {
		case p == "":
		case strings.HasPrefix(p, "["):
			e, err := parseDSPath(p)
			if err == nil && e.DS == ds && match(e.Path, rel) {
				return true
			}
		case strings.Contains(p, "/"):
			if match(p, rel) {
				return true
			}
		case match(p, base):
			return true
		}
	}
	return false
}

// leftOut lists the disks of v the backup leaves out, by device key:
// independent disks (vSphere does not snapshot them) and those the job
// excludes. A disk both independent and excluded counts as independent.
func leftOut(v VM, exclude []string) map[int32]repo.ExcludedDisk {
	out := map[int32]repo.ExcludedDisk{}
	for _, d := range v.Disks {
		switch {
		case d.Independent():
			out[d.DevKey] = repo.ExcludedDisk{Key: d.Key, Path: d.baseFile(), Reason: ReasonIndependent}
		case DiskExcluded(exclude, d.File) || (d.Base != "" && DiskExcluded(exclude, d.Base)):
			out[d.DevKey] = repo.ExcludedDisk{Key: d.Key, Path: d.baseFile()}
		}
	}
	return out
}

// checkLeftOut refuses a VM of which no disk would be backed up.
func checkLeftOut(v VM, left map[int32]repo.ExcludedDisk) error {
	if len(v.Disks) == 0 || len(left) < len(v.Disks) {
		return nil
	}
	for _, d := range left {
		if d.Reason != ReasonIndependent {
			return errors.New("every disk of the VM is excluded by the job (Exclude disks) or independent; the VM was not backed up")
		}
	}
	return errors.New("every disk of the VM is independent, and vSphere does not snapshot independent disks; the VM was not backed up (change a disk to dependent mode to back it up)")
}

// recordLeftOut notes the disks left out in the run log and in the guest
// (in the order of the VM's disks), so the run page shows them and an
// in-place restore knows they were not in the backup.
func recordLeftOut(g *repo.Guest, v VM, left map[int32]repo.ExcludedDisk, log func(string, ...any)) {
	keys := make([]int32, 0, len(left))
	seen := map[int32]bool{}
	for _, d := range v.Disks {
		if _, ok := left[d.DevKey]; ok {
			keys, seen[d.DevKey] = append(keys, d.DevKey), true
		}
	}
	var rest []int32 // only in the backup's snapshot
	for k := range left {
		if !seen[k] {
			rest = append(rest, k)
		}
	}
	slices.Sort(rest)
	for _, k := range append(keys, rest...) {
		x := left[k]
		g.ExcludedDisks = append(g.ExcludedDisks, x)
		if x.Reason == ReasonIndependent {
			log(fmt.Sprintf("disk %s (independent) not backed up: vSphere does not snapshot independent disks", x.Key), "vm", v.Name, "file", x.Path)
		} else {
			log(fmt.Sprintf("disk %s excluded by the job", x.Key), "vm", v.Name, "file", x.Path)
		}
	}
}

// newIndependent returns one warning per independent disk of the guest g
// just backed up that its previous restore point (prev, when hadPrev) did
// not already record as left out for being independent (0.73 review M3):
// a disk that was read before 0.73, or that became independent, would
// otherwise drop out of the backups with a green run. Later runs only
// note it (recordLeftOut). A disk the job's Exclude disks names is left
// out on purpose: no warning.
func newIndependent(g, prev repo.Guest, hadPrev bool, exclude []string) []string {
	var out []string
	for _, x := range g.ExcludedDisks {
		if x.Reason != ReasonIndependent || DiskExcluded(exclude, x.Path) {
			continue
		}
		known := hadPrev && slices.ContainsFunc(prev.ExcludedDisks, func(p repo.ExcludedDisk) bool {
			if p.Reason != ReasonIndependent {
				return false
			}
			if p.Path != "" && x.Path != "" {
				return strings.EqualFold(p.Path, x.Path)
			}
			return strings.EqualFold(p.Key, x.Key)
		})
		if !known {
			out = append(out, fmt.Sprintf("disk %s (%s) of VM %s is independent and is not backed up: vSphere does not snapshot independent disks; set it to dependent to back it up, or leave it out of the job (Exclude disks) to silence this",
				x.Key, x.Path, g.Name))
		}
	}
	return out
}

// backedUpSize is the capacity of the disks of v a backup reads.
func backedUpSize(v VM, exclude []string) uint64 {
	left := leftOut(v, exclude)
	var n uint64
	for _, d := range v.Disks {
		if _, ok := left[d.DevKey]; !ok {
			n += d.Capacity
		}
	}
	return n
}

// leftOutNote describes for a restore why a disk is not in the backup.
func leftOutNote(x repo.ExcludedDisk) string {
	if x.Reason == ReasonIndependent {
		return "an independent disk, which vSphere does not snapshot"
	}
	return "excluded by the job"
}
