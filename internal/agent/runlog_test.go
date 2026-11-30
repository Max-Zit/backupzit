package agent

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/tlsutil"
)

// syncBuffer is a log buffer the run's goroutines may write concurrently.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// logAgent is an agent whose console takes every request and whose log is
// kept for the test, as are the requests' bodies.
func logAgent(t *testing.T) (*Agent, *syncBuffer, *syncBuffer) {
	t.Helper()
	cert, err := tlsutil.LoadOrCreateCert(t.TempDir(), []string{"127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	var sent syncBuffer
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(&sent, r.Body)
		_ = json.NewEncoder(w).Encode(struct{}{})
	}))
	s.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	s.StartTLS()
	t.Cleanup(s.Close)
	var buf syncBuffer
	log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	a := New(&Config{ServerURL: s.URL, Fingerprint: tlsutil.CertFingerprint(cert), AgentUUID: "u", Secret: "s"}, log, "test")
	return a, &buf, &sent
}

// The errors of a run with warnings are WARN lines of the agent log, not
// only a count in "run finished" (test round 4, #86).
func TestRunErrorsAreLoggedAsWarnings(t *testing.T) {
	a, log, _ := logAgent(t)
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "a.txt"), []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	post := "echo post-command-broke >&2\nexit 3"
	if runtime.GOOS == "windows" {
		post = "echo post-command-broke 1>&2\nexit /b 3"
	}
	a.execute(context.Background(), api.Run{
		ID: 11, Kind: api.KindBackup, Paths: []string{src}, CommandSeconds: 30, PostCommand: post,
		Repository: api.Repository{URL: filepath.Join(t.TempDir(), "repo"), Password: "runlog-test"},
	})
	out := log.String()
	if !strings.Contains(out, "status=warning") {
		t.Fatalf("the run did not end with a warning:\n%s", out)
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "level=WARN") && strings.Contains(line, "run=11") && strings.Contains(line, "post-command-broke") {
			return
		}
	}
	t.Fatalf("the run's error is no WARN line of the log:\n%s", out)
}

// A run a user cancelled in the console is "cancelled" in the agent log, as
// in the console; one the console stops for the job's time limit (or an
// older console, which does not tell) stays "failed", as the console shows
// it. The agent reports both as failed, for older consoles (test round 4,
// #86).
func TestCancelledRunIsLoggedAsCancelled(t *testing.T) {
	for _, tc := range []struct {
		name   string
		byUser bool
		want   string
	}{
		{"user", true, "status=cancelled"},
		{"time limit", false, "status=failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, log, sent := logAgent(t)
			slow := "sleep 30"
			if runtime.GOOS == "windows" {
				slow = "ping -n 31 127.0.0.1 >nul"
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				a.execute(context.Background(), api.Run{ID: 12, Kind: api.KindBackup, CommandSeconds: 60, PreCommand: slow})
			}()
			var byUser []int64
			if tc.byUser {
				byUser = []int64{12}
			}
			for {
				a.mu.Lock()
				stop := a.cancels[12]
				a.mu.Unlock()
				if stop != nil {
					a.cancelRuns([]int64{12}, byUser) // as the poll does for the console's list
					break
				}
				select {
				case <-done:
					t.Fatal("the run ended before it could be cancelled")
				case <-time.After(10 * time.Millisecond):
				}
			}
			<-done
			out := log.String()
			var finished string
			for _, line := range strings.Split(out, "\n") {
				if strings.Contains(line, `msg="run finished"`) {
					finished = line
				}
			}
			if !strings.Contains(finished, tc.want) {
				t.Fatalf("run finished line %q, want %s:\n%s", finished, tc.want, out)
			}
			if !strings.Contains(sent.String(), `"status":"failed"`) {
				t.Fatalf("the cancelled run was not reported as failed: %s", sent.String())
			}
			a.mu.Lock()
			left := len(a.userCancelled)
			a.mu.Unlock()
			if left != 0 {
				t.Errorf("%d runs still remembered as cancelled", left)
			}
		})
	}
}
