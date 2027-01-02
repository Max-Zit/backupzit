package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/imaging"
	"github.com/max-zit/backupzit/internal/instantnfs"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/vmware"
)

// Instant recovery on VMware ESXi: the proxy agent (Linux) serves the VMs
// over NFS from esxiInstantDir; each running VM has a configuration file in
// vms/ and a directory in export/.

const esxiInstantUnit = "backupzit-esxi-nfs"

// The folder of the instant VMs is the agent's own (S19). Before 0.71 it
// was in /var/lib/backupzit, which belongs to the console's service user
// when the console runs on the same machine: that user could plant VM files
// and configurations there for the agent (root) to read and remove. VMs
// that run from the old folder at the update are served and finished from
// it as long as the folder is root's own; the next instant VM after them
// uses the new folder (the NFS server stops with the last VM).
var (
	esxiInstantDir       = filepath.Join(stateDir(), "instant-esxi")
	esxiInstantDirBefore = "/var/lib/backupzit/instant-esxi"
)

// esxiBase is the folder the instant VMs are kept in now.
func esxiBase() string {
	if rootOwnedDir(esxiInstantDirBefore) {
		if files, _ := filepath.Glob(filepath.Join(esxiInstantDirBefore, "vms", "*.json")); len(files) > 0 {
			return esxiInstantDirBefore
		}
	}
	return esxiInstantDir
}

// validInstantDir tells whether d may name the folder of an instant VM: a
// name the agent makes (badDirChars), never a path or a dot folder.
func validInstantDir(d string) bool {
	return d != "" && !strings.HasPrefix(d, ".") && !badDirChars.MatchString(d)
}

// esxiInstant describes a VM running from a backup on an ESXi host.
type esxiInstant struct {
	Dir       string               `json:"dir"`
	Name      string               `json:"name"`
	Snapshot  string               `json:"snapshot"`
	VMID      int                  `json:"vmid"`
	Repo      api.Repository       `json:"repo"`
	Disks     []vmware.InstantDisk `json:"disks"`
	Allow     []string             `json:"allow"` // ESXi host addresses
	Host      string               `json:"host"`
	Datastore string               `json:"datastore"`
	MoID      string               `json:"moid,omitempty"`
	Run       int64                `json:"run"`
	// base is the folder the VM's files are in (esxiBase when it was
	// loaded or started): all its paths come from the same folder, also
	// when removing its configuration makes esxiBase switch (0.72 review
	// R1-9).
	base string
}

func esxiPath(parts ...string) string {
	return esxiPathIn(esxiBase(), parts...)
}

// newExportDir creates the export folder of an instant start in parent:
// base, base_2, base_3, ..., each created exclusively, so two starts of the
// same name never share a folder (and the clean-up of a failed one never
// removes the other's export).
func newExportDir(parent, base string) (string, error) {
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return "", err
	}
	dir := base
	for i := 2; i <= 1000; i++ {
		err := os.Mkdir(filepath.Join(parent, dir), 0o700)
		if err == nil {
			return dir, nil
		}
		if !os.IsExist(err) {
			return "", err
		}
		dir = fmt.Sprintf("%s_%d", base, i)
	}
	return "", fmt.Errorf("no free folder name for %q in %s", base, parent)
}

func esxiPathIn(base string, parts ...string) string {
	return filepath.Join(append([]string{base}, parts...)...)
}

// path is a path in the VM's folder.
func (c esxiInstant) path(parts ...string) string {
	if c.base == "" {
		return esxiPath(parts...)
	}
	return esxiPathIn(c.base, parts...)
}

func loadESXiInstants() []esxiInstant {
	base := esxiBase()
	files, _ := filepath.Glob(esxiPathIn(base, "vms", "*.json"))
	var out []esxiInstant
	for _, f := range files {
		b, err := os.ReadFile(f) // #nosec G304 -- the agent's own configuration, update or work file
		if err != nil {
			continue
		}
		var c esxiInstant
		// Dir names files and folders the agent reads, writes and removes:
		// a name, never a path (S19).
		if json.Unmarshal(b, &c) == nil && validInstantDir(c.Dir) {
			c.base = base
			out = append(out, c)
		}
	}
	return out
}

