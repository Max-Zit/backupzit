package m365

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/max-zit/backupzit/internal/repo"
)

// Files go through upload sessions, small ones too: a plain upload replaces
// a file of the same name unless told otherwise and cannot keep the
// modification time (setting it later would need a call that can also
// rename and move). Only empty files, which a session does not take, are
// uploaded plainly.

const (
	// uploadUnit: every part but the last is a multiple of 320 KiB.
	uploadUnit = 320 << 10
	uploadPart = 16 * uploadUnit // 5 MiB, times uploadWorkers in memory

	uploadWorkers = 4
)

// uploadPartSize is uploadPart; tests make it smaller.
var uploadPartSize = uploadPart

// errSessionGone: the upload session ended; the file starts again.
var errSessionGone = errors.New("Microsoft 365 ended the upload several times")

type driveRestore struct {
	x     *restore
	scope string
	id    string // drive
	bufs  [uploadWorkers][]byte
}

func (x *restore) drive(ctx context.Context, part *restorePart) error {
	d := &driveRestore{x: x, scope: x.plan.graphScopes()}
	where, sub := "the OneDrive of "+part.to, []string(nil)
	skip := 2
	if part.kind == OneDriveDir {
		var a struct {
			ID string `json:"id"`
		}
		if err := x.s.call(ctx, d.scope, http.MethodGet, part.user()+"/drive?$select=id", nil, &a); err != nil {
			return partErr(err, "the restore account cannot open the OneDrive of "+part.to+" (it must be allowed to edit it; if the account was deleted since the backup, or its address has changed since a backup made before 0.84, enter the account to restore to as the destination)")
		}
		d.id = a.ID
	} else {
		skip = 3
		lib, err := x.library(ctx, d.scope, part)
		if err != nil {
			return partErr(err, "the restore account cannot open the SharePoint site "+part.to+" (it must be a member; if the site was deleted since the backup, or its address has changed since a backup made before 0.84, enter the site to restore to as the destination; otherwise, add the delegated permission Sites.Read.All to the restore app)")
		}
		d.id = lib.ID
		where = fmt.Sprintf("the library %q of %s", lib.Name, part.to)
		if cleanName(lib.Name, 120) != part.comps[2] {
			sub = []string{part.comps[2]} // no such library there: a folder for it
		}
	}
	if d.id == "" {
		return &stopPart{errors.New("Microsoft Graph did not name the drive")}
	}
	root, rootName, err := d.folder(ctx, "root", x.name)
	if err != nil {
		return partErr(err, "no folder can be made in "+where)
	}
	x.place("folder %q in %s", rootName, where)
	ids := map[string]string{"": root}
	folder := func(comps []string) (string, error) {
		at, id := "", root
		for _, c := range comps {
			at += "/" + c
			if ids[at] == "" {
				n, _, err := d.folder(ctx, id, c)
				if err != nil {
					return "", err
				}
				ids[at] = n
			}
			id = ids[at]
		}
		return id, nil
	}
	return x.plan.walk(ctx, x.r, part, func(comps []string, files []*repo.Node) error {
		parent, err := folder(append(sub[:len(sub):len(sub)], comps[skip:]...))
		if err != nil {
			var ge *Error
			if !errors.As(err, &ge) || full(err) {
				return partErr(err, "no folder can be made in "+where)
			}
			x.fail(strings.Join(comps, "/"), fmt.Errorf("the folder could not be made, its %d files were not restored: %w", len(files), err))
			return nil
		}
		return x.each(ctx, uploadWorkers, comps, files, func(ctx context.Context, w int, f *repo.Node) error {
			err := d.file(ctx, w, parent, f)
			if full(err) {
				return &stopPart{fmt.Errorf("no space left in %s: %w", where, err)}
			}
			return err
		})
	})
}

