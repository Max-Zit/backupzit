package pve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/max-zit/backupzit/internal/leftover"
	"github.com/max-zit/backupzit/internal/nbd"
)

// Backup of a running VM whose disks cannot be read from a storage snapshot
// (thick LVM on a shared SAN, raw files, qcow2 on LVM; #221). QEMU keeps the
// state of one moment itself: Proxmox VE's QEMU has a command for backup
// programs (backup-access-setup, Proxmox VE 8.4 and newer) that puts a filter
// over every disk. Before the VM overwrites data the backup has not read yet,
// the old data is copied to a temporary image ("fleecing") on another storage;
// the backup reads the disks of that moment over an NBD socket.
//
// What must hold: whatever happens to the temporary image or to the agent,
// the backup fails and the VM goes on. QEMU gives the view up when a copy
// cannot be written; the agent gives it up when the space on the temporary
// storage gets short, because other VMs may live there too. Everything put
// into QEMU and on the storage is in the ledger before it exists.

// accessTarget names BackupZit's view in QEMU.
const accessTarget = "backupzit"

// accessExport begins the names of the exports of the view.
const accessExport = "bzview-"

// errAccessOld: the QEMU process of the VM does not know the command.
var errAccessOld = errors.New("the VM runs with a disk on storage without snapshots; its backup while it runs needs Proxmox VE 8.4 or newer. " +
	"If the node was updated already, shut the VM down and start it again (or migrate it), so that it runs with the new QEMU; or stop it during the backup")

// accessScript sets the view up with the file systems of the guest frozen for
// that moment. It is one process that ignores the signals of a stopping
// service: a guest must not stay frozen because the agent ends in between.
// TimeoutStopSec of backupzit-agent.service gives it the time for the freeze,
// the setup and a thaw at their limits (TestServiceWaitsForTheThaw); what is
// killed all the same is thawed by the janitor (thawLeft).
const accessScript = `use strict; use warnings; use JSON;
use PVE::QemuServer::Monitor qw(mon_cmd);
$SIG{$_} = 'IGNORE' for qw(TERM INT HUP PIPE);
my ($vmid, $freeze, $in) = @ARGV;
my %out;
if ($freeze) {
  eval { mon_cmd($vmid, 'guest-fsfreeze-freeze', timeout => 180); };
  $out{freeze_error} = "$@" if $@;
}
my $res = eval { mon_cmd($vmid, 'backup-access-setup', %{decode_json($in)}, timeout => 60) };
if ($@) { $out{error} = "$@" } else { $out{return} = $res }
if ($freeze) {
  for my $try (1..3) {
    eval { mon_cmd($vmid, 'guest-fsfreeze-thaw', timeout => 180); };
    if ($@) { $out{thaw_error} = "$@"; sleep(2) } else { delete $out{thaw_error}; last }
  }
}
print encode_json(\%out);
`

// lockScript sets the backup lock like Proxmox VE's own backup does. "qm set
// --lock" would also apply pending changes of a running VM.
const lockScript = `use strict; use warnings; use PVE::QemuConfig; PVE::QemuConfig->set_lock($ARGV[0], 'backup');`

// accessDisk is one disk of the view.
type accessDisk struct {
	key    string
	device string // of QEMU, e.g. drive-scsi0
	size   uint64
	temp   *tempImage
}

// access is the view of a running VM's disks at one moment.
type access struct {
	g     Guest
	log   func(string, ...any)
	disks map[string]*accessDisk
	order []string
	sock  string
	// frozen: the guest's file systems were frozen at that moment;
	// freezeErr tells why not although the guest agent runs.
	frozen    bool
	freezeErr string
	held      bool // the guest may still be frozen
	setup     bool // the view exists (or may exist) in QEMU
	server    bool // this backup started QEMU's NBD server
	stopGuard func()
}

// liveDisk is a disk of a running VM as query-block shows it.
type liveDisk struct {
	Device   string `json:"device"`
	QDev     string `json:"qdev"`
	Inserted *struct {
		NodeName string `json:"node-name"`
		Image    struct {
			VirtualSize uint64 `json:"virtual-size"`
		} `json:"image"`
	} `json:"inserted"`
}

