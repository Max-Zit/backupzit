package agent

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// The download of an update may take longer than the timeout of the other
// calls as long as data arrives; one that stands still and a cancelled run
// end it.
func TestDownloadLimits(t *testing.T) {
	old := downloadIdle
	downloadIdle = 400 * time.Millisecond
	defer func() { downloadIdle = old }()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		send := func() { _, _ = w.Write([]byte("x")); w.(http.Flusher).Flush() }
		if strings.HasSuffix(r.URL.Path, "slow.msi") {
			for range 12 {
				send()
				time.Sleep(50 * time.Millisecond)
			}
			return
		}
		send()
		<-r.Context().Done()
	}))
	defer ts.Close()
	c := &Client{cfg: &Config{ServerURL: ts.URL}, http: &http.Client{Transport: &http.Transport{}, Timeout: 300 * time.Millisecond}}

	var b bytes.Buffer
	if err := c.download(context.Background(), "slow.msi", &b); err != nil || b.Len() != 12 {
		t.Errorf("slow download: %d bytes, %v", b.Len(), err)
	}
	if err := c.download(context.Background(), "stuck.msi", &b); err == nil || !strings.Contains(err.Error(), "no data from the console") {
		t.Errorf("download that stands still: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	if err := c.download(ctx, "stuck.msi", &b); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled run: %v", err)
	}
}
