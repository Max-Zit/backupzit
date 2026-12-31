package pve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/leftover"
)

func TestFreezeWanted(t *testing.T) {
	for conf, want := range map[string]bool{
		"agent: 1\n": true,
		"agent: enabled=1,freeze-fs-on-backup=0\n":     false,
		"agent: 1,guest-fsfreeze=0\n":                  false,
		"agent: 1,freeze-fs-on-backup=1\n":             true,
		"cores: 2\n[old]\nagent: 1,guest-fsfreeze=0\n": true,
	} {
		if got := freezeWanted(conf); got != want {
			t.Errorf("%q: %v", conf, got)
		}
	}
}

func TestThinFree(t *testing.T) {
	for in, want := range map[string]uint64{
		"  1000000,25.00,10.00\n": 750000, "  1000,99.99,95.10\n": 0, "1000,100.00,5": 0,
	} {
		if got, err := thinFree(in); err != nil || got != want {
			t.Errorf("%q: %d %v", in, got, err)
		}
	}
	if _, err := thinFree("nothing"); err == nil {
		t.Error("nonsense accepted")
	}
}

// The clean-up removes only what is a temporary image of that VM.
func TestOurTemp(t *testing.T) {
	old := tempDir
	tempDir = "/var/lib/backupzit/fleece"
	defer func() { tempDir = old }()
	base := tempPrefix(100)
	for name, want := range map[string]bool{
		"local-lvm:" + base + "0":                    true,
		"local:100/" + base + "1.raw":                true,
		"local-lvm:vm-100-disk-0":                    false,
		"local-lvm:vm-100-bzfleece-00000000-0":       false, // of another node
		"local-lvm:" + tempPrefix(1001) + "0":        false,
		"local-lvm:" + base + "0 x":                  false,
		"local:100/../200/" + base + "0.raw":         false,
		"/etc/passwd":                                false,
		"/var/lib/backupzit/fleece/../" + base + "0": false,
	} {
		if got := ourTemp(100, name); got != want {
			t.Errorf("%q: %v", name, got)
		}
	}
	if err := removeTemp(context.Background(), Guest{VMID: 100, Type: "qemu"}, "local-lvm:vm-100-disk-0"); err == nil {
		t.Error("a VM disk was accepted for removal")
	}
}

func TestChooseTemp(t *testing.T) {
	oldCmd, oldDir, oldSpace := command, tempDir, diskSpace
	defer func() { command, tempDir, diskSpace = oldCmd, oldDir, oldSpace }()
	tempDir = filepath.Join(t.TempDir(), "fleece")
	const g = uint64(1 << 30)
	rootFree := 50 * g
	diskSpace = func(string) (uint64, uint64, error) { return rootFree, 100 * g, nil }
	st := func(name, typ, content string, shared int, avail uint64) storageStatus {
		return storageStatus{Storage: name, Type: typ, Content: content, Active: 1, Enabled: 1, Shared: shared, Avail: avail, Total: 100 * g}
	}
	list := []storageStatus{
		st("local", "dir", "iso,backup", 0, 90*g), st("san", "lvm", "images", 1, 90*g), st("nfs", "nfs", "images", 1, 80*g),
		st("thin", "lvmthin", "images,rootdir", 0, 40*g), st("thin2", "lvmthin", "images", 0, 60*g), st("thick", "lvm", "images", 0, 95*g),
		st("full", "dir", "images", 0, 1*g), st(InstantStorage, "dir", "images", 0, 99*g), st("falloc", "dir", "images", 0, 99*g),
	}
	stores := map[string]storage{}
	for _, s := range list {
		stores[s.Storage] = storage{ID: s.Storage, Type: s.Type, Props: map[string]string{}}
	}
	stores["falloc"].Props["preallocation"] = "full"
	command = func(_ context.Context, name string, _ ...string) ([]byte, error) {
		if name != "pvesh" {
			return nil, errors.New("unexpected " + name)
		}
		return json.Marshal(list)
	}
	pick := func(want string) string {
		s, err := chooseTemp(context.Background(), stores, want)
		if err != nil {
			return "error: " + err.Error()
		}
		return s.String()
	}
	if got := pick(""); got != "thin2" {
		t.Errorf("automatic: %s", got)
	}
	if got := pick("nfs"); got != "nfs" {
		t.Errorf("chosen NFS storage: %s", got)
	}
	for want, part := range map[string]string{"san": "full size", "local": "does not take disk images", "none": "does not exist", "full": "GiB free", "falloc": "preallocation"} {
		if got := pick(want); !strings.HasPrefix(got, "error") || !strings.Contains(got, part) {
			t.Errorf("%s: %s", want, got)
		}
	}
	// No storage fits: the agent's folder, unless it is short of space too.
	list = list[:3]
	if got := pick(""); got != tempDir {
		t.Errorf("fallback: %s", got)
	}
	rootFree = 5 * g
	if got := pick(""); !strings.Contains(got, "GiB free") {
		t.Errorf("full root: %s", got)
	}
}

