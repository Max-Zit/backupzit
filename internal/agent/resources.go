package agent

import (
	"context"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/pve"
)

// resourcesInterval is how often the agent reports its disks and memory
// (#163): every few minutes, not with every poll.
const resourcesInterval = 5 * time.Minute

// resourcesTimeout bounds one collection: a file system that does not
// answer (a hung network mount) must not stop the polls.
var resourcesTimeout = 10 * time.Second

// collectingResources is set while a collection runs; one that hangs is
// not started again until it returns.
var collectingResources atomic.Bool

// resourcesFunc collects the disks and memory (a variable for tests).
var resourcesFunc = collectResources

// resourceReport returns the disks and memory to send with this poll, or
// nil when they were sent recently or could not be read in time.
func (a *Agent) resourceReport() *api.AgentResources {
	a.mu.Lock()
	due := time.Since(a.resourcesAt) >= resourcesInterval
	a.mu.Unlock()
	if !due || !collectingResources.CompareAndSwap(false, true) {
		return nil
	}
	done := make(chan *api.AgentResources, 1)
	go func() {
		r := boundResources(resourcesFunc())
		collectingResources.Store(false) // before the result: the next poll may follow at once
		done <- r
	}()
	t := time.NewTimer(resourcesTimeout)
	defer t.Stop()
	select {
	case r := <-done:
		return r
	case <-t.C:
		return nil
	}
}

// boundResources keeps at most api.MaxAgentDisks disks, the root or system
// drive first, then by mount point.
func boundResources(r *api.AgentResources) *api.AgentResources {
	if r == nil {
		return nil
	}
	slices.SortStableFunc(r.Disks, func(a, b api.DiskSpace) int {
		if (a.Mount == "/") != (b.Mount == "/") {
			if a.Mount == "/" {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Mount, b.Mount)
	})
	if len(r.Disks) > api.MaxAgentDisks {
		r.Disks = r.Disks[:api.MaxAgentDisks]
	}
	slices.SortStableFunc(r.Storages, func(a, b api.StorageSpace) int { return strings.Compare(a.Name, b.Name) })
	if len(r.Storages) > api.MaxAgentStorages {
		r.Storages = r.Storages[:api.MaxAgentStorages]
	}
	return r
}

// pveStoragesTimeout bounds "pvesm status": a storage that does not answer
// (a dead NFS server) must not cost the rest of the report.
var pveStoragesTimeout = 7 * time.Second

// pveStoragesFunc lists the storages of a Proxmox VE host (a variable for
// tests).
var pveStoragesFunc = pve.Storages

// pveHost reports whether this machine is a Proxmox VE node with pvesm (a
// variable for tests).
var pveHost = func() bool {
	if !pve.Available() {
		return false
	}
	_, err := exec.LookPath("pvesm")
	return err == nil
}

// collectPVEStorages lists the active storages of a Proxmox VE host with
// their size and free space (#163): LVM-thin, ZFS pools, Ceph and the like
// have no mount point, so the disks alone do not show where guests go.
// Nil on other machines, in user mode (pvesm needs root), on an error, and
// when pvesm does not answer in time. Only one pvesm runs at a time: while
// one still hangs (a dead NFS/CIFS storage can keep it in uninterruptible
// I/O past its kill), later calls start no new one and report the last
// list instead, so hung processes cannot pile up every few minutes.
func collectPVEStorages() []api.StorageSpace {
	if userMode {
		return nil
	}
	if !pveStoragesBusy.CompareAndSwap(false, true) {
		return pveStoragesLast.Load().([]api.StorageSpace)
	}
	// The goroutine may outlive a timeout: it uses copies, not the variables,
	// and clears the busy flag only when pvesm has really returned.
	isHost, list, limit := pveHost, pveStoragesFunc, pveStoragesTimeout
	done := make(chan []api.StorageSpace, 1)
	go func() {
		// The flag is cleared before the answer is handed over, so a call
		// right after this one starts a new pvesm instead of seeing it busy.
		if !isHost() {
			pveStoragesLast.Store([]api.StorageSpace(nil))
			pveStoragesBusy.Store(false)
			done <- nil
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), limit)
		defer cancel()
		sts, err := list(ctx)
		var s []api.StorageSpace
		if err == nil {
			s = storageSpaces(sts)
		}
		pveStoragesLast.Store(s)
		pveStoragesBusy.Store(false)
		done <- s
	}()
	// pvesm is killed at the timeout, but a child of it that keeps the
	// output open would still hold the call up.
	t := time.NewTimer(limit + time.Second)
	defer t.Stop()
	select {
	case s := <-done:
		return s
	case <-t.C:
		return nil
	}
}

// pveStoragesBusy is set while a pvesm call runs; pveStoragesLast holds the
// list of the last one that returned.
var (
	pveStoragesBusy atomic.Bool
	pveStoragesLast atomic.Value
)

func init() { pveStoragesLast.Store([]api.StorageSpace(nil)) }

