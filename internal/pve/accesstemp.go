package pve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/max-zit/backupzit/internal/leftover"
)

// Temporary images of access.go: sparse images that take what the VM
// overwrites while its backup reads.

// tempMark is part of the name of every temporary image.
const tempMark = "bzfleece"

// tempDir holds the images when no storage of the node fits.
var tempDir = "/var/lib/backupzit/fleece"

// The space on a temporary storage that a backup leaves free: 5 %, at least
// 2 GiB and at most 20 GiB. Other VMs, or Proxmox VE itself, may use it too.
const (
	reserveMin = 2 << 30
	reserveMax = 20 << 30
)

func tempReserve(total uint64) uint64 { return min(max(total/20, reserveMin), reserveMax) }

// guardEvery is how often the free space is looked at.
var guardEvery = 2 * time.Second

// storageStatus is a storage as this node sees it.
type storageStatus struct {
	Storage string `json:"storage"`
	Type    string `json:"type"`
	Content string `json:"content"`
	Active  int    `json:"active"`
	Enabled int    `json:"enabled"`
	Shared  int    `json:"shared"`
	Avail   uint64 `json:"avail"`
	Total   uint64 `json:"total"`
}

// tempStorage is where the temporary images of a backup go. The zero ID is
// the agent's own folder.
type tempStorage struct {
	ID    string
	st    storage
	total uint64
}

// tempImage is one temporary image.
type tempImage struct {
	name string // volume ID or path, as in the ledger
	path string
}

func (s *tempStorage) String() string {
	if s.ID == "" {
		return tempDir
	}
	return s.ID
}

// sparseStorage tells whether images on a storage take only the space that
// is written to them; why says it for one that does not fit.
func sparseStorage(st storage) (why string) {
	switch st.Type {
	case "dir", "btrfs", "nfs", "cifs", "cephfs", "glusterfs":
		if p := st.Props["preallocation"]; p == "falloc" || p == "full" {
			return "it reserves the full size of every image (preallocation)"
		}
		return ""
	case "lvmthin":
		return ""
	case "zfspool":
		if st.Props["sparse"] != "1" {
			return "it reserves the full size of every image (thin provisioning is off)"
		}
		return ""
	case "lvm":
		return "LVM reserves the full size of every image"
	}
	return "storage of the type " + st.Type + " is not supported for this"
}

// chooseTemp picks the storage for the temporary images: want, or the local
// storage for disk images with the most free space, or the agent's folder.
func chooseTemp(ctx context.Context, stores map[string]storage, want string) (*tempStorage, error) {
	out, err := command(ctx, "pvesh", "get", "/nodes/"+LocalNode()+"/storage", "--output-format", "json")
	if err != nil {
		return nil, fmt.Errorf("list the storage of this node: %w", err)
	}
	var list []storageStatus
	if err := json.Unmarshal(out, &list); err != nil {
		return nil, fmt.Errorf("list the storage of this node: %w", err)
	}
	images := func(s storageStatus) bool {
		for _, c := range strings.Split(s.Content, ",") {
			if strings.TrimSpace(c) == "images" {
				return true
			}
		}
		return false
	}
	var best *storageStatus
	for i, s := range list {
		st, known := stores[s.Storage]
		if want != "" {
			if s.Storage != want {
				continue
			}
			switch why := sparseStorage(st); {
			case !known:
				return nil, fmt.Errorf("storage %q: not in storage.cfg", want)
			case s.Active == 0 || s.Enabled == 0:
				return nil, fmt.Errorf("storage %q for the temporary data is not active on this node", want)
			case !images(s):
				return nil, fmt.Errorf("storage %q for the temporary data does not take disk images (Datacenter → Storage → Content)", want)
			case why != "":
				return nil, fmt.Errorf("storage %q cannot hold the temporary data: %s", want, why)
			}
			best = &list[i]
			break
		}
		if known && s.Active != 0 && s.Enabled != 0 && s.Shared == 0 && s.Storage != InstantStorage && images(s) &&
			sparseStorage(st) == "" && st.Type != "nfs" && st.Type != "cifs" && (best == nil || s.Avail > best.Avail) {
			best = &list[i]
		}
	}
	if best == nil && want != "" {
		return nil, fmt.Errorf("storage %q for the temporary data does not exist on this node", want)
	}
	if best != nil && (want != "" || best.Avail >= tempReserve(best.Total)+reserveMin) {
		if best.Avail < tempReserve(best.Total)+reserveMin {
			return nil, tooFull(best.Storage, best.Avail, best.Total)
		}
		return &tempStorage{ID: best.Storage, st: stores[best.Storage], total: best.Total}, nil
	}
	if err := os.MkdirAll(tempDir, 0o700); err != nil {
		return nil, err
	}
	free, total, err := diskSpace(tempDir)
	if err != nil {
		return nil, err
	}
	if free < tempReserve(total)+reserveMin {
		return nil, tooFull(tempDir, free, total)
	}
	return &tempStorage{total: total}, nil
}

