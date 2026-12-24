package vmware

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// dsPath is a datastore path "[datastore] dir/file".
type dsPath struct{ DS, Path string }

func parseDSPath(s string) (dsPath, error) {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "[") {
		return dsPath{}, fmt.Errorf("not a datastore path: %q", s)
	}
	ds, p, ok := strings.Cut(s[1:], "]")
	if !ok {
		return dsPath{}, fmt.Errorf("not a datastore path: %q", s)
	}
	return dsPath{DS: ds, Path: strings.TrimSpace(p)}, nil
}

func (p dsPath) String() string { return "[" + p.DS + "] " + p.Path }

// Dir is the directory of the file.
func (p dsPath) Dir() string { return path.Dir(p.Path) }

// local is the path in the ESXi shell.
func (p dsPath) local() string { return "/vmfs/volumes/" + p.DS + "/" + p.Path }

func (p dsPath) join(name string) dsPath { return dsPath{DS: p.DS, Path: path.Join(p.Dir(), name)} }

// fileURL is the HTTPS address of a datastore file.
func (c *Client) fileURL(p dsPath) string {
	u := *c.vim.URL()
	u.Path = "/folder/" + strings.TrimPrefix(p.Path, "/")
	u.RawQuery = url.Values{"dcPath": {c.dc.Name()}, "dsName": {p.DS}}.Encode()
	return u.String()
}

// get downloads a (small) datastore file; a 401 because the session ended
// signs in again once.
func (c *Client) get(ctx context.Context, p dsPath) ([]byte, error) {
	var b []byte
	err := c.again(ctx, func() error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.fileURL(p), nil)
		if err != nil {
			return err
		}
		return c.vim.Do(ctx, req, func(resp *http.Response) error {
			if resp.StatusCode != http.StatusOK {
				return fmt.Errorf("download %s: %s", p, resp.Status)
			}
			var err error
			b, err = io.ReadAll(io.LimitReader(resp.Body, 64<<20))
			return err
		})
	})
	return b, err
}

// put uploads a (small) datastore file.
func (c *Client) put(ctx context.Context, p dsPath, data []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, c.fileURL(p), bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.ContentLength = int64(len(data))
	req.Header.Set("Content-Type", "application/octet-stream")
	return c.vim.Do(ctx, req, func(resp *http.Response) error {
		if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
			return fmt.Errorf("upload %s: %s", p, resp.Status)
		}
		return nil
	})
}

// fileReader reads a datastore file with HTTP range requests.
type fileReader struct {
	ctx context.Context
	c   *Client
	url string
}

// readTries is how often a part of a disk is asked for when the connection
// fails, readPause the wait before the next try. Variables for tests.
var (
	readTries = 5
	readPause = func(try int) time.Duration { return time.Duration(1<<try) * time.Second }
)

// errRead is a failed read; again tells whether another try may help.
type errRead struct {
	msg   string
	again bool
}

func (e *errRead) Error() string { return e.msg }

// ReadAt reads a part of the file, again when the connection fails on the
// way. io.EOF is returned only when the host says that the file ends there:
// the end of a disk is stored as zeros, so a connection cut off in the last
// part must never look like it.
func (r *fileReader) ReadAt(b []byte, off int64) (int, error) {
	n := 0
	for try := 0; n < len(b); try++ {
		k, err := r.readOnce(b[n:], off+int64(n))
		n += k
		if err == nil {
			break
		}
		if err == io.EOF {
			return n, io.EOF
		}
		if r.ctx.Err() != nil {
			return n, r.ctx.Err()
		}
		var re *errRead
		if !errors.As(err, &re) || !re.again || try+1 >= readTries {
			return n, err
		}
		if k >= 64<<10 {
			try = -1 // it goes on: only tries in a row with little data count
		}
		select {
		case <-r.ctx.Done():
			return n, r.ctx.Err()
		case <-time.After(readPause(max(try, 0))):
		}
		if sessionLost(err) {
			if lerr := r.c.ensureSession(r.ctx); lerr != nil {
				return n, fmt.Errorf("%v; %v", err, lerr)
			}
		}
	}
	return n, nil
}