// storageSpaces keeps the active storages that have a size, at most
// api.MaxAgentStorages.
func storageSpaces(sts []pve.StorageStatus) []api.StorageSpace {
	var out []api.StorageSpace
	for _, st := range sts {
		if st.Status != "active" || st.Total == 0 {
			continue
		}
		if len(out) >= api.MaxAgentStorages {
			break
		}
		out = append(out, api.StorageSpace{Name: st.Name, Type: st.Type, Total: st.Total, Free: min(st.Avail, st.Total)})
	}
	return out
}

// skipFS are Linux file systems that are not disks of the computer: kernel
// and memory file systems, container layers, snap images, network shares
// (a share that does not answer would hang the report).
var skipFS = map[string]bool{
	"proc": true, "sysfs": true, "devtmpfs": true, "devpts": true, "tmpfs": true, "ramfs": true,
	"cgroup": true, "cgroup2": true, "securityfs": true, "debugfs": true, "tracefs": true,
	"pstore": true, "bpf": true, "configfs": true, "fusectl": true, "mqueue": true,
	"hugetlbfs": true, "binfmt_misc": true, "efivarfs": true, "rpc_pipefs": true, "nsfs": true,
	"selinuxfs": true, "autofs": true, "overlay": true, "squashfs": true, "iso9660": true,
	"fuse.lxcfs": true, "fuse.gvfsd-fuse": true, "fuse.portal": true, "fuse.snapfuse": true,
	"nfs": true, "nfs4": true, "cifs": true, "smb3": true, "smbfs": true, "fuse.sshfs": true,
	"9p": true, "ceph": true, "glusterfs": true, "fuse.glusterfs": true, "nfsd": true,
}

// mountEntry is a line of /proc/self/mountinfo.
type mountEntry struct {
	dev, mount, fstype, source string
}

// diskMounts lists the mount points of the computer's disks from Linux's
// mountinfo: the mount on top of each mount point, without pseudo,
// container, snap and network file systems, each device once (bind
// mounts: its shortest mount point).
func diskMounts(mountinfo string) []string {
	var entries []mountEntry
	idx := map[string]int{}
	for _, line := range strings.Split(mountinfo, "\n") {
		pre, post, ok := strings.Cut(line, " - ")
		f, g := strings.Fields(pre), strings.Fields(post)
		if !ok || len(f) < 5 || len(g) < 2 {
			continue
		}
		e := mountEntry{dev: f[2], mount: unescapeOctal(f[4]), fstype: g[0], source: g[1]}
		if i, ok := idx[e.mount]; ok {
			entries[i] = e // mounted over
			continue
		}
		idx[e.mount] = len(entries)
		entries = append(entries, e)
	}
	byDev := map[string]string{}
	var order []string
	for _, e := range entries {
		if skipFS[e.fstype] || strings.HasPrefix(e.source, "/dev/loop") || pseudoPlace(e.mount) || pveMount(e) {
			continue
		}
		cur, ok := byDev[e.dev]
		if !ok {
			order = append(order, e.dev)
		}
		if !ok || len(e.mount) < len(cur) {
			byDev[e.dev] = e.mount
		}
	}
	out := make([]string, 0, len(order))
	for _, d := range order {
		out = append(out, byDev[d])
	}
	return out
}

// pseudoPlace: mounts below these folders are not disks of the computer.
func pseudoPlace(mount string) bool {
	for _, p := range []string{"/snap/", "/proc/", "/sys/", "/run/", "/dev/"} {
		if strings.HasPrefix(mount, p) {
			return true
		}
	}
	return false
}

// pveMount: Proxmox VE mounts that are not disks of the host (#163) — the
// cluster file system pmxcfs at /etc/pve, the ZFS datasets of containers
// (subvol-<vmid>-disk-N, basevol-* of templates; a host with many
// containers would otherwise fill the list) and container root file
// systems mounted below /var/lib/lxc. Generally, a FUSE file system with
// no type name of its own ("fuse" from /dev/fuse, like pmxcfs) is skipped;
// FUSE disks name themselves (ntfs-3g: fuseblk, mergerfs: fuse.mergerfs).
func pveMount(e mountEntry) bool {
	if e.mount == "/etc/pve" || (e.fstype == "fuse" && e.source == "/dev/fuse") || strings.HasPrefix(e.mount, "/var/lib/lxc/") {
		return true
	}
	if e.fstype == "zfs" {
		_, ds, _ := strings.Cut(e.source, "/")
		b := ds[strings.LastIndexByte(ds, '/')+1:]
		return ds != "" && (strings.HasPrefix(b, "subvol-") || strings.HasPrefix(b, "basevol-"))
	}
	return false
}

// unescapeOctal decodes the octal escapes of mountinfo (\040 for a space).
func unescapeOctal(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// memInfo reads MemTotal and MemAvailable (kB) from Linux's /proc/meminfo.
func memInfo(meminfo string) (total, avail uint64) {
	for _, line := range strings.Split(meminfo, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		n, err := strconv.ParseUint(f[1], 10, 64)
		if err != nil || n > 1<<50 {
			continue
		}
		switch f[0] {
		case "MemTotal:":
			total = n << 10
		case "MemAvailable:":
			avail = n << 10
		}
	}
	return total, avail
}