func saveESXiInstant(c esxiInstant) error {
	if c.base == "" {
		c.base = esxiBase()
	}
	if err := os.MkdirAll(c.path("vms"), 0o700); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(c, "", "  ")
	tmp := c.path("vms", c.Dir+".json.tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, c.path("vms", c.Dir+".json"))
}

// findESXiInstant is the instant VM a vm-instant run started. VM IDs alone
// do not name it: standalone ESXi hosts count from 1, so VMs of two hosts
// often have the same one, and discarding one VM must never delete the files
// of another (0.80). The ID only decides for an entry without a run, and only
// when no other has it.
func findESXiInstant(list []esxiInstant, run int64, moid string) *esxiInstant {
	var byID *esxiInstant
	n := 0
	for i := range list {
		x := &list[i]
		if run != 0 && x.Run == run {
			return x
		}
		if x.Run == 0 && x.MoID == moid {
			byID = x
			n++
		}
	}
	if n != 1 {
		return nil
	}
	return byID
}

func removeESXiInstant(c esxiInstant) {
	if c.base == "" {
		c.base = esxiBase()
	}
	_ = os.Remove(c.path("vms", c.Dir+".json"))
	_ = os.RemoveAll(c.path("vms", c.Dir))
	_ = os.RemoveAll(c.path("export", c.Dir))
}

// ServeESXiInstant runs the NFS server of the instant VMs (the
// esxi-nfs-serve command, started as a systemd unit).
func ServeESXiInstant(ctx context.Context, logf func(string, ...any)) error {
	base := esxiBase() // one folder for the whole serve (R1-9)
	esxiPath := func(parts ...string) string { return esxiPathIn(base, parts...) }
	export := esxiPath("export")
	if err := os.MkdirAll(export, 0o700); err != nil {
		return err
	}
	type opened struct {
		r     *repo.Repository
		close func()
		sn    *repo.Snapshot
	}
	var mu sync.Mutex
	repos := map[string]*opened{}
	a := &Agent{}
	disk := func(name string) (*instantnfs.Overlay, error) {
		dir, flat, ok := strings.Cut(name, "/")
		if !ok || strings.Contains(flat, "/") {
			return nil, nil
		}
		var cfg *esxiInstant
		for _, c := range loadESXiInstants() {
			if c.Dir == dir {
				c := c
				cfg = &c
			}
		}
		if cfg == nil {
			return nil, nil
		}
		var d *vmware.InstantDisk
		for i := range cfg.Disks {
			if cfg.Disks[i].Flat == flat {
				d = &cfg.Disks[i]
			}
		}
		if d == nil {
			return nil, nil
		}
		mu.Lock()
		defer mu.Unlock()
		op := repos[dir]
		if op == nil {
			r, closeRepo, err := a.openRepo(ctx, cfg.Repo, false)
			if err != nil {
				return nil, fmt.Errorf("open repository: %w", err)
			}
			sn, err := r.LoadSnapshot(ctx, cfg.Snapshot)
			if err != nil {
				closeRepo()
				return nil, err
			}
			op = &opened{r: r, close: closeRepo, sn: sn}
			repos[dir] = op
		}
		img := op.sn.Images[d.Image]
		if len(img.Partitions) != 1 {
			return nil, fmt.Errorf("disk %s has no image", d.Key)
		}
		pr, err := imaging.NewPartitionReader(ctx, op.r, &img.Partitions[0])
		if err != nil {
			return nil, err
		}
		if err := os.MkdirAll(esxiPath("vms", dir), 0o700); err != nil {
			return nil, err
		}
		logf("serving disk %s of %s", d.Key, cfg.Name)
		return instantnfs.OpenOverlay(pr, pr.Size(), filepath.Join(export, dir, flat), esxiPath("vms", dir, flat+".map"))
	}
	fs := instantnfs.NewFS(export, disk)
	h, err := instantnfs.NewHandler(fs, export, esxiPath("handles.key"), esxiPath("handles.journal"))
	if err != nil {
		return err
	}
	h.Allowed = instantAllowList(func() []string {
		var hosts []string
		for _, c := range loadESXiInstants() {
			hosts = append(hosts, c.Allow...)
		}
		return hosts
	}, net.LookupIP, time.Now, logf)
	// Close the disks of VMs that were finished or discarded.
	go func() {
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			live := map[string]bool{}
			for _, c := range loadESXiInstants() {
				live[c.Dir] = true
			}
			// Collected under mu, closed after it: Forget takes the file
			// system's lock, which a disk being opened holds while it waits
			// for mu (lock order).
			mu.Lock()
			gone := map[string]*opened{}
			for dir, op := range repos {
				if !live[dir] {
					gone[dir] = op
					delete(repos, dir)
				}
			}
			mu.Unlock()
			for dir, op := range gone {
				fs.Forget(dir)
				op.close()
				logf("stopped serving %s", dir)
			}
		}
	}()
	defer instantnfs.Unregister()
	logf("serving instant VMs from %s on port %d", export, instantnfs.Port)
	return instantnfs.Serve(ctx, h, logf)
}