type fakeView struct {
	size  uint64
	trims [][2]uint64
	fail  bool
}

func (f *fakeView) ReadAt(p []byte, off int64) (int, error) {
	if uint64(off)+uint64(len(p)) > f.size {
		return int(f.size - uint64(off)), io.EOF
	}
	return len(p), nil
}
func (f *fakeView) Trim(off, n uint64) error {
	if f.fail {
		return errors.New("no")
	}
	f.trims = append(f.trims, [2]uint64{off, n})
	return nil
}
func (f *fakeView) CanTrim() bool { return true }
func (f *fakeView) Size() uint64  { return f.size }

// What was read is given back once, gaps included, and is not read again.
func TestViewReader(t *testing.T) {
	f := &fakeView{size: 1000}
	v := &viewReader{c: f, log: func(string, ...any) {}}
	v.ReadAt(make([]byte, 100), 0)
	v.ReadAt(make([]byte, 100), 500)
	if _, err := v.ReadAt(make([]byte, 100), 550); err == nil {
		t.Error("a part that was given back was read")
	}
	v.release()
	v.release()
	if fmt.Sprint(f.trims) != "[[0 100] [100 500] [600 400]]" {
		t.Errorf("trims %v", f.trims)
	}
	f = &fakeView{size: 1000, fail: true}
	v = &viewReader{c: f, log: func(string, ...any) {}}
	v.ReadAt(make([]byte, 100), 0)
	if _, err := v.ReadAt(make([]byte, 100), 0); err != nil {
		t.Errorf("without trim everything stays readable: %v", err)
	}
}

// The backup is given up when the space gets short.
func TestTempGuard(t *testing.T) {
	oldEvery, oldSpace := guardEvery, diskSpace
	defer func() { guardEvery, diskSpace = oldEvery, oldSpace }()
	guardEvery = 5 * time.Millisecond
	free := make(chan uint64, 3)
	free <- 50 << 30
	free <- 30 << 30
	free <- 1 << 30
	last := uint64(1 << 30)
	diskSpace = func(string) (uint64, uint64, error) {
		select {
		case last = <-free:
		default:
		}
		return last, 100 << 30, nil
	}
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	stop := (&tempStorage{total: 100 << 30}).guard(ctx, cancel)
	select {
	case <-ctx.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("not given up")
	}
	stop()
	if err := context.Cause(ctx); !strings.Contains(err.Error(), "ran short of space") {
		t.Errorf("cause %v", err)
	}
}

