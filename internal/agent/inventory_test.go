package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/api"
)

// pollRecorder is a console that keeps the polls it gets.
type pollRecorder struct {
	mu    sync.Mutex
	polls []api.PollRequest
	fail  bool
}

func (p *pollRecorder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req api.PollRequest
	_ = json.NewDecoder(r.Body).Decode(&req)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.fail {
		http.Error(w, "down", http.StatusBadGateway)
		return
	}
	p.polls = append(p.polls, req)
	_, _ = w.Write([]byte(`{"poll_interval_sec":30}`))
}

func (p *pollRecorder) last(t *testing.T) api.PollRequest {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.polls) == 0 {
		t.Fatal("no poll arrived")
	}
	return p.polls[len(p.polls)-1]
}

func inventoryAgent(t *testing.T) (*Agent, *pollRecorder) {
	t.Helper()
	rec := &pollRecorder{}
	srv := httptest.NewServer(rec)
	t.Cleanup(srv.Close)
	// Not the real disks: collecting them goes on in the background and would
	// be in the way of the tests of that.
	old := resourcesFunc
	resourcesFunc = func() *api.AgentResources { return &api.AgentResources{MemTotal: 1} }
	t.Cleanup(func() { resourcesFunc = old })
	return New(&Config{ServerURL: srv.URL}, slog.New(slog.NewTextHandler(io.Discard, nil)), "test"), rec
}

func setReadHypervisor(t *testing.T, f func(context.Context) (json.RawMessage, error)) {
	t.Helper()
	old := readHypervisor
	readHypervisor = f
	t.Cleanup(func() { readHypervisor = old })
}

func waitScan(t *testing.T, a *Agent) {
	t.Helper()
	for i := 0; i < 500; i++ {
		a.mu.Lock()
		running := a.hv.running
		a.mu.Unlock()
		if !running {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the hypervisor scan did not end")
}

// A slow hypervisor must not hold up the polls, and its list is sent once it
// is there, also when the poll that carries it first fails (#197).
func TestSlowHypervisorInventory(t *testing.T) {
	release := make(chan struct{})
	setReadHypervisor(t, func(ctx context.Context) (json.RawMessage, error) {
		<-release
		return json.RawMessage(`{"platform":"hyperv"}`), nil
	})
	a, rec := inventoryAgent(t)
	ctx := context.Background()
	if _, err := a.PollOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if p := rec.last(t); p.Hypervisor != nil || p.HypervisorError != nil {
		t.Fatalf("the first poll carries an unfinished inventory: %s", p.Hypervisor)
	}
	close(release)
	waitScan(t, a)
	rec.mu.Lock()
	rec.fail = true
	rec.mu.Unlock()
	if _, err := a.PollOnce(ctx); err == nil {
		t.Fatal("the failing console was not noticed")
	}
	rec.mu.Lock()
	rec.fail = false
	rec.mu.Unlock()
	if _, err := a.PollOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if p := rec.last(t); string(p.Hypervisor) != `{"platform":"hyperv"}` || p.HypervisorError == nil || *p.HypervisorError != "" {
		t.Fatalf("inventory not sent: %s %v", p.Hypervisor, p.HypervisorError)
	}
	if _, err := a.PollOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if p := rec.last(t); p.Hypervisor != nil || p.HypervisorError != nil {
		t.Fatal("the inventory was sent twice")
	}
}

func TestHypervisorInventoryError(t *testing.T) {
	setReadHypervisor(t, func(context.Context) (json.RawMessage, error) {
		return nil, errors.New("list the VMs:\r\n access denied " + strings.Repeat("ž", api.MaxHypervisorError))
	})
	a, rec := inventoryAgent(t)
	for i := 0; i < 2; i++ {
		if _, err := a.PollOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
		waitScan(t, a)
	}
	p := rec.last(t)
	if p.Hypervisor != nil || p.HypervisorError == nil {
		t.Fatalf("error not reported: %s %v", p.Hypervisor, p.HypervisorError)
	}
	if e := *p.HypervisorError; !strings.HasPrefix(e, "list the VMs: access denied ž") || len(e) > api.MaxHypervisorError {
		t.Fatalf("error text %q", e)
	}
}

// Asked for again while it runs (a VM was restored meanwhile): the list is
// read once more afterwards.
func TestHypervisorInventoryAgain(t *testing.T) {
	step := make(chan struct{})
	n := 0
	setReadHypervisor(t, func(context.Context) (json.RawMessage, error) {
		<-step
		n++
		return json.Marshal(n)
	})
	a, _ := inventoryAgent(t)
	a.scanHypervisor(context.Background())
	a.scanHypervisor(context.Background())
	a.scanHypervisor(context.Background())
	step <- struct{}{}
	step <- struct{}{}
	waitScan(t, a)
	if n != 2 || string(a.hv.result) != "2" {
		t.Fatalf("read %d times, result %s", n, a.hv.result)
	}
}

// Discarding an instant VM must find its own entry when another host has a
// VM with the same ID.
func TestFindESXiInstant(t *testing.T) {
	list := []esxiInstant{{Dir: "a", MoID: "5", Run: 10}, {Dir: "b", MoID: "5", Run: 11}, {Dir: "old", MoID: "7"}}
	for _, c := range []struct {
		run  int64
		moid string
		want string
	}{{10, "5", "a"}, {11, "5", "b"}, {12, "5", ""}, {0, "5", ""}, {12, "7", "old"}, {0, "7", "old"}} {
		got := ""
		if x := findESXiInstant(list, c.run, c.moid); x != nil {
			got = x.Dir
		}
		if got != c.want {
			t.Errorf("run %d, VM %s: %q, want %q", c.run, c.moid, got, c.want)
		}
	}
	if findESXiInstant(append(list, esxiInstant{Dir: "old2", MoID: "7"}), 0, "7") != nil {
		t.Error("an ID that two entries share must not decide")
	}
}
