package sysbackup

import (
	"slices"
	"strconv"
	"strings"

	"github.com/max-zit/backupzit/internal/repo"
)

// physicalVolume is a physical volume as the metadata of its volume group
// (vgcfgbackup) describes it.
type physicalVolume struct {
	id   string
	need uint64 // bytes up to the end of its last extent (0: not known)
}

// physicalVolumes reads the physical volumes from the metadata of a volume
// group.
func physicalVolumes(config string) []physicalVolume {
	var out []physicalVolume
	var path []string
	var extent, start, count uint64
	pv := ""
	for _, l := range strings.Split(config, "\n") {
		if !strings.Contains(l, `"`) { // comments hold free text; a description may hold "#"
			l, _, _ = strings.Cut(l, "#")
		}
		l = strings.TrimSpace(l)
		if name, ok := strings.CutSuffix(l, "{"); ok {
			path = append(path, strings.TrimSpace(name))
			pv, start, count = "", 0, 0
			continue
		}
		if l == "}" {
			if len(path) == 3 && path[1] == "physical_volumes" && pv != "" {
				p := physicalVolume{id: pv}
				// Sizes are in sectors of 512 bytes. Limits keep a changed backup
				// from overflowing.
				if extent > 0 && extent < 1<<32 && count < 1<<32 && start < 1<<32 && count < 1<<54/extent {
					p.need = (start + count*extent) * 512
				}
				out = append(out, p)
			}
			if len(path) > 0 {
				path = path[:len(path)-1]
			}
			continue
		}
		k, v, ok := strings.Cut(l, "=")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		num := func() uint64 { n, _ := strconv.ParseUint(v, 10, 64); return n }
		switch {
		case len(path) == 1 && k == "extent_size":
			extent = num()
		case len(path) != 3 || path[1] != "physical_volumes":
		case k == "id":
			if q := strings.Split(v, `"`); len(q) == 3 {
				pv = q[1]
			}
		case k == "pe_start":
			start = num()
		case k == "pe_count":
			count = num()
		}
	}
	return out
}

// missingVolumes tells how many physical volumes of a volume group are on none
// of the partitions. Such a group cannot be created again.
func missingVolumes(vg repo.SystemVG, parts []repo.SystemPartition) int {
	n := 0
	for _, pv := range physicalVolumes(vg.Config) {
		if !slices.ContainsFunc(parts, func(p repo.SystemPartition) bool { return p.Content == "lvm" && p.PVUUID == pv.id }) {
			n++
		}
	}
	return n
}

// uniqueFS drops file systems named twice: a volume that lies on two partitions
// is listed below each of them, and backups before 0.85 recorded both.
func uniqueFS(list []repo.SystemFS) []repo.SystemFS {
	var out []repo.SystemFS
	for _, fs := range list {
		if !slices.ContainsFunc(out, func(o repo.SystemFS) bool { return o.Device == fs.Device }) {
			out = append(out, fs)
		}
	}
	return out
}