// startESXiNFS starts the NFS server unit unless it runs, and waits until
// it answers.
func startESXiNFS(ctx context.Context) error {
	if exec.CommandContext(ctx, "systemctl", "is-active", "--quiet", esxiInstantUnit).Run() != nil {
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		_ = exec.CommandContext(ctx, "systemctl", "reset-failed", esxiInstantUnit).Run()
		// #nosec G204 -- fixed program; arguments are separate values, no shell
		out, err := exec.CommandContext(ctx, "systemd-run", "--unit", esxiInstantUnit, "--description", "BackupZit instant recovery NFS server for VMware ESXi",
			"--property=Restart=on-failure", exe, "esxi-nfs-serve").CombinedOutput()
		if err != nil {
			return fmt.Errorf("systemd-run: %v: %s", err, strings.TrimSpace(string(out)))
		}
	}
	for i := 0; i < 50; i++ {
		if c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", instantnfs.Port), time.Second); err == nil {
			_ = c.Close()
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	out, _ := exec.Command("journalctl", "-u", esxiInstantUnit, "-n", "5", "--no-pager").CombinedOutput()
	return fmt.Errorf("the NFS server did not start (port %d in use?): %s", instantnfs.Port, strings.TrimSpace(string(out)))
}

// localAddrTo is this machine's address on the way to host.
func localAddrTo(host string) (string, error) {
	c, err := net.DialTimeout("udp", net.JoinHostPort(strings.Split(host, ":")[0], "443"), 5*time.Second)
	if err != nil {
		return "", err
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).IP.String(), nil
}

// vmwareInstant starts, finishes or discards an instant VM on an ESXi host.
func (a *Agent) vmwareInstant(ctx context.Context, run api.Run) api.RunResult {
	if runtime.GOOS != "linux" {
		return failed(errors.New("instant recovery on VMware ESXi needs a Linux proxy agent (it serves the disks over NFS)"))
	}
	o := run.VMRestore
	if o == nil {
		return failed(errors.New("options missing"))
	}
	logf := func(msg string, kv ...any) { a.log.Info(msg, append([]any{"run", run.ID}, kv...)...) }
	c, err := vmwareConnect(ctx, run.VMware)
	if err != nil {
		return failed(err)
	}
	defer c.Logout()
	if run.Kind != api.KindVMInstant {
		cfg := findESXiInstant(loadESXiInstants(), o.InstantRun, strconv.Itoa(o.InstantVMID))
		if cfg == nil {
			vms, err := c.VMs(ctx)
			if err != nil {
				return failed(fmt.Errorf("instant VM %d is not served by this agent, and the VMs of the host could not be listed: %w", o.InstantVMID, err))
			}
			return instantWithoutRecord(vms, o.InstantVMID)
		}
		var msg string
		if run.Kind == api.KindVMInstantFinish {
			id, err := c.InstantFinish(ctx, cfg.Datastore, cfg.Dir, cfg.MoID, o.Storage, logf)
			var stays *vmware.NotStartedError
			if errors.As(err, &stays) {
				removeESXiInstant(*cfg)
				note := a.endESXiInstant(ctx, c, cfg.Datastore)
				return api.RunResult{Status: api.StatusWarning, Message: fmt.Sprintf("VM %q was moved to datastore %s (VM ID %s), but it is switched off: it could not be started after the copy", cfg.Name, o.Storage, id) + note, Errors: []string{stays.Err.Error()}}
			}
			if err != nil {
				if id != "" { // registered again from the backup, with another ID
					cfg.MoID = id
					if serr := saveESXiInstant(*cfg); serr != nil {
						a.log.Error("save the instant VM", "run", run.ID, "err", serr)
					}
				}
				return failed(err)
			}
			msg = fmt.Sprintf("VM %q now runs from datastore %s (VM ID %s); the backup is no longer used", cfg.Name, o.Storage, id)
		} else {
			if err := c.InstantDiscard(ctx, cfg.MoID); err != nil {
				return failed(err)
			}
			msg = fmt.Sprintf("VM %q stopped and deleted", cfg.Name)
		}
		removeESXiInstant(*cfg)
		msg += a.endESXiInstant(ctx, c, cfg.Datastore)
		return api.RunResult{Status: api.StatusSuccess, Message: msg}
	}

	r, closeRepo, err := a.openRepo(ctx, run.Repository, false)
	if err != nil {
		return failed(fmt.Errorf("open repository: %w", err))
	}
	sn, err := r.LoadSnapshot(ctx, run.SnapshotID)
	closeRepo()
	if err != nil {
		return failed(err)
	}
	var g *repo.Guest
	for i := range sn.Guests {
		if sn.Guests[i].Platform == "vmware" && sn.Guests[i].VMID == o.VMID {
			g = &sn.Guests[i]
		}
	}
	if g == nil {
		return failed(fmt.Errorf("VM %d is not in the backup", o.VMID))
	}
	name := o.Name
	if name == "" {
		name = g.Name + "-instant"
	}
	// Not known counts as yes: two VMs with one MAC address and UUID would
	// disturb the original.
	asNew, listErr := c.VMExists(ctx, g.ID)
	dir := strings.Trim(badDirChars.ReplaceAllString(name, "_"), "._")
	if dir == "" {
		dir = "vm"
	}
	ebase := esxiBase() // one folder for the whole start (R1-9)
	esxiPath := func(parts ...string) string { return esxiPathIn(ebase, parts...) }
	if dir, err = newExportDir(esxiPath("export"), dir); err != nil {
		return failed(err)
	}
	plan, err := vmware.InstantPrepare(sn, o.VMID, esxiPath("export", dir), name, asNew)
	if err != nil {
		_ = os.RemoveAll(esxiPath("export", dir))
		return failed(err)
	}
	// The NFS client is the ESXi host: the connection itself, or on vCenter
	// the host the VM is started on.
	esxAddr, node := strings.Split(run.VMware.Address, ":")[0], run.VMware.Name
	allow := []string{esxAddr}
	if c.VCenter {
		hs, err := c.Hosts(ctx)
		if err != nil {
			_ = os.RemoveAll(esxiPath("export", dir))
			return failed(err)
		}
		h := instantHost(hs, o.Node, plan.Node)
		if h == nil {
			_ = os.RemoveAll(esxiPath("export", dir))
			return failed(fmt.Errorf("no connected ESXi host %q in vCenter", o.Node))
		}
		node, allow, esxAddr = h.Name, h.Addresses, h.Addresses[0]
	}
	cfg := esxiInstant{Dir: dir, Name: name, Snapshot: sn.ID.String(), VMID: o.VMID, Repo: run.Repository, Disks: plan.Disks,
		Allow: allow, Host: node, Datastore: vmware.InstantDatastore(hostnameShort()), Run: run.ID, base: ebase}
	if err := saveESXiInstant(cfg); err != nil {
		return failed(err)
	}
	fail := func(err error) api.RunResult {
		removeESXiInstant(cfg)
		// As after a discard: with no other instant VM the NFS datastore
		// and the NFS server go too, instead of staying behind on the host.
		if len(loadESXiInstants()) == 0 {
			cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
			defer cancel()
			_ = c.InstantUnmount(cctx, cfg.Datastore)
			_ = exec.CommandContext(cctx, "systemctl", "stop", esxiInstantUnit).Run()
		}
		return failed(err)
	}
	if err := startESXiNFS(ctx); err != nil {
		return fail(err)
	}
	ip, err := localAddrTo(esxAddr)
	if err != nil {
		return fail(fmt.Errorf("no route to %s: %w", esxAddr, err))
	}
	logf("starting instant VM on ESXi", "name", name, "datastore", cfg.Datastore, "nfs", ip)
	moid, notes, err := c.InstantStart(ctx, cfg.Datastore, ip, dir, name, node, true)
	if err != nil {
		return fail(err)
	}
	cfg.MoID = moid
	if err := saveESXiInstant(cfg); err != nil {
		return failed(err)
	}
	notes = append(plan.Notes, notes...)
	if listErr != nil {
		notes = append(notes, "the VMs of the host could not be listed ("+listErr.Error()+"), so the VM got a new UUID and new MAC addresses, as if the original still exists")
	}
	msg := fmt.Sprintf("VM %q runs from the backup on %s (datastore %s, served by this agent)", name, node, cfg.Datastore)
	if len(notes) > 0 {
		msg += ". " + strings.Join(notes, "; ")
	}
	var disks []string
	for _, d := range plan.Disks {
		disks = append(disks, "["+cfg.Datastore+"] "+dir+"/"+strings.TrimSuffix(d.Flat, "-flat.vmdk")+".vmdk")
	}
	id, _ := strconv.Atoi(strings.TrimPrefix(moid, "vm-"))
	details, _ := json.Marshal(map[string]any{"instant_vmid": id, "node": node, "name": name, "state": "running", "disks": disks, "platform": "vmware"})
	return api.RunResult{Status: api.StatusSuccess, Message: msg, Details: details}
}

// instantWithoutRecord is the result of finishing or discarding an instant VM
// this agent serves no more, by what the host lists: one that was finished or
// deleted before is at its end.
func instantWithoutRecord(vms []vmware.VM, id int) api.RunResult {
	for _, v := range vms {
		if strings.TrimPrefix(v.MoID, "vm-") != strconv.Itoa(id) {
			continue
		}
		if v.OnInstantDatastore() {
			return failed(fmt.Errorf("instant VM %d is not served by this agent", id))
		}
		return api.RunResult{Status: api.StatusWarning, Message: fmt.Sprintf("VM %d (%s) does not run from the backup any more (it was moved, or another VM has this ID now): it was left as it is", id, v.Name)}
	}
	return api.RunResult{Status: api.StatusSuccess, Message: fmt.Sprintf("VM %d is not on the host any more (finished or deleted before): nothing to do", id)}
}

var badDirChars = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

func hostnameShort() string {
	h, _ := os.Hostname()
	return h
}

// instantAllowList returns the rule for the NFS and portmapper clients: the
// ESXi hosts of the instant recoveries running now. The list is built again
// from the running recoveries every 30 seconds, so a host whose recovery
// was finished or discarded loses access and a host that could not be
// resolved is tried again (logged once until it resolves).
func instantAllowList(hosts func() []string, lookup func(string) ([]net.IP, error), now func() time.Time, logf func(string, ...any)) func(net.IP) bool {
	var mu sync.Mutex
	var at time.Time
	var ips []net.IP
	failed := map[string]bool{}
	return func(ip net.IP) bool {
		mu.Lock()
		defer mu.Unlock()
		if t := now(); at.IsZero() || t.Sub(at) > 30*time.Second {
			at, ips = t, nil
			stillFailed := map[string]bool{}
			for _, host := range hosts() {
				found, err := lookup(host)
				if err != nil {
					if !failed[host] {
						logf("cannot resolve %s for the allowed clients of the instant recovery: %v", host, err)
					}
					stillFailed[host] = true
					continue
				}
				ips = append(ips, found...)
			}
			failed = stillFailed
		}
		for _, a := range ips {
			if a.Equal(ip) {
				return true
			}
		}
		return false
	}
}

// endESXiInstant removes the datastore and the NFS server of instant VMs when
// the last one is gone; note tells what could not be removed.
func (a *Agent) endESXiInstant(ctx context.Context, c *vmware.Client, ds string) (note string) {
	if len(loadESXiInstants()) > 0 {
		return ""
	}
	if err := c.InstantUnmount(ctx, ds); err != nil {
		note = "; the datastore " + ds + " could not be removed: " + err.Error()
	}
	_ = exec.CommandContext(ctx, "systemctl", "stop", esxiInstantUnit).Run()
	return note
}

// instantHost is the ESXi host of a vCenter an instant VM starts on: the chosen
// one, otherwise the host of the original VM and, when that is gone, not
// connected or in maintenance mode, the first that is ready.
func instantHost(hosts []vmware.Host, chosen, original string) *vmware.Host {
	var first *vmware.Host
	for i := range hosts {
		h := &hosts[i]
		if !h.Connected || len(h.Addresses) == 0 {
			continue
		}
		if chosen != "" {
			if strings.EqualFold(h.Name, chosen) {
				return h
			}
			continue
		}
		if h.Maintenance {
			continue
		}
		if original != "" && strings.EqualFold(h.Name, original) {
			return h
		}
		if first == nil {
			first = h
		}
	}
	return first
}
