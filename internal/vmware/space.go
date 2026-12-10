package vmware

import (
	"context"
	"fmt"
	"strconv"

	"github.com/vmware/govmomi/property"
	"github.com/vmware/govmomi/view"
	"github.com/vmware/govmomi/vim25/methods"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/types"

	"github.com/max-zit/backupzit/internal/repo"
)

// A full datastore pauses every VM on it: a restore checks the free space
// before it creates anything and refuses one that would fill it.

// spaceReserveMax caps the space a restore leaves free on a datastore (10 %
// of the datastore, at most this).
const spaceReserveMax = 4 << 30

// restoreData is the data a restore writes for a disk image: the blocks
// that hold data (zero blocks are not written), at most the disk's size.
// Without a recorded amount the whole disk counts.
func restoreData(img *repo.DiskImage) uint64 {
	var n uint64
	for _, p := range img.Partitions {
		n += p.StoredBytes
	}
	if n == 0 || n > img.Size {
		return img.Size
	}
	return n
}

// spaceNeed is the free space a restore of disks with this data needs on a
// datastore of this capacity. Through the API each disk is first uploaded
// as a sparse VMDK and then copied into a thin disk, one disk after the
// other: the largest disk is there twice for a while. Over SSH the data is
// written into the thin disk directly.
func spaceNeed(data []uint64, api bool, capacity uint64) (need, reserve uint64) {
	var total, largest uint64
	for _, d := range data {
		total += d
		largest = max(largest, d)
	}
	need = total
	if api {
		need += largest
	}
	reserve = min(capacity/10, spaceReserveMax)
	return need + reserve, reserve
}

// refreshDatastore asks vSphere to update a datastore's free space, which it
// caches (best effort: a host whose API is read-only may refuse it). A
// variable for tests.
var refreshDatastore = func(ctx context.Context, c *Client, ref types.ManagedObjectReference) {
	_, _ = methods.RefreshDatastoreStorageInfo(ctx, c.vim, &types.RefreshDatastoreStorageInfo{This: ref})
}

// checkSpace refuses a restore that would leave datastore ds with less than
// the reserve free; data is what each disk restored onto it writes.
func (c *Client) checkSpace(ctx context.Context, ds string, data []uint64) error {
	if len(data) == 0 {
		return nil
	}
	// The datastore by name anywhere in the datacenter (also in folders).
	v, err := view.NewManager(c.vim).CreateContainerView(ctx, c.dc.Reference(), []string{"Datastore"}, true)
	if err != nil {
		return fmt.Errorf("read the free space of datastore %s: %w", ds, err)
	}
	defer func() { _ = v.Destroy(context.Background()) }()
	var dss []mo.Datastore
	if err := v.Retrieve(ctx, []string{"Datastore"}, []string{"name"}, &dss); err != nil {
		return fmt.Errorf("read the free space of datastore %s: %w", ds, err)
	}
	var ref *types.ManagedObjectReference
	for i := range dss {
		if dss[i].Name == ds {
			ref = &dss[i].Self
		}
	}
	if ref == nil {
		return fmt.Errorf("datastore %s is not available", ds)
	}
	refreshDatastore(ctx, c, *ref)
	var m mo.Datastore
	if err := property.DefaultCollector(c.vim).RetrieveOne(ctx, *ref, []string{"summary"}, &m); err != nil {
		return fmt.Errorf("read the free space of datastore %s: %w", ds, err)
	}
	capacity, free := uint64(max(m.Summary.Capacity, 0)), uint64(max(m.Summary.FreeSpace, 0)) // #nosec G115 -- not negative
	need, reserve := spaceNeed(data, c.useAPI, capacity)
	if free < need {
		how := ""
		if c.useAPI {
			how = ", the upload of a disk temporarily takes about twice its data"
		}
		return fmt.Errorf("datastore %s has %s free: the restore needs about %s (%s for the disks%s, and %s that stays free); free space or choose another datastore",
			ds, gib(free), gib(need), gib(need-reserve), how, gib(reserve))
	}
	return nil
}

func gib(n uint64) string { return strconv.FormatFloat(float64(n)/(1<<30), 'f', 1, 64) + " GiB" }