func tooFull(where string, free, total uint64) error {
	return fmt.Errorf("%s has only %.1f GiB free for the temporary data of the backup, and %.1f GiB of them stay free for other uses; free some space or choose another storage in the job (Temporary data)",
		where, float64(free)/(1<<30), float64(tempReserve(total))/(1<<30))
}

// free is the space left on the storage.
func (s *tempStorage) free(ctx context.Context) (uint64, error) {
	if s.ID == "" {
		f, _, err := diskSpace(tempDir)
		return f, err
	}
	num := func(b []byte) (uint64, error) { return strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64) }
	switch s.st.Type {
	case "lvmthin":
		out, err := command(ctx, "lvs", "--noheadings", "--units", "b", "--nosuffix", "--separator", ",", "-o", "lv_size,data_percent,metadata_percent", s.st.Props["vgname"]+"/"+s.st.Props["thinpool"])
		if err != nil {
			return 0, err
		}
		return thinFree(string(out))
	case "zfspool":
		out, err := command(ctx, "zfs", "get", "-Hp", "-o", "value", "available", s.st.Props["pool"])
		if err != nil {
			return 0, err
		}
		return num(out)
	default:
		dir := s.st.Props["path"]
		if dir == "" {
			dir = "/mnt/pve/" + s.ID // nfs, cifs, cephfs, glusterfs
		}
		f, _, err := diskSpace(dir)
		return f, err
	}
}

// thinFree reads the free space of a thin pool from lvs (size in bytes, used
// data and metadata in percent). A pool short of metadata counts as full.
func thinFree(out string) (uint64, error) {
	f := strings.Split(strings.TrimSpace(out), ",")
	if len(f) != 3 {
		return 0, fmt.Errorf("lvs: %.100q", out)
	}
	size, err1 := strconv.ParseUint(strings.TrimSpace(f[0]), 10, 64)
	data, err2 := strconv.ParseFloat(strings.TrimSpace(f[1]), 64)
	meta, err3 := strconv.ParseFloat(strings.TrimSpace(f[2]), 64)
	if err := errors.Join(err1, err2, err3); err != nil {
		return 0, fmt.Errorf("lvs: %w", err)
	}
	if meta >= 95 || data >= 100 {
		return 0, nil
	}
	return uint64(float64(size) * (100 - max(data, 0)) / 100), nil
}

// tempItem is the ledger's record of a temporary image.
func tempItem(g Guest, name string) leftover.Item {
	return leftover.Item{Platform: leftover.Proxmox, Kind: leftover.KindDiskCopy, VM: strconv.Itoa(g.VMID), VMName: g.Name, Name: name, Detail: g.Type}
}

// tempPrefix begins the names of this node's temporary images of a guest. On
// a storage the nodes share, the clean-up of one node must not take away the
// images of a backup that another node makes of the same VM.
func tempPrefix(vmid int) string {
	return fmt.Sprintf("vm-%d-%s-%08x-", vmid, tempMark, crc32.ChecksumIEEE([]byte(LocalNode())))
}

// clear removes what an interrupted backup of the guest left on the storage;
// QEMU has let go of it. Once for all disks: every call of pvesm looks at the
// volume groups of the node, which takes long on a busy SAN.
func (s *tempStorage) clear(ctx context.Context, g Guest) error {
	if s.ID == "" {
		old, _ := filepath.Glob(filepath.Join(tempDir, tempPrefix(g.VMID)+"*"))
		for _, f := range old {
			if err := removeTemp(ctx, g, f); err != nil {
				return err
			}
		}
		return nil
	}
	vols, err := listVolumes(ctx, s.ID, g.VMID)
	if err != nil {
		return err
	}
	for _, v := range vols {
		if ourTemp(g.VMID, v) {
			if err := removeTemp(ctx, g, v); err != nil {
				return err
			}
		}
	}
	return nil
}

// listVolumes are the volume IDs of a guest on a storage.
func listVolumes(ctx context.Context, sid string, vmid int) ([]string, error) {
	out, err := command(ctx, "pvesm", "list", sid, "--vmid", strconv.Itoa(vmid))
	if err != nil {
		return nil, err
	}
	var vols []string
	for _, line := range strings.Split(string(out), "\n") {
		if f := strings.Fields(line); len(f) > 0 && strings.HasPrefix(f[0], sid+":") {
			vols = append(vols, f[0])
		}
	}
	return vols, nil
}

