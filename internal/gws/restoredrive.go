package gws

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/max-zit/backupzit/internal/repo"
)

// Files go through resumable uploads, small ones too. Every file and folder
// gets an ID Google made beforehand, so a try whose answer was lost does
// not put it there twice.
//
// Google documents are Office files in a backup and stay Office files: a
// conversion back would change them again and could fail, and Drive opens
// and edits Office files as they are.

const (
	restoreFolderType = "application/vnd.google-apps.folder"

	// rstUploadUnit: every part but the last is a multiple of 256 KiB.
	rstUploadUnit = 256 << 10

	rstDriveWorkers = 4
	// rstPartTime bounds sending one part.
	rstPartTime = 15 * time.Minute
	// rstSessions is how many upload sessions one file may use up.
	rstSessions = 4
)

// rstPartSize is the size of a part, times rstDriveWorkers in memory. A
// variable for tests.
var rstPartSize = 32 * rstUploadUnit

// rstOfficeTypes are named to Google, which else may see only a ZIP file.
var rstOfficeTypes = map[string]string{
	".docx": "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
	".xlsx": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
	".pptx": "application/vnd.openxmlformats-officedocument.presentationml.presentation",
}

// rstTree is the restore's folder in the My Drive of an account.
type rstTree struct {
	x    *restorer
	s    *Session
	ids  map[string]string // folder path -> ID, "" is the restore's own
	bufs [rstDriveWorkers][]byte

	mu    sync.Mutex
	spare []string // IDs for new files
}

func (x *restorer) drive(ctx context.Context, part *rstPart) error {
	key := strings.ToLower(part.to)
	d := x.drives[key]
	if d == nil {
		s, err := x.session(ctx, part.to, ScopeRestoreDrive)
		if err != nil {
			return err
		}
		d = &rstTree{x: x, s: s, ids: map[string]string{}}
		id, err := d.create(ctx, "", x.name)
		if err != nil {
			return x.ends(err, "no folder can be made in the My Drive of "+part.to)
		}
		d.ids[""] = id
		x.drives[key] = d
		x.place("folder %q in the My Drive of %s", x.name, part.to)
	}
	return x.walk(ctx, part, func(comps []string, files []repo.Node) error {
		at := strings.Join(append([]string{part.path()}, comps...), "/")
		parent, err := d.folder(ctx, append(part.below[:len(part.below):len(part.below)], comps...))
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			var stop *rstStop
			if err = x.judge(err); errors.As(err, &stop) || errors.Is(err, errRestoreGate) {
				return err
			}
			x.fail(at, fmt.Errorf("the folder could not be made, its %d files were not restored: %w", len(files), err))
			return nil
		}
		return rstEach(ctx, x, rstDriveWorkers, files, func(f repo.Node) string { return at + "/" + f.Name },
			func(ctx context.Context, w int, f repo.Node) error { return d.file(ctx, w, parent, &f) })
	})
}

// newID takes one of the IDs Google makes for new files.
func (d *rstTree) newID(ctx context.Context) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.spare) == 0 {
		var a struct {
			IDs []string `json:"ids"`
		}
		if err := d.x.call(ctx, d.s, http.MethodGet, DriveURL+"/drive/v3/files/generateIds?count=100&space=drive&type=files", nil, &a); err != nil {
			return "", err
		}
		for _, id := range a.IDs {
			if rstFileID(id) {
				d.spare = append(d.spare, id)
			}
		}
		if len(d.spare) == 0 {
			return "", errors.New("Google sent no IDs for new files")
		}
	}
	id := d.spare[0]
	d.spare = d.spare[1:]
	return id, nil
}

func rstFileID(s string) bool {
	return len(s) >= 5 && len(s) <= 200 && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-") == ""
}

// create makes a folder, in the root of My Drive without a parent. Drive
// allows the same name twice, so nothing that is there is touched.
func (d *rstTree) create(ctx context.Context, parent, name string) (string, error) {
	id, err := d.newID(ctx)
	if err != nil {
		return "", err
	}
	b := map[string]any{"id": id, "name": name, "mimeType": restoreFolderType}
	if parent != "" {
		b["parents"] = []string{parent}
	}
	// Domains may show new files to everybody by default; these stay
	// private.
	err = d.x.call(ctx, d.s, http.MethodPost, DriveURL+"/drive/v3/files?fields=id&ignoreDefaultVisibility=true", b, nil)
	if err != nil && !rstIsConflict(err) { // 409: made by a try whose answer was lost
		return "", err
	}
	d.x.gate.add("folder", id)
	return id, nil
}

