package server

import (
	"slices"
	"strconv"
	"strings"

	"github.com/max-zit/backupzit/internal/pve"
	"github.com/max-zit/backupzit/internal/vmware"
)

// vmDiskChoice is a disk of a VMware VM job's VM on the job's edit page
// (#152): ticked, the job leaves it out. It is named by its datastore path,
// shown with its controller location, name and size.
type vmDiskChoice struct {
	VM          string
	Key         string
	Label       string
	File        string
	Size        uint64
	Independent bool // never backed up, cannot be chosen
	Left        bool // named exactly by the job
	ByPattern   bool // left out by another entry (a pattern)
}

// maxDiskPicks bounds the ticked disks one form can send.
const maxDiskPicks = 500

// vmDiskChoices lists the disks of the VMs job j backs up, from the host's
// VM list, and the job's "Exclude disks" entries that name none of them
// exactly (the rest, edited as text).
func vmDiskChoices(guests []pve.Guest, j Job) ([]vmDiskChoice, []string) {
	all := len(j.Paths) == 1 && j.Paths[0] == "*"
	var out []vmDiskChoice
	listed := map[string]bool{}
	for _, g := range guests {
		id := strconv.Itoa(g.VMID)
		if all && slices.Contains(j.Excludes, id) || !all && !slices.Contains(j.Paths, id) {
			continue
		}
		for _, d := range g.Disks {
			c := vmDiskChoice{VM: g.Name, Key: d.Key, Label: d.Label, File: d.File, Size: d.Size, Independent: d.Independent}
			for _, e := range j.Options.ExcludeDisks {
				if strings.EqualFold(strings.TrimSpace(e), d.File) {
					c.Left = true
				}
			}
			c.ByPattern = !c.Left && vmware.DiskExcluded(j.Options.ExcludeDisks, d.File)
			// An independent disk cannot be ticked (the form sends no
			// value for it): an entry naming it stays in the text, or a
			// save would drop it without the user seeing (0.73 review L9).
			if !d.Independent {
				listed[strings.ToLower(d.File)] = true
			}
			out = append(out, c)
		}
	}
	var rest []string
	for _, e := range j.Options.ExcludeDisks {
		if !listed[strings.ToLower(strings.TrimSpace(e))] {
			rest = append(rest, e)
		}
	}
	return out, rest
}

// mergeDiskPicks adds the ticked disks to the typed entries, once each.
func mergeDiskPicks(typed, picks []string) []string {
	out := typed
	for _, p := range picks[:min(len(picks), maxDiskPicks)] {
		p = strings.TrimSpace(p)
		if p == "" || slices.ContainsFunc(out, func(e string) bool { return strings.EqualFold(e, p) }) {
			continue
		}
		out = append(out, p)
	}
	return out
}