// create makes the temporary image number i for a disk of size bytes. On an
// error the image may exist: the caller removes a non-nil one.
func (s *tempStorage) create(ctx context.Context, g Guest, i int, size uint64) (*tempImage, error) {
	kib := (size + 1023) / 1024
	name := tempPrefix(g.VMID) + strconv.Itoa(i)
	if s.ID == "" {
		t := &tempImage{path: filepath.Join(tempDir, name+".raw")}
		t.name = t.path
		leftover.Add(ctx, tempItem(g, t.name))
		f, err := os.OpenFile(t.path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
		if err != nil {
			return t, err
		}
		return t, errors.Join(f.Truncate(int64(kib*1024)), f.Close()) // #nosec G115 -- disk sizes are below 2^63
	}
	vol := name
	if s.st.Type != "lvmthin" && s.st.Type != "zfspool" { // files
		name += ".raw"
		vol = strconv.Itoa(g.VMID) + "/" + name
	}
	t := &tempImage{name: s.ID + ":" + vol}
	leftover.Add(ctx, tempItem(g, t.name))
	if _, err := command(ctx, "pvesm", "alloc", s.ID, strconv.Itoa(g.VMID), name, strconv.FormatUint(kib, 10), "--format", "raw"); err != nil {
		return t, err
	}
	var err error
	if t.path, err = volumePath(ctx, t.name); err != nil {
		return t, err
	}
	if s.st.Type == "lvmthin" {
		_, _ = command(ctx, "lvchange", "-ay", "-K", s.st.Props["vgname"]+"/"+name)
	}
	return t, waitPath(ctx, t.path)
}

// node is the QEMU block node of the image for a disk of size bytes.
func (t *tempImage) node(device string, size uint64) map[string]any {
	driver := "file"
	if strings.HasPrefix(t.path, "/dev/") {
		driver = "host_device"
	}
	return map[string]any{"driver": "raw", "node-name": device + fleeceSuffix, "size": size, "discard": "unmap",
		"file": map[string]any{"driver": driver, "filename": t.path, "discard": "unmap", "detect-zeroes": "off",
			"cache": map[string]any{"direct": false, "no-flush": true}}}
}

// tempVolume is the volume ID of a temporary image of BackupZit.
var tempVolume = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9._-]*:(\d+/)?vm-\d+-` + tempMark + `-[0-9a-f]{8}-\d+(\.raw)?$`)

// ourTemp tells whether name is a temporary image of guest vmid: the
// clean-up removes nothing else, whatever the ledger says.
func ourTemp(vmid int, name string) bool {
	base := tempPrefix(vmid)
	if isFile(name) {
		return filepath.Dir(name) == filepath.Clean(tempDir) && strings.HasPrefix(filepath.Base(name), base)
	}
	return tempVolume.MatchString(name) && strings.Contains(name, base)
}

// removeTemp removes a temporary image that no QEMU uses and strikes it off
// the ledger.
func removeTemp(ctx context.Context, g Guest, name string) error {
	if !ourTemp(g.VMID, name) {
		return fmt.Errorf("%q is not a temporary image of BackupZit", name)
	}
	var err error
	if isFile(name) {
		if err = os.Remove(name); errors.Is(err, os.ErrNotExist) {
			err = nil
		}
	} else {
		err = freeVolume(ctx, g.VMID, name)
	}
	if err != nil {
		return err
	}
	leftover.Done(tempItem(g, name))
	return nil
}

// freeVolume removes a volume of a guest; one that does not exist is fine.
func freeVolume(ctx context.Context, vmid int, volid string) error {
	_, err := command(ctx, "pvesm", "free", volid)
	if err == nil {
		return nil
	}
	sid, _, _ := strings.Cut(volid, ":")
	vols, lerr := listVolumes(ctx, sid, vmid)
	if lerr != nil || slices.Contains(vols, volid) {
		return err
	}
	return nil
}

// guard ends the backup of a VM (with cause) when the space on the temporary
// storage gets short. It returns the function that stops watching.
func (s *tempStorage) guard(ctx context.Context, cancel context.CancelCauseFunc) (stop func()) {
	gctx, end := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(guardEvery)
		defer t.Stop()
		failed := 0
		for {
			select {
			case <-gctx.Done():
				return
			case <-t.C:
			}
			free, err := s.free(gctx)
			switch {
			case gctx.Err() != nil:
				return
			case err != nil:
				if failed++; failed >= 15 {
					cancel(fmt.Errorf("the free space of %s for the temporary data cannot be read: %w", s, err))
					return
				}
			case free < tempReserve(s.total):
				cancel(fmt.Errorf("the VM changed so much data during the backup that %s ran short of space (%.1f GiB left); the VM goes on, only its backup was given up. Free some space there, choose another storage in the job (Temporary data) or run the backup when the VM writes less",
					s, float64(free)/(1<<30)))
				return
			default:
				failed = 0
			}
		}
	}()
	return func() { end(); <-done }
}

// isFile tells a file in the agent's folder from a Proxmox VE volume.
func isFile(name string) bool { return strings.HasPrefix(name, "/") || filepath.IsAbs(name) }