// folder is the ID of a folder below the restore's own, made if needed.
func (d *rstTree) folder(ctx context.Context, comps []string) (string, error) {
	at, id := "", d.ids[""]
	for _, c := range comps {
		if at += "/" + c; d.ids[at] == "" {
			n, err := d.create(ctx, id, c)
			if err != nil {
				return "", err
			}
			d.ids[at] = n
		}
		id = d.ids[at]
	}
	return id, nil
}

// rstGone: the upload session ended; the file starts again.
type rstGone struct{ why error }

func (e *rstGone) Error() string { return "Google ended the upload several times: " + e.why.Error() }
func (e *rstGone) Unwrap() error { return e.why }

func (d *rstTree) file(ctx context.Context, w int, parent string, f *repo.Node) error {
	id, err := d.newID(ctx)
	if err != nil {
		return err
	}
	for try := 1; ; try++ {
		err := d.upload(ctx, w, id, parent, f)
		var gone *rstGone
		switch {
		case rstIsConflict(err):
			// A try before may have finished the file. Only Google's word
			// that it is there and complete counts.
			there, serr := d.there(ctx, id, f.Size)
			if serr != nil {
				return serr
			}
			if there {
				d.x.sent(int64(f.Size)) // #nosec G115 -- file sizes are below 2^63
				return nil
			}
			if try < rstSessions {
				if id, err = d.newID(ctx); err != nil {
					return err
				}
				continue
			}
		case errors.As(err, &gone) && try < rstSessions:
			if err := sleep(ctx, retryWait(try, "")); err != nil {
				return err
			}
			continue
		}
		return err
	}
}

// there asks whether the restore's own file id exists with all its bytes.
func (d *rstTree) there(ctx context.Context, id string, size uint64) (bool, error) {
	d.x.gate.add("file", id)
	var a struct {
		ID   string `json:"id"`
		Size string `json:"size"`
	}
	err := d.x.call(ctx, d.s, http.MethodGet, DriveURL+"/drive/v3/files/"+id+"?fields=id,size", nil, &a)
	if IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	n, err := strconv.ParseUint(a.Size, 10, 64)
	return a.ID == id && err == nil && n == size, nil
}

// upload sends a file in one upload session.
func (d *rstTree) upload(ctx context.Context, w int, id, parent string, f *repo.Node) (err error) {
	var counted int64
	defer func() {
		if err != nil && counted > 0 {
			d.x.sent(-counted) // the file starts again, or is left out
		}
	}()
	meta := map[string]any{"id": id, "name": f.Name, "parents": []string{parent}}
	if !f.ModTime.IsZero() && f.ModTime.Year() >= 1970 && f.ModTime.Year() < 10000 {
		meta["modifiedTime"] = f.ModTime.UTC().Format("2006-01-02T15:04:05.000Z")
	}
	if t := rstOfficeTypes[strings.ToLower(path.Ext(f.Name))]; t != "" {
		meta["mimeType"] = t
	}
	size := int64(f.Size) // #nosec G115 -- file sizes are below 2^63
	resp, err := d.x.send(ctx, d.s, http.MethodPost, DriveURL+"/upload/drive/v3/files?uploadType=resumable&fields=id&ignoreDefaultVisibility=true",
		meta, map[string]string{"X-Upload-Content-Length": strconv.FormatInt(size, 10)})
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	addr, done, err := d.x.gate.upload(resp.Header.Get("Location"))
	if err != nil {
		return err
	}
	defer done()
	src := d.x.open(ctx, f)
	if want := int(min(int64(rstPartSize), size)); cap(d.bufs[w]) < want {
		d.bufs[w] = make([]byte, want)
	}
	for off := int64(0); ; {
		buf := d.bufs[w][:min(int64(rstPartSize), size-off)]
		if _, err := io.ReadFull(src, buf); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			var bad *rstSourceError
			if !errors.As(err, &bad) {
				err = &rstSourceError{err}
			}
			return err
		}
		if err := d.part(ctx, addr, buf, off, size); err != nil {
			return err
		}
		off += int64(len(buf))
		counted = off
		d.x.sent(int64(len(buf)))
		if off == size {
			return nil
		}
	}
}

