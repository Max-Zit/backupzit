package m365

import (
	"context"
	"errors"
	"net/url"
)

// A drive is listed as a whole (0.84, #214): asked folder by folder, a drive
// of 10,000 folders takes 10,000 requests one after another, half an hour
// although nothing changed. The delta request without a token returns the
// current state of the whole drive page by page. No state is kept between
// backups, so none can be wrong. Each folder is compared with the number of
// entries Microsoft gives for it; one that does not match is asked on its own.

// flatItem is a drive item as the delta request returns it.
type flatItem struct {
	DriveItem
	Root   *struct{} `json:"root"`
	Parent struct {
		ID string `json:"id"`
	} `json:"parentReference"`
	Deleted *struct{} `json:"deleted"`
}

// maxDriveItems bounds the items held in memory, of all drives read at the
// same time (about 0.5 KB each); a drive for which there is no room is read
// folder by folder.
var maxDriveItems int64 = 500000

// driveListing is a drive listed as a whole.
type driveListing struct {
	held     int64                  // items counted in Client.held
	children map[string][]DriveItem // by the ID of the folder
}

// release gives the room of a listing back.
func (c *Client) release(l *driveListing) {
	if l != nil {
		c.held.Add(-l.held)
	}
}

var errOddListing = errors.New("the listing of the whole drive is not complete")

// listDrive lists a whole drive; an error means that it has to be read folder
// by folder.
func (c *Client) listDrive(ctx context.Context, drive string) (l *driveListing, err error) {
	var held int64
	defer func() {
		if err != nil {
			c.held.Add(-held)
			l = nil
		}
	}()
	items := map[string]flatItem{}
	var order []string
	err = list(ctx, c, "/drives/"+url.PathEscape(drive)+
		"/root/delta?$top=999&$select=id,name,size,lastModifiedDateTime,folder,package,file,root,parentReference,deleted", func(page []flatItem) error {
		held += int64(len(page))
		if c.held.Add(int64(len(page))) > maxDriveItems {
			return errOddListing
		}
		for _, it := range page {
			// The same item can come more than once: the last one counts.
			if _, seen := items[it.ID]; !seen {
				order = append(order, it.ID)
			}
			items[it.ID] = it
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	l = &driveListing{held: held, children: map[string][]DriveItem{}}
	root := false
	for _, id := range order {
		it := items[id]
		if it.Deleted != nil {
			continue
		}
		if it.Root != nil {
			root = true
			l.children["root"] = l.children[id]
			continue
		}
		p, ok := items[it.Parent.ID]
		if id == "" || it.Name == "" || !ok || p.Deleted != nil {
			return nil, errOddListing
		}
		key := it.Parent.ID
		if p.Root != nil {
			key = "root"
		}
		l.children[key] = append(l.children[key], it.DriveItem)
	}
	if !root {
		return nil, errOddListing
	}
	return l, nil
}

// of returns the entries of a folder; ok is false when they have to be asked
// for: the count does not match, or it is no ordinary folder (a notebook).
func (l *driveListing) of(folder DriveItem) (items []DriveItem, ok bool) {
	if l == nil || folder.Package != nil || folder.Folder == nil {
		return nil, false
	}
	items = l.children[folder.ID]
	return items, len(items) == folder.Folder.ChildCount
}