// name is the QEMU name of a VM's disk with the given key ("" when the entry
// is another one).
func (d liveDisk) name(key string) string {
	want := "drive-" + key
	switch {
	case d.Inserted == nil:
	case d.Device == want || d.Inserted.NodeName == want:
		return want
	}
	return ""
}

// openAccess takes the view of the disks keys. The guest's backup lock must be
// held: nothing else may use QEMU's backup functions at the same time. On an
// error everything is taken back; what could not be is in warns.
func openAccess(ctx context.Context, g Guest, keys []string, temp *tempStorage, freeze bool, log func(string, ...any)) (a *access, warns []string, err error) {
	raw, err := qmpOne(ctx, g.VMID, "query-proxmox-support", nil)
	var support map[string]any
	if err == nil {
		err = json.Unmarshal(raw, &support)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("ask QEMU what it supports: %w", err)
	}
	if ok, _ := support["backup-access-api"].(bool); !ok {
		return nil, nil, errAccessOld
	}
	if raw, err = qmpOne(ctx, g.VMID, "query-block", nil); err != nil {
		return nil, nil, err
	}
	var live []liveDisk
	if err := json.Unmarshal(raw, &live); err != nil {
		return nil, nil, fmt.Errorf("query-block: %w", err)
	}
	a = &access{g: g, log: log, disks: map[string]*accessDisk{}, stopGuard: func() {}}
	for _, k := range keys {
		d := &accessDisk{key: k}
		for _, l := range live {
			if n := l.name(k); n != "" {
				d.device, d.size = n, l.Inserted.Image.VirtualSize
			}
		}
		if d.device == "" || d.size == 0 {
			return nil, nil, fmt.Errorf("%s is in the VM's configuration, but the running VM does not have it (a change that waits for a restart?); restart the VM or remove the disk", k)
		}
		a.disks[k] = d
		a.order = append(a.order, k)
	}
	defer func() {
		if err != nil {
			warns = append(warns, a.close()...)
			a = nil
		}
	}()
	// What an interrupted backup left in this QEMU: the lock is ours, so
	// nobody uses it any more.
	if err := dropAccess(ctx, g.VMID, a.devices()); err != nil {
		return a, nil, fmt.Errorf("remove what an earlier backup left in QEMU: %w", err)
	}
	if err := temp.clear(ctx, g); err != nil {
		return a, nil, fmt.Errorf("remove the temporary images of an earlier backup: %w", err)
	}
	for i, k := range a.order {
		d := a.disks[k]
		if d.temp, err = temp.create(ctx, g, i, d.size); err != nil {
			return a, nil, fmt.Errorf("temporary image for %s: %w", k, err)
		}
		if _, err = qmpOne(ctx, g.VMID, "blockdev-add", d.temp.node(d.device, d.size)); err != nil {
			return a, nil, fmt.Errorf("attach the temporary image for %s: %w", k, err)
		}
	}
	var devs []map[string]any
	for _, k := range a.order {
		devs = append(devs, map[string]any{"device": a.disks[k].device})
	}
	params, _ := json.Marshal(map[string]any{"target-id": accessTarget, "devices": devs})
	fz := "0"
	if freeze {
		fz = "1"
	}
	a.setup, a.held = true, freeze
	// Not with ctx: killing it could leave the guest frozen. The script's own
	// time limits end it.
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Minute)
	out, err := command(sctx, "perl", "-e", accessScript, strconv.Itoa(g.VMID), fz, string(params))
	cancel()
	if err != nil {
		return a, nil, fmt.Errorf("set up the backup view: %w", err)
	}
	var res struct {
		Return []struct {
			Node   string `json:"node-name"`
			Device string `json:"device"`
			Size   uint64 `json:"size"`
		} `json:"return"`
		Error       string `json:"error"`
		FreezeError string `json:"freeze_error"`
		ThawError   string `json:"thaw_error"`
	}
	if err = json.Unmarshal(out, &res); err != nil {
		return a, nil, fmt.Errorf("set up the backup view: answer: %.200s", out)
	}
	if a.held = freeze && res.ThawError != ""; a.held {
		// Once more now: reading the disks can take hours.
		if terr := a.thaw(ctx); terr != nil {
			warns = append(warns, fmt.Sprintf("the QEMU guest agent did not confirm that the file systems of guest %d are writable again (%s; %s); check the VM", g.VMID, oneLine(res.ThawError), oneLine(terr.Error())))
		}
	}
	a.frozen, a.freezeErr = freeze && res.FreezeError == "", oneLine(res.FreezeError)
	if res.Error != "" {
		return a, warns, fmt.Errorf("set up the backup view: %s", oneLine(res.Error))
	}
	if err = ctx.Err(); err != nil {
		return a, warns, err
	}
	if a.sock, err = startNBD(ctx, g.VMID); err != nil {
		return a, warns, fmt.Errorf("start QEMU's NBD server: %w", err)
	}
	a.server = true
	for _, k := range a.order {
		d := a.disks[k]
		node := ""
		for _, r := range res.Return {
			if r.Device == d.device {
				node = r.Node
				if r.Size != d.size {
					err = fmt.Errorf("%s changed its size from %d to %d bytes", k, d.size, r.Size)
					return a, warns, err
				}
			}
		}
		if node == "" {
			err = fmt.Errorf("QEMU gave no view of %s", k)
			return a, warns, err
		}
		// Writable only so that parts already read can be given back
		// (discard); the view itself takes no writes.
		if _, err = qmpOne(ctx, g.VMID, "block-export-add", map[string]any{"type": "nbd", "id": accessExport + k,
			"node-name": node, "name": accessExport + k, "writable": true}); err != nil {
			return a, warns, fmt.Errorf("export the view of %s: %w", k, err)
		}
	}
	return a, warns, nil
}