// part uploads the bytes from off, going on after a lost connection where
// Google says.
func (d *rstTree) part(ctx context.Context, addr string, buf []byte, off, size int64) error {
	end := off + int64(len(buf))
	ask := false // where to go on, without data
	for try := 0; ; try++ {
		a := d.put(ctx, addr, buf, off, size, ask)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		switch {
		case a.status == http.StatusOK, a.status == http.StatusCreated:
			if end == size {
				return nil
			}
			return &rstGone{errors.New("it ended before the last part")}
		case a.status == http.StatusPermanentRedirect:
			ask = false
			switch {
			case a.next == end && end < size:
				return nil
			case a.next < off || a.next > end || a.next < end && a.next%rstUploadUnit != 0:
				return &rstGone{errors.New("Google asks for a part that was sent before")}
			case a.next == end && size > 0:
				ask = true // everything is there, but the file not finished
			}
			if try >= maxTries {
				return &rstGone{errors.New("the upload does not go on")}
			}
			if a.next > off {
				buf, off = buf[a.next-off:], a.next
				if !ask {
					try = -1 // it goes on
					continue
				}
			}
			if err := sleep(ctx, retryWait(try, "")); err != nil {
				return err
			}
			continue
		case errors.Is(a.err, errRestoreGate):
			return a.err
		case a.status == http.StatusNotFound, a.status == http.StatusGone:
			return &rstGone{a.err}
		}
		var e *Error
		slow := a.status == http.StatusTooManyRequests || errors.As(a.err, &e) && rateReason(e.Reason)
		if !slow && a.status >= 400 && a.status < 500 && a.status != http.StatusRequestTimeout {
			var stop *rstStop
			if errors.As(d.x.judge(a.err), &stop) {
				return a.err
			}
			// Google's guide: after any other refusal start a new session.
			return &rstGone{a.err}
		}
		if try >= maxTries {
			return a.err
		}
		wait := retryWait(try, a.after)
		if slow || a.status == http.StatusServiceUnavailable {
			d.x.c.mu.Lock()
			d.x.c.throttled++
			d.x.c.waited += wait
			d.x.c.mu.Unlock()
		}
		if err := sleep(ctx, wait); err != nil {
			return err
		}
		ask = true
	}
}

// rstAnswer is the answer to a part; status is 0 without one.
type rstAnswer struct {
	status int
	next   int64 // the first byte Google does not have yet (308)
	after  string
	err    error
}

// put sends buf as the bytes from off, or asks what Google has.
func (d *rstTree) put(ctx context.Context, addr string, buf []byte, off, size int64, ask bool) rstAnswer {
	ctx, cancel := context.WithTimeout(ctx, rstPartTime)
	defer cancel()
	var body io.Reader
	if !ask && len(buf) > 0 {
		body = bytes.NewReader(buf)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, addr, body)
	if err != nil {
		return rstAnswer{err: errors.New("the upload address cannot be used")}
	}
	// No Authorization: the address itself is the right to write the file.
	switch {
	case ask:
		req.Header.Set("Content-Range", fmt.Sprintf("bytes */%d", size))
	case len(buf) > 0: // an empty file has no range
		req.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", off, off+int64(len(buf))-1, size))
	}
	resp, err := d.x.c.http.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // without the address
		}
		return rstAnswer{err: &rstNetError{err}}
	}
	defer resp.Body.Close()
	a := rstAnswer{status: resp.StatusCode, after: resp.Header.Get("Retry-After")}
	switch resp.StatusCode {
	case http.StatusOK, http.StatusCreated:
	case http.StatusPermanentRedirect: // "resume incomplete"
		if r := resp.Header.Get("Range"); r != "" {
			_, last, _ := strings.Cut(strings.TrimPrefix(r, "bytes="), "-")
			n, err := strconv.ParseInt(last, 10, 64)
			if err != nil || n < 0 || n >= size {
				a.next = -1 // no such part: the session is of no use
			} else {
				a.next = n + 1
			}
		}
	default:
		a.err = readError(resp)
		return a
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20)) // keeps the connection
	return a
}