// full: the drive or mailbox takes no more.
func full(err error) bool {
	var e *Error
	return errors.As(err, &e) && (e.Status == http.StatusInsufficientStorage || strings.EqualFold(e.Code, "quotaLimitReached") ||
		strings.EqualFold(e.Code, "insufficientStorage") || strings.EqualFold(e.Code, "ErrorQuotaExceeded"))
}

// library is the document library of the destination site with the name of
// the one in the backup, else the site's first.
func (x *restore) library(ctx context.Context, scope string, part *restorePart) (Drive, error) {
	path, err := siteDrivesPath(part.to, part.id)
	if err != nil {
		return Drive{}, err
	}
	var first Drive
	for pages := 0; path != "" && pages < 100; pages++ {
		var a struct {
			Value []Drive `json:"value"`
			Next  string  `json:"@odata.nextLink"`
		}
		if err := x.s.call(ctx, scope, http.MethodGet, path, nil, &a); err != nil {
			return Drive{}, err
		}
		for _, d := range a.Value {
			if cleanName(d.Name, 120) == part.comps[2] {
				return d, nil
			}
			if first.ID == "" {
				first = d
			}
		}
		if path = a.Next; path != "" {
			if err := checkNextLink(path); err != nil {
				return Drive{}, err
			}
		}
	}
	if first.ID == "" {
		return Drive{}, errors.New("the site has no document library this account can see")
	}
	return first, nil
}

// folder makes a new folder; Graph adds a number to a name that is taken.
func (d *driveRestore) folder(ctx context.Context, parent, name string) (id, made string, err error) {
	var a DriveItem
	err = d.x.s.call(ctx, d.scope, http.MethodPost, "/drives/"+url.PathEscape(d.id)+"/items/"+url.PathEscape(parent)+"/children",
		map[string]any{"name": cleanName(name, 250), "folder": map[string]any{}, conflictKey: "rename"}, &a)
	if err == nil && a.ID == "" {
		err = errors.New("Microsoft Graph did not name the new folder")
	}
	if err != nil {
		return "", "", err
	}
	d.x.folders.Add(1)
	if a.Name == "" {
		a.Name = name
	}
	return a.ID, a.Name, nil
}

func (d *driveRestore) file(ctx context.Context, w int, parent string, f *repo.Node) error {
	at := "/drives/" + url.PathEscape(d.id) + "/items/" + url.PathEscape(parent) + ":/" + url.PathEscape(cleanName(f.Name, 250)) + ":"
	if f.Size == 0 {
		return d.x.s.call(ctx, d.scope, http.MethodPut, at+"/content?"+conflictKey+"=rename", nil, nil)
	}
	conflict := "rename"
	for try := 0; ; try++ {
		sentAll, err := d.session(ctx, w, at, conflict, f)
		var e *Error
		if conflict == "fail" && errors.As(err, &e) && e.Status == http.StatusConflict {
			// The try before had finished the file after all.
			d.x.sent(int64(f.Size)) // #nosec G115 -- file sizes are below 2^63
			return nil
		}
		if !errors.Is(err, errSessionGone) || try == 2 {
			return err
		}
		if sentAll {
			// The answer to the last part was lost: if the file is there
			// now, it is complete, and must not come a second time.
			conflict = "fail"
		}
	}
}