func (a *access) devices() []string {
	var out []string
	for _, k := range a.order {
		out = append(out, a.disks[k].device)
	}
	return out
}

// source is the disk key of the view, to be read once from start to end.
func (a *access) source(ctx context.Context, key string) (*source, error) {
	d := a.disks[key]
	if d == nil {
		return nil, fmt.Errorf("no view of %s", key)
	}
	c, err := nbd.Dial(ctx, "unix:"+a.sock, accessExport+key)
	if err != nil {
		return nil, fmt.Errorf("open the view of %s: %w", key, err)
	}
	if c.Size() != d.size {
		_ = c.Close()
		return nil, fmt.Errorf("the view of %s has %d bytes, the disk %d", key, c.Size(), d.size)
	}
	v := &viewReader{c: c, log: a.log}
	s := &source{path: "QEMU:" + d.device, reader: v, size: d.size}
	s.cleanup = append(s.cleanup, func() {
		v.release()
		_ = c.Close()
	})
	return s, nil
}

// viewReader reads a view from start to end. What is behind the last read is
// given back at once: QEMU frees its place in the temporary image and no
// longer copies what the VM overwrites there. Nothing can be read twice.
type viewReader struct {
	c interface {
		ReadAt([]byte, int64) (int, error)
		Trim(off, n uint64) error
		CanTrim() bool
		Size() uint64
	}
	log  func(string, ...any)
	mu   sync.Mutex
	done uint64 // everything before it was given back
	off  bool   // the server refused
}

func (v *viewReader) ReadAt(p []byte, off int64) (int, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if off < 0 || uint64(off) < v.done {
		return 0, fmt.Errorf("read at %d: this part of the view was given back", off)
	}
	n, err := v.c.ReadAt(p, off)
	if err == nil || err == io.EOF {
		v.free(uint64(off) + uint64(n)) // #nosec G115 -- n is not negative
	}
	return n, err
}

// free gives back everything before end.
func (v *viewReader) free(end uint64) {
	if v.off || !v.c.CanTrim() || end <= v.done {
		return
	}
	if err := v.c.Trim(v.done, end-v.done); err != nil {
		// Only the temporary image grows more than it needs to.
		v.off = true
		v.log("the parts already read cannot be given back to QEMU", "err", err)
		return
	}
	v.done = end
}

// release gives back the rest: the unchanged end of a disk is not read.
func (v *viewReader) release() {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.free(v.c.Size())
}

