package vmware

import (
	"bytes"
	"context"
	"os"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/diskimg"
	"github.com/max-zit/backupzit/internal/repo"
)

// Compares two copies of the same disk made in the lab, one by vCenter
// (SEsparse) and one by the ESXi host (flat), byte by byte (#200).
//
//	BACKUPZIT_TEST_VCENTER=host BACKUPZIT_TEST_VCENTER_USER=... BACKUPZIT_TEST_VCENTER_PASSWORD=...
//	BACKUPZIT_TEST_COPY="[ds] a.vmdk" BACKUPZIT_TEST_FLAT="[ds] b.vmdk"
func TestLiveSESparse(t *testing.T) {
	host := os.Getenv("BACKUPZIT_TEST_VCENTER")
	if host == "" {
		t.Skip("set BACKUPZIT_TEST_VCENTER to run")
	}
	ctx := context.Background()
	c, err := Connect(ctx, Conn{Host: host, User: os.Getenv("BACKUPZIT_TEST_VCENTER_USER"), Password: os.Getenv("BACKUPZIT_TEST_VCENTER_PASSWORD"), Method: MethodAPI, Thumbprint: os.Getenv("BACKUPZIT_TEST_VCENTER_THUMBPRINT")})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Logout()
	a, err := parseDSPath(os.Getenv("BACKUPZIT_TEST_COPY"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := parseDSPath(os.Getenv("BACKUPZIT_TEST_FLAT"))
	if err != nil {
		t.Fatal(err)
	}
	x, err := c.diskExtent(ctx, a)
	if err != nil || x.kind != "SESPARSE" {
		t.Fatalf("%+v %v", x, err)
	}
	ra, err := c.openCopy(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	rb, err := c.openCopy(ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	size, step := x.sectors*512, int64(32<<20)
	ba, bb := make([]byte, step), make([]byte, step)
	var used, compared int64
	start := time.Now()
	for off := int64(0); off < size; off += step {
		n := min(step, size-off)
		if _, err := ra.ReadAt(ba[:n], off); err != nil {
			t.Fatal(err)
		}
		// Of the parts without data only some are compared: the lab is slow.
		if len(bytes.Trim(ba[:n], "\x00")) == 0 && off/step%8 != 0 {
			continue
		}
		compared += n
		if _, err := rb.ReadAt(bb[:n], off); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(ba[:n], bb[:n]) {
			i := 0
			for ba[i] == bb[i] {
				i++
			}
			t.Fatalf("the disks differ at %d", off+int64(i))
		}
		for i := int64(0); i < n; i += 4096 {
			if !bytes.Equal(ba[i:i+4096], make([]byte, 4096)) {
				used += 4096
			}
		}
	}
	t.Logf("%d of %d MiB compared and equal, %d MiB of them data, in %s", compared>>20, size>>20, used>>20, time.Since(start).Round(time.Second))
}

// Backs up a snapshot's delta through vCenter the way a run does (copy on
// the datastore, read, store) and compares what is in the repository with a
// flat copy of the same disk (#200). BACKUPZIT_TEST_DELTA is the delta's
// descriptor, the other variables as above.
func TestLiveDeltaThroughVCenter(t *testing.T) {
	host, delta := os.Getenv("BACKUPZIT_TEST_VCENTER"), os.Getenv("BACKUPZIT_TEST_DELTA")
	if host == "" || delta == "" {
		t.Skip("set BACKUPZIT_TEST_VCENTER and BACKUPZIT_TEST_DELTA to run")
	}
	ctx := context.Background()
	c, err := Connect(ctx, Conn{Host: host, User: os.Getenv("BACKUPZIT_TEST_VCENTER_USER"), Password: os.Getenv("BACKUPZIT_TEST_VCENTER_PASSWORD"), Method: MethodAPI, Thumbprint: os.Getenv("BACKUPZIT_TEST_VCENTER_THUMBPRINT")})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Logout()
	b, err := parseDSPath(os.Getenv("BACKUPZIT_TEST_FLAT"))
	if err != nil {
		t.Fatal(err)
	}
	x, err := c.diskExtent(ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	size := uint64(x.sectors * 512) // #nosec G115 -- from the lab
	be, err := backend.OpenLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Init(ctx, be)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	v := VM{Name: "live", UUID: "00000000-live-test"}
	p := diskPlan{disk: Disk{Key: "scsi0:0", File: delta, Capacity: size, Delta: true}, chain: true, volume: b.String(), areas: []diskimg.Area{{Length: size}}, method: "whole disk"}
	start := time.Now()
	if err := c.cloneDisk(ctx, v, &p); err != nil {
		t.Fatal(err)
	}
	made, err := c.diskExtent(ctx, *p.clone)
	t.Logf("copied in %s as %q (%v)", time.Since(start).Round(time.Second), made.createType, err)
	sn := &repo.Snapshot{}
	_, serr := c.storeDisk(ctx, r, v, p, sn, nil)
	if err := c.deleteCopy(ctx, v, *p.clone); err != nil {
		t.Errorf("delete the copy: %v", err)
	}
	if ok, err := c.fileExists(ctx, *p.clone); ok || err != nil {
		t.Errorf("the copy is still there (%v)", err)
	}
	if serr != nil {
		t.Fatal(serr)
	}
	if err := r.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	t.Logf("stored after %s", time.Since(start).Round(time.Second))
	flat, err := c.openCopy(ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	part := &sn.Images[0].Partitions[0]
	ids, err := r.LoadBlockMap(ctx, part)
	if err != nil {
		t.Fatal(err)
	}
	bs, data := int64(part.BlockSize), 0
	buf := make([]byte, bs)
	for i, id := range ids {
		if id.IsNull() && i%64 != 0 {
			continue // of the empty parts only some: the lab is slow
		}
		want := make([]byte, bs)
		if !id.IsNull() {
			data++
			if want, err = r.LoadBlob(ctx, repo.DataBlob, id); err != nil {
				t.Fatal(err)
			}
		}
		if n, err := flat.ReadAt(buf[:len(want)], int64(i)*bs); err != nil || !bytes.Equal(buf[:n], want) {
			t.Fatalf("block %d differs (%v)", i, err)
		}
	}
	t.Logf("%d of %d blocks hold data and are equal, %s", data, len(ids), time.Since(start).Round(time.Second))
}