func (r *fileReader) readOnce(b []byte, off int64) (n int, err error) {
	req, err := http.NewRequestWithContext(r.ctx, http.MethodGet, r.url, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", off, off+int64(len(b))-1))
	atEnd := false
	err = r.c.vim.Do(r.ctx, req, func(resp *http.Response) error {
		switch s := resp.StatusCode; {
		case s == http.StatusPartialContent:
		case s == http.StatusRequestedRangeNotSatisfiable:
			atEnd = true
			return nil
		default:
			return &errRead{"read disk: " + resp.Status, s >= 500 || s == http.StatusUnauthorized || s == http.StatusRequestTimeout || s == http.StatusTooManyRequests}
		}
		from, total := off, int64(-1) // without the header: size not known
		if h := resp.Header.Get("Content-Range"); h != "" {
			var ok bool
			if from, total, ok = contentRange(h); !ok {
				from = -1
			}
		}
		if from != off {
			return &errRead{msg: "read disk: the host sent another part of the file than asked for"}
		}
		var err error
		n, err = io.ReadFull(resp.Body, b)
		if err != nil && total >= 0 && off+int64(n) == total {
			atEnd = true
			return nil
		}
		return err
	})
	var re *errRead
	switch {
	case atEnd:
		return n, io.EOF
	case err == nil || errors.As(err, &re):
		return n, err
	}
	// Not wrapped: an error of the connection may hold an io.EOF, which is
	// no end of the disk.
	return n, &errRead{fmt.Sprintf("read disk: the connection failed: %v", err), true}
}

// contentRange reads "bytes 0-99/1234"; total is -1 when it is not known.
func contentRange(s string) (from, total int64, ok bool) {
	s, ok = strings.CutPrefix(strings.TrimSpace(s), "bytes ")
	if !ok {
		return 0, 0, false
	}
	part, size, ok := strings.Cut(s, "/")
	first, _, ok2 := strings.Cut(part, "-")
	if !ok || !ok2 {
		return 0, 0, false
	}
	from, err := strconv.ParseInt(strings.TrimSpace(first), 10, 64)
	if err != nil {
		return 0, 0, false
	}
	if total, err = strconv.ParseInt(strings.TrimSpace(size), 10, 64); err != nil {
		total = -1
	}
	return from, total, true
}

// extentRe matches "RW 16777216 VMFS "name-flat.vmdk"".
var extentRe = regexp.MustCompile(`(?m)^(RW|RDONLY|NOACCESS)\s+(\d+)\s+(\w+)\s+"([^"]+)"`)

var (
	createTypeRe = regexp.MustCompile(`(?m)^createType="([^"]*)"`)
	parentCIDRe  = regexp.MustCompile(`(?m)^parentCID=([0-9a-fA-F]+)`)
)

// extent is what a disk's descriptor says about its data.
type extent struct {
	createType string
	kind       string // of the only extent, "" when there are several or none
	file       string
	sectors    int64
	child      bool // the disk holds only the changes to another one
}

// diskExtent reads a disk's descriptor.
func (c *Client) diskExtent(ctx context.Context, disk dsPath) (extent, error) {
	desc, err := c.get(ctx, disk)
	if err != nil {
		return extent{}, err
	}
	if len(desc) > 0 && !bytes.Contains(desc[:min(len(desc), 4096)], []byte("Disk DescriptorFile")) {
		return extent{}, fmt.Errorf("%s is not a VMDK descriptor", disk)
	}
	x := extent{createType: "unknown"}
	if m := createTypeRe.FindSubmatch(desc); m != nil {
		x.createType = string(m[1])
	}
	m := parentCIDRe.FindSubmatch(desc)
	x.child = m == nil || !strings.EqualFold(string(m[1]), "ffffffff")
	if ext := extentRe.FindAllSubmatch(desc, -1); len(ext) == 1 {
		x.kind, x.file = strings.ToUpper(string(ext[0][3])), string(ext[0][4])
		if x.sectors, err = strconv.ParseInt(string(ext[0][2]), 10, 64); err != nil {
			return extent{}, fmt.Errorf("%s: the size in the descriptor cannot be read", disk)
		}
	}
	return x, nil
}

// flat returns the data file of a thin or thick VMFS disk.
func (x extent) flat(disk dsPath) (dsPath, error) {
	if x.kind != "VMFS" {
		return dsPath{}, fmt.Errorf("%s is a %q disk; only flat VMFS disks can be read (consolidate or remove the VM's snapshots, RDMs are not supported)", disk, x.createType)
	}
	return disk.join(x.file), nil
}

// flatFile reads a disk's descriptor and returns its data file, which must
// be a single flat extent (thin or thick VMFS disks).
func (c *Client) flatFile(ctx context.Context, disk dsPath) (dsPath, error) {
	x, err := c.diskExtent(ctx, disk)
	if err != nil {
		return dsPath{}, err
	}
	return x.flat(disk)
}

// diskWriter writes blocks into a disk file on the host through a small
// helper running in the ESXi Python over SSH. Blocks never written stay
// unallocated in thin disks.
type diskWriter struct {
	mu    sync.Mutex
	w     *bufio.Writer
	stdin io.WriteCloser
	wait  func() error
	out   *bytes.Buffer
	err   error
}

const writerScript = `import os,sys,struct
fd=os.open(sys.argv[1],os.O_WRONLY)
r=sys.stdin.buffer
while True:
    h=r.read(12)
    if len(h)<12: sys.exit(2)
    off,n=struct.unpack('<QI',h)
    if n==0: break
    d=r.read(n)
    if len(d)!=n: sys.exit(3)
    while d:
        w=os.pwrite(fd,d,off)
        if w<=0: sys.exit(4)
        d=d[w:]
        off+=w
os.fsync(fd)
os.close(fd)
`

func (c *Client) openWriter(ctx context.Context, file dsPath) (*diskWriter, error) {
	cl, err := c.sshClient()
	if err != nil {
		return nil, err
	}
	s, err := cl.NewSession()
	if err != nil {
		return nil, err
	}
	stdin, err := s.StdinPipe()
	if err != nil {
		_ = s.Close()
		return nil, err
	}
	out := &bytes.Buffer{}
	s.Stdout, s.Stderr = out, out
	if err := s.Start("python3 -c " + sq(writerScript) + " " + sq(file.local())); err != nil {
		_ = s.Close()
		return nil, err
	}
	go func() {
		<-ctx.Done()
		_ = s.Close()
	}()
	return &diskWriter{w: bufio.NewWriterSize(stdin, 4<<20), stdin: stdin, out: out,
		wait: func() error { defer s.Close(); return s.Wait() }}, nil
}

func (w *diskWriter) WriteAt(b []byte, off int64) (int, error) {
	total := len(b)
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err != nil {
		return 0, w.err
	}
	for len(b) > 0 {
		n := min(len(b), 4<<20)
		var h [12]byte
		binary.LittleEndian.PutUint64(h[:8], uint64(off)) // #nosec G115 -- disk and datastore sizes from vSphere are within range
		binary.LittleEndian.PutUint32(h[8:], uint32(n))   // #nosec G115 -- disk and datastore sizes from vSphere are within range
		if _, err := w.w.Write(h[:]); err != nil {
			w.err = err
			return 0, err
		}
		if _, err := w.w.Write(b[:n]); err != nil {
			w.err = err
			return 0, err
		}
		b, off = b[n:], off+int64(n)
	}
	return total, nil
}

// Close finishes the stream and reports whether all data arrived.
func (w *diskWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	var h [12]byte
	binary.LittleEndian.PutUint64(h[:8], 0)
	_, _ = w.w.Write(h[:])
	if err := w.w.Flush(); err != nil && w.err == nil {
		w.err = err
	}
	_ = w.stdin.Close()
	err := w.wait()
	if w.err != nil {
		return w.err
	}
	// The helper exits with 0 only after the end marker; ESXi may drop its
	// output after a large upload, so the exit status is what counts.
	if err != nil {
		return fmt.Errorf("writing the disk on the host failed: %v %s", err, strings.TrimSpace(lastLines(w.out.String(), 3)))
	}
	return nil
}