// close takes the view, the exports and the temporary images away. It returns
// what could not be removed; that stays in the ledger for the janitor.
func (a *access) close() []string {
	a.stopGuard()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	id := a.g.VMID
	if a.server {
		if _, err := qmpOne(ctx, id, "nbd-server-stop", nil); err != nil {
			a.log("stop QEMU's NBD server", "vmid", id, "err", err)
		}
		_ = os.Remove(a.sock)
		a.server = false
	}
	var warns []string
	if a.held { // the script was cut off, or could not thaw
		if err := a.thaw(ctx); err != nil && guestRunning(ctx, a.g) {
			warns = append(warns, oneLine(err.Error()))
		}
	}
	err := error(nil)
	if a.setup || a.hasTemps() {
		err = dropAccess(ctx, id, a.devices())
		if err != nil && !guestRunning(ctx, a.g) {
			err = nil // the VM ended, and QEMU with everything in it
		}
	}
	for _, k := range a.order {
		t := a.disks[k].temp
		if t == nil {
			continue
		}
		rerr := err // QEMU may still use the image: it stays
		if rerr == nil {
			rerr = removeTemp(ctx, a.g, t.name)
		}
		if rerr != nil {
			leftover.Failed(tempItem(a.g, t.name), rerr)
			warns = append(warns, fmt.Sprintf("the temporary image %s of guest %d could not be removed (%v); the agent tries again and the dashboard lists it until it is gone", t.name, id, rerr))
		}
	}
	return warns
}

// thaw makes the file systems of the guest writable again when they are frozen.
func (a *access) thaw(ctx context.Context) error {
	status, err := freezeStatus(ctx, a.g.VMID)
	if err != nil {
		return fmt.Errorf("whether the file systems of guest %d are writable again could not be asked (%w); check the VM", a.g.VMID, err)
	}
	if status == "frozen" {
		if err := thawLeft(ctx, a.g.VMID); err != nil {
			return err
		}
	}
	a.held = false
	return nil
}

func (a *access) hasTemps() bool {
	for _, d := range a.disks {
		if d.temp != nil {
			return true
		}
	}
	return false
}

// dropView removes what an interrupted backup left in a running QEMU.
func dropView(ctx context.Context, vmid int) error {
	sock := nbdSocket(vmid)
	if c, err := net.DialTimeout("unix", sock, 5*time.Second); err == nil { // ours
		_ = c.Close()
		_, _ = qmpOne(ctx, vmid, "nbd-server-stop", nil)
	}
	_ = os.Remove(sock)
	nodes, err := blockNodes(ctx, vmid)
	if err != nil {
		return err
	}
	for _, file := range nodes {
		if strings.Contains(file, tempMark) {
			// The backup may have been killed while it held the guest still.
			if err := thawLeft(ctx, vmid); err != nil {
				return err // while the guest stands still the image does not grow
			}
			break
		}
	}
	return dropAccess(ctx, vmid, nil)
}

// freezeStatus asks the guest agent: "frozen" or "thawed".
func freezeStatus(ctx context.Context, vmid int) (status string, err error) {
	raw, err := qmpOne(ctx, vmid, "guest-fsfreeze-status", map[string]any{"timeout": 10})
	if err == nil {
		err = json.Unmarshal(raw, &status)
	}
	return status, err
}

// thawLeft makes the file systems of a guest writable again that are still
// frozen. The caller holds the guest's backup lock: no other backup froze them.
func thawLeft(ctx context.Context, vmid int) error {
	if status, err := freezeStatus(ctx, vmid); err != nil || status != "frozen" {
		return nil // no guest agent runs there: it froze nothing
	}
	if _, err := qmpOne(ctx, vmid, "guest-fsfreeze-thaw", map[string]any{"timeout": 180}); err != nil {
		return fmt.Errorf("the file systems of guest %d are still frozen by a backup that was cut short; `qm guest cmd %d fsfreeze-thaw` makes them writable again: %w", vmid, vmid, err)
	}
	return nil
}

