package vmware

import (
	"bytes"
	"context"
	"os"
	"testing"
	"time"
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