// openAccess takes everything back when a step fails, and the ledger keeps
// what could not be removed.
func TestOpenAccessTakesBack(t *testing.T) {
	oldQ, oldC, oldDir, oldSock := qmp, command, tempDir, nbdSocketDir
	defer func() { qmp, command, tempDir, nbdSocketDir = oldQ, oldC, oldDir, oldSock; leftover.Close() }()
	tempDir, nbdSocketDir = t.TempDir(), t.TempDir()
	leftover.Open(filepath.Join(t.TempDir(), "ledger.json"))
	for _, failAt := range []string{"", "blockdev-add", "setup", "nbd-server-start", "block-export-add", "blockdev-del"} {
		nodes, view := map[string]string{"drive-scsi0-fleecing": "/x/other"}, false
		qmp = func(_ context.Context, _ int, cmds ...qmpCmd) ([]qmpResult, error) {
			var out []qmpResult
			for _, c := range cmds {
				res, fail := any(map[string]any{}), ""
				switch c.Execute {
				case "query-proxmox-support":
					res = map[string]any{"backup-access-api": true, "pbs-library-version": "2"}
				case "query-block":
					res = []any{map[string]any{"device": "drive-scsi0", "inserted": map[string]any{"node-name": "drive-scsi0", "image": map[string]any{"virtual-size": 4096}}},
						map[string]any{"device": "", "inserted": map[string]any{"node-name": "drive-efidisk0", "image": map[string]any{"virtual-size": 1024}}}}
				case "query-named-block-nodes":
					var l []any
					for n, f := range nodes {
						l = append(l, map[string]any{"node-name": n, "file": f})
					}
					res = l
				case "blockdev-add":
					nodes[c.Arguments["node-name"].(string)] = "x"
				case "blockdev-del":
					if view {
						fail = "in use"
					}
					delete(nodes, c.Arguments["node-name"].(string))
				case "backup-access-teardown":
					if !view {
						fail = "no such target"
					}
					view = false
				}
				if c.Execute == failAt && (failAt != "blockdev-del" || c.Arguments["node-name"] != "drive-scsi0-fleecing" || len(nodes) > 1) {
					fail = "refused"
				}
				b, _ := json.Marshal(res)
				out = append(out, qmpResult{Return: b, Error: fail})
			}
			return out, nil
		}
		command = func(_ context.Context, name string, args ...string) ([]byte, error) {
			switch {
			case name == "qm":
				return []byte("status: running\n"), nil
			case name == "perl":
				view = true
				if failAt == "setup" {
					return []byte(`{"error":"no memory"}`), nil
				}
				return []byte(`{"return":[{"node-name":"n0","device":"drive-scsi0","size":4096},{"node-name":"n1","device":"drive-efidisk0","size":1024}]}`), nil
			}
			return nil, errors.New("unexpected " + name)
		}
		g := Guest{VMID: 100, Type: "qemu"}
		if failAt == "blockdev-del" {
			nodes = map[string]string{}
		}
		a, warns, err := openAccess(context.Background(), g, []string{"scsi0", "efidisk0"}, &tempStorage{}, true, func(string, ...any) {})
		if failAt == "" || failAt == "blockdev-del" {
			if err != nil || !a.frozen {
				t.Fatalf("%s: %v", failAt, err)
			}
			warns = a.close()
		} else if err == nil || a != nil {
			t.Fatalf("%s: no error", failAt)
		}
		files, _ := os.ReadDir(tempDir)
		if failAt == "blockdev-del" {
			// QEMU still has the image: it stays, and the ledger says so.
			if len(files) != 2 || len(warns) != 2 || len(leftover.List()) != 2 {
				t.Errorf("%s: %d files, warnings %v, ledger %v", failAt, len(files), warns, leftover.List())
			}
			continue
		}
		if view || len(nodes) > 0 || len(files) > 0 || len(leftover.List()) > 0 || len(warns) > 0 {
			t.Errorf("%s: left: view %v, nodes %v, files %v, ledger %v, warnings %v", failAt, view, nodes, files, leftover.List(), warns)
		}
	}
	// An old QEMU says so before anything is touched.
	qmp = func(context.Context, int, ...qmpCmd) ([]qmpResult, error) {
		return []qmpResult{{Return: json.RawMessage(`{"pbs-dirty-bitmap":true}`)}}, nil
	}
	if _, _, err := openAccess(context.Background(), Guest{VMID: 100}, []string{"scsi0"}, &tempStorage{}, false, nil); !errors.Is(err, errAccessOld) {
		t.Errorf("old QEMU: %v", err)
	}
}

// A note with the words of a reservation does not make a guest one.
func TestReservedOnlyPlaceholders(t *testing.T) {
	note := reservedNote + " (0123456789abcdef)\n"
	for conf, want := range map[string]bool{
		note + "lock: create\n": true, note: true,
		note + "lock: create\nscsi0: local-lvm:vm-100-disk-0,size=8G\n": false,
		note + "cores: 2\nmemory: 2048\n":                               false,
		reservedNote + "\ncores: 2\n":                                   false,
		"cores: 2\n":                                                    false,
	} {
		if got := reserved(conf); got != want {
			t.Errorf("%q: %v", conf, got)
		}
	}
}
