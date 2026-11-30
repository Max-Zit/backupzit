package server_test

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/server"
	"github.com/max-zit/backupzit/internal/testutil"
	"github.com/max-zit/backupzit/internal/update"
)

// The console reads its release source every 6 hours, counted from the last
// check before a restart, so restarting it adds no reads; it emails the
// administrators about each new version once, also across restarts, and
// about a still newer version again.
func TestReleaseCheckAcrossRestarts(t *testing.T) {
	defer server.SetUpdateStartDelay(10 * time.Millisecond)()
	e := setup(t)
	pub, key, _ := ed25519.GenerateKey(nil)
	saved := update.TrustedKeys
	update.TrustedKeys = []string{base64.StdEncoding.EncodeToString(pub)}
	defer func() { update.TrustedKeys = saved }()

	var mu sync.Mutex
	version, reads := "0.64.0", 0
	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		raw, _ := json.Marshal(update.Manifest{Product: "backupzit", Version: version, Notes: "Notes."})
		switch r.URL.Path {
		case "/manifest.json":
			reads++
			_, _ = w.Write(raw)
		case "/manifest.json.sig":
			_, _ = io.WriteString(w, update.Sign(raw, key))
		default:
			http.NotFound(w, r)
		}
	}))
	defer src.Close()
	setVersion := func(v string) { mu.Lock(); version = v; mu.Unlock() }
	readCount := func() int { mu.Lock(); defer mu.Unlock(); return reads }

	smtpSrv, err := testutil.StartSMTPServer()
	if err != nil {
		t.Fatal(err)
	}
	defer smtpSrv.Close()
	host, port, _ := net.SplitHostPort(smtpSrv.Addr)
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	if _, loc, _ := admin.do("POST", "/settings/email", url.Values{"action": {"save"}, "enabled": {"on"}, "host": {host}, "port": {port}, "security": {"none"},
		"from": {"backup@example.com"}, "to": {"it@example.com"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("email settings: %s", loc)
	}
	// An http:// mirror (the form takes https:// only; the reader takes both).
	if err := e.store.SetSetting(e.ctx, "updates", server.UpdateSettings{Source: src.URL, Notify: true, AutoAgents: true}); err != nil {
		t.Fatal(err)
	}
	announcements := func() []string {
		var out []string
		for _, m := range smtpSrv.Messages() {
			if strings.Contains(m.Data, "is available") {
				out = append(out, m.Data)
			}
		}
		return out
	}
	waitFor := func(what string, cond func() bool) {
		t.Helper()
		for end := time.Now().Add(15 * time.Second); !cond(); time.Sleep(20 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("timed out waiting for %s (reads %d, announcements %d)", what, readCount(), len(announcements()))
			}
		}
	}
	e.srv.Version = "0.63.0"
	data := t.TempDir()
	start := func() context.CancelFunc { // one run of the console
		ctx, cancel := context.WithCancel(e.ctx)
		e.srv.StartUpdates(ctx, data)
		return cancel
	}
	setLastCheck := func(ago time.Duration) { // moves the stored check back, keeping what it found
		last := map[string]any{}
		if err := e.store.GetSetting(e.ctx, "update_check", &last); err != nil {
			t.Fatal(err)
		}
		last["time"] = time.Now().Add(-ago)
		if err := e.store.SetSetting(e.ctx, "update_check", last); err != nil {
			t.Fatal(err)
		}
	}

	// Never checked: the first start reads the source and announces 0.64.0.
	stop := start()
	waitFor("the first check", func() bool { return readCount() == 1 && len(announcements()) == 1 })
	if a := announcements()[0]; !strings.Contains(a, "Version 0.64.0 is available") {
		t.Errorf("announcement: %s", a)
	}
	stop()

	// A restart 1 hour after the last check does not read the source.
	setLastCheck(time.Hour)
	stop = start()
	time.Sleep(500 * time.Millisecond)
	if n := readCount(); n != 1 {
		t.Errorf("restart within 6 hours read the source: %d reads", n)
	}
	// It still offers the release found before the restart.
	if _, _, body := admin.do("GET", "/jobs", nil); !strings.Contains(body, "BackupZit 0.64.0 is available (installed: 0.63.0).") {
		t.Error("the release found before the restart is not offered")
	}
	// A manual check still reads it, but 0.64.0 was announced already
	// (before the restart).
	if _, loc, _ := admin.do("POST", "/settings/updates/check", url.Values{}); !strings.Contains(loc, "msg=") {
		t.Fatalf("check: %s", loc)
	}
	if n, a := readCount(), len(announcements()); n != 2 || a != 1 {
		t.Errorf("manual check: %d reads, %d announcements; want 2, 1", n, a)
	}
	stop()

	// A restart 7 hours after the last check reads it at once; still no
	// second email about 0.64.0.
	setLastCheck(7 * time.Hour)
	stop = start()
	waitFor("the check after 6 hours", func() bool { return readCount() == 3 })
	time.Sleep(200 * time.Millisecond)
	if a := len(announcements()); a != 1 {
		t.Errorf("0.64.0 announced %d times", a)
	}
	stop()

	// A newer version is announced once; going back to the older one is not
	// announced again.
	setVersion("0.64.1")
	setLastCheck(7 * time.Hour)
	stop = start()
	waitFor("the announcement of 0.64.1", func() bool { return len(announcements()) == 2 })
	if a := announcements()[1]; !strings.Contains(a, "Version 0.64.1 is available") {
		t.Errorf("announcement: %s", a)
	}
	stop()
	setVersion("0.64.0")
	stop = start()
	admin.do("POST", "/settings/updates/check", url.Values{})
	stop()
	if a := len(announcements()); a != 2 {
		t.Errorf("%d announcements after going back to 0.64.0, want 2", a)
	}

	// Once that version is installed, the restart does not offer it.
	e.srv.Version = "0.64.0"
	stop = start()
	if _, _, body := admin.do("GET", "/jobs", nil); strings.Contains(body, "is available (installed:") {
		t.Error("the installed version is still offered")
	}
	stop()
}
