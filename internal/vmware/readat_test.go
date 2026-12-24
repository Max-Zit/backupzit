package vmware

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/vmware/govmomi/vim25"
	"github.com/vmware/govmomi/vim25/soap"
)

// diskServer serves one file with range requests; hook may break an answer.
func diskServer(t *testing.T, data []byte, hook func(n int, w http.ResponseWriter, from, to int) bool) *fileReader {
	t.Helper()
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n++
		var from, to int
		if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &from, &to); err != nil {
			t.Errorf("range %q", r.Header.Get("Range"))
		}
		if from >= len(data) {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		to = min(to, len(data)-1)
		if hook != nil && hook(n, w, from, to) {
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, to, len(data)))
		w.Header().Set("Content-Length", fmt.Sprint(to-from+1))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(data[from : to+1])
	}))
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	old := readPause
	readPause = func(int) time.Duration { return time.Millisecond }
	t.Cleanup(func() { readPause = old })
	return &fileReader{ctx: context.Background(), c: &Client{vim: &vim25.Client{Client: soap.NewClient(u, true)}}, url: srv.URL + "/folder/x"}
}

func cutAt(w http.ResponseWriter, data []byte, from, to, sent, total int) bool {
	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, to, total))
	w.Header().Set("Content-Length", fmt.Sprint(to-from+1))
	w.WriteHeader(http.StatusPartialContent)
	_, _ = w.Write(data[from : from+sent])
	w.(http.Flusher).Flush()
	panic(http.ErrAbortHandler)
}

// Only the real end of the file is io.EOF: the end of a disk is stored as
// zeros, so a connection cut off there made a backup that looked good and had
// lost the end of the disk.
func TestReadDiskCutOff(t *testing.T) {
	data := bytes.Repeat([]byte("0123456789abcdef"), 40000)
	b := make([]byte, len(data))

	r := diskServer(t, data, func(n int, w http.ResponseWriter, from, to int) bool {
		return n == 1 && cutAt(w, data, from, to, 300000, len(data))
	})
	if n, err := r.ReadAt(b, 0); n != len(data) || err != nil || !bytes.Equal(b, data) {
		t.Fatalf("cut off once: %d bytes, %v", n, err)
	}

	for name, hook := range map[string]func(int, http.ResponseWriter, int, int) bool{
		"always cut off": func(_ int, w http.ResponseWriter, from, to int) bool { return cutAt(w, data, from, to, 10, len(data)) },
		"no answer":      func(int, http.ResponseWriter, int, int) bool { panic(http.ErrAbortHandler) },
		"cut off, size not told": func(_ int, w http.ResponseWriter, from, _ int) bool {
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(data[from : from+10])
			return true
		},
		"another part": func(_ int, w http.ResponseWriter, from, to int) bool {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from+16, to, len(data)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(data[from+16 : to+1])
			return true
		},
		"unavailable": func(_ int, w http.ResponseWriter, _, _ int) bool { w.WriteHeader(503); return true },
	} {
		r := diskServer(t, data, hook)
		n, err := r.ReadAt(b, 0)
		if err == nil || errors.Is(err, io.EOF) || n == len(data) {
			t.Errorf("%s: %d bytes, %v", name, n, err)
		}
	}

	r = diskServer(t, data, nil)
	if n, err := r.ReadAt(b, 16); n != len(data)-16 || err != io.EOF {
		t.Errorf("past the end: %d %v", n, err)
	}
	if n, err := r.ReadAt(b[:10], int64(len(data))); n != 0 || err != io.EOF {
		t.Errorf("at the end: %d %v", n, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	r = diskServer(t, data, func(_ int, w http.ResponseWriter, _, _ int) bool { cancel(); w.WriteHeader(503); return true })
	r.ctx = ctx
	if _, err := r.ReadAt(b, 0); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: %v", err)
	}
	if _, total, ok := contentRange("bytes 0-9/*"); !ok || total != -1 {
		t.Error("unknown size")
	}
}