// session uploads a file in one upload session. sentAll: the last part was
// sent, whatever came back.
func (d *driveRestore) session(ctx context.Context, w int, at, conflict string, f *repo.Node) (sentAll bool, err error) {
	var counted int64
	defer func() {
		if err != nil {
			d.x.sent(-counted) // the file starts again, or is left out
		}
	}()
	var a struct {
		URL string `json:"uploadUrl"`
	}
	item := map[string]any{conflictKey: conflict, "name": cleanName(f.Name, 250)}
	if !f.ModTime.IsZero() && f.ModTime.Year() > 1970 {
		item["fileSystemInfo"] = map[string]string{"lastModifiedDateTime": f.ModTime.UTC().Format(time.RFC3339)}
	}
	if err := d.x.s.call(ctx, d.scope, http.MethodPost, at+"/createUploadSession", map[string]any{"item": item}, &a); err != nil {
		return false, err
	}
	if err := d.x.gate.upload(a.URL, true); err != nil {
		return false, err
	}
	defer func() { _ = d.x.gate.upload(a.URL, false) }()
	src := d.x.open(ctx, f)
	size := int64(f.Size) // #nosec G115 -- file sizes are below 2^63
	if want := int(min(int64(uploadPartSize), size)); cap(d.bufs[w]) < want {
		d.bufs[w] = make([]byte, want)
	}
	for off := int64(0); off < size; {
		buf := d.bufs[w][:min(int64(uploadPartSize), size-off)]
		if n, err := io.ReadFull(src, buf); err != nil {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			return false, &sourceError{fmt.Errorf("the backup holds %d of its %d bytes: %w", off+int64(n), size, err)}
		}
		sentAll = off+int64(len(buf)) == size
		if err := d.part(ctx, a.URL, buf, off, size); err != nil {
			return sentAll, err
		}
		off += int64(len(buf))
		counted = off
		d.x.sent(int64(len(buf)))
	}
	return true, nil
}

// part uploads one part, going on after a lost connection where the server
// says.
func (d *driveRestore) part(ctx context.Context, u string, buf []byte, off, size int64) error {
	end := off + int64(len(buf))
	for try := 0; ; try++ {
		status, after, err := d.put(ctx, u, buf, off, size)
		if err == nil {
			if end == size && status == http.StatusAccepted {
				return errors.New("Microsoft 365 did not finish the file after its last part")
			}
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, errGate) || try >= maxTries {
			return err
		}
		switch {
		case status == http.StatusNotFound, status == http.StatusGone, status == http.StatusUnauthorized:
			return errSessionGone
		case status == http.StatusRequestedRangeNotSatisfiable: // it has some of it
		case status == 0, status == http.StatusTooManyRequests, status >= 500 && status != http.StatusInsufficientStorage:
			wait := retryWait(try, after)
			if status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable {
				d.x.s.slowed(wait)
			}
			if err := sleep(ctx, wait); err != nil {
				return err
			}
		default:
			return err
		}
		next, err := d.nextByte(ctx, u)
		switch {
		case errors.Is(err, errSessionGone):
			return err
		case err != nil:
			continue // asked again after the next try
		case next == end && end < size:
			return nil
		case next < off || next > end || (next-off)%uploadUnit != 0:
			return errSessionGone
		}
		if next < end {
			buf, off = buf[next-off:], next
		}
	}
}

// put sends buf as the bytes from off; status is 0 without an answer.
func (d *driveRestore) put(ctx context.Context, u string, buf []byte, off, size int64) (status int, after string, err error) {
	ctx, cancel := context.WithTimeout(ctx, uploadTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, u, bytes.NewReader(buf))
	if err != nil {
		return 0, "", plainErr(err)
	}
	// No Authorization: the address itself is the right to write.
	req.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", off, off+int64(len(buf))-1, size))
	resp, err := d.x.s.http.Do(req)
	if err != nil {
		return 0, "", plainErr(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return resp.StatusCode, resp.Header.Get("Retry-After"), readError(resp)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20)) // keeps the connection
	return resp.StatusCode, "", nil
}

// nextByte asks the session where to go on.
func (d *driveRestore) nextByte(ctx context.Context, u string) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, apiTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, plainErr(err)
	}
	resp, err := d.x.s.http.Do(req)
	if err != nil {
		return 0, plainErr(err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound, resp.StatusCode == http.StatusGone, resp.StatusCode == http.StatusUnauthorized:
		return 0, errSessionGone
	case resp.StatusCode >= 300:
		return 0, readError(resp)
	}
	var a struct {
		Next []string `json:"nextExpectedRanges"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&a); err != nil {
		return 0, err
	}
	if len(a.Next) == 0 {
		return 0, errSessionGone
	}
	from, _, _ := strings.Cut(a.Next[0], "-")
	return strconv.ParseInt(from, 10, 64)
}