// dropAccess removes BackupZit's view and the nodes of temporary images from
// a running QEMU: those of the given devices and all that use an image of
// BackupZit. The caller holds the guest's backup lock.
func dropAccess(ctx context.Context, vmid int, devices []string) error {
	// Without a view of ours this answers with an error; whether something is
	// left is checked below.
	_, terr := qmpOne(ctx, vmid, "backup-access-teardown", map[string]any{"target-id": accessTarget, "success": false})
	nodes, err := blockNodes(ctx, vmid)
	if err != nil {
		return err
	}
	for name, file := range nodes {
		dev, fleece := strings.CutSuffix(name, fleeceSuffix)
		if !fleece || !slices.Contains(devices, dev) && !strings.Contains(file, tempMark) {
			continue
		}
		if _, err := qmpOne(ctx, vmid, "blockdev-del", map[string]any{"node-name": name}); err != nil {
			return errors.Join(err, terr)
		}
	}
	return nil
}

// fleeceSuffix: under the name of the disk with this suffix QEMU's
// backup-access-setup looks for its temporary image.
const fleeceSuffix = "-fleecing"

// blockNodes are QEMU's block nodes with the file each reads.
func blockNodes(ctx context.Context, vmid int) (map[string]string, error) {
	raw, err := qmpOne(ctx, vmid, "query-named-block-nodes", map[string]any{"flat": true})
	if err != nil {
		return nil, err
	}
	var list []struct {
		Name string `json:"node-name"`
		File string `json:"file"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, fmt.Errorf("query-named-block-nodes: %w", err)
	}
	out := map[string]string{}
	for _, n := range list {
		out[n.Name] = n.File
	}
	return out, nil
}

// freezeWanted tells whether the guest's configuration lets a backup freeze
// its file systems (agent: ...,freeze-fs-on-backup=0 or guest-fsfreeze=0).
func freezeWanted(conf string) bool {
	for _, line := range strings.Split(mainSection(conf), "\n") {
		v, ok := strings.CutPrefix(line, "agent:")
		if !ok {
			continue
		}
		for _, o := range strings.Split(strings.TrimSpace(v), ",") {
			k, val, _ := strings.Cut(strings.TrimSpace(o), "=")
			if (k == "freeze-fs-on-backup" || k == "guest-fsfreeze" || k == "freeze-fs") && (val == "0" || val == "no" || val == "off" || val == "false") {
				return false
			}
		}
	}
	return true
}

// lockRunning sets the backup lock on a running VM, as vzdump does: no
// migration, snapshot, disk change or other backup starts until it is gone.
func lockRunning(ctx context.Context, g Guest) error {
	if _, err := command(ctx, "perl", "-e", lockScript, strconv.Itoa(g.VMID)); err != nil {
		if strings.Contains(err.Error(), "locked (backup)") {
			return fmt.Errorf("guest %d already has the backup lock: if no backup of it is running (BackupZit or vzdump), it may be left over from an interrupted run (agent crash, power loss); the agent removes a lock it set itself within 15 minutes, `qm unlock %d` removes any other: %w", g.VMID, g.VMID, errors.New(lastLine(err)))
		}
		return fmt.Errorf("lock the guest for the backup (is it locked by another operation?): %s", lastLine(err))
	}
	leftover.Add(ctx, lockItem(g))
	return nil
}

// sameConfig compares two configurations of a guest without the lock.
func sameConfig(a, b string) bool { return cleanConfig(a) == cleanConfig(b) }

// settledSource reads a small disk that QEMU does not manage (the TPM state,
// written by a process of its own) until two reads agree.
func settledSource(ctx context.Context, src *source) (*source, error) {
	defer src.close()
	const limit = 64 << 20
	readAll := func() ([]byte, error) {
		f, err := os.Open(src.path)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		b, err := io.ReadAll(io.LimitReader(f, limit+1))
		if err == nil && len(b) > limit {
			err = fmt.Errorf("%s is larger than a TPM state", src.path)
		}
		return b, err
	}
	var last []byte
	for try := 0; try < 10; try++ {
		b, err := readAll()
		if err != nil {
			return nil, err
		}
		if len(b) > 0 && last != nil && bytes.Equal(b, last) {
			return &source{path: src.path, reader: bytes.NewReader(b), size: uint64(len(b))}, nil
		}
		last = b
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
	return nil, errors.New("the TPM state did not stop changing")
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }
