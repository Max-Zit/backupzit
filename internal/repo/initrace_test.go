package repo

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/backend"
)

// pausing waits before the first write of a file below dir.
type pausing struct {
	backend.Backend
	dir   string
	pause time.Duration
	once  sync.Once
}

func (p *pausing) Save(ctx context.Context, name string, data []byte) error {
	if strings.HasPrefix(name, p.dir) {
		p.once.Do(func() { time.Sleep(p.pause) })
	}
	return p.Backend.Save(ctx, name, data)
}

// Computers that create the same repository at the same time, or shortly
// after each other, agree on one: what each writes afterwards can be read
// with a fresh open, and only the winner's key file is left.
func TestConcurrentInitAgrees(t *testing.T) {
	const settle = 300 * time.Millisecond
	for name, delays := range map[string][]time.Duration{
		"together": {0, 0, 0},
		"shifted":  {0, settle / 2, settle},
		"late key": {0, 3 * settle}, // looked before the config was there, claims after it
	} {
		for _, pw := range []string{"pw", ""} {
			t.Run(fmt.Sprintf("%s encrypted=%v", name, pw != ""), func(t *testing.T) {
				ctx := context.Background()
				mem := newMemBackend()
				blobs := make([]ID, len(delays))
				var wg sync.WaitGroup
				for i, d := range delays {
					wg.Add(1)
					go func() {
						defer wg.Done()
						dir := "keys/"
						if pw == "" {
							dir = "config"
							d /= 4 // no claims: only the config decides
						}
						r, err := Init(ctx, &pausing{Backend: mem, dir: dir, pause: d}, Password(pw), Settle(settle))
						if err != nil {
							t.Errorf("creator %d: %v", i, err)
							return
						}
						blobs[i], _, _ = r.SaveBlob(ctx, DataBlob, []byte(fmt.Sprint("data of ", i)))
						if err := r.Flush(ctx); err != nil {
							t.Error(err)
						}
					}()
				}
				wg.Wait()
				r, err := Open(ctx, mem, Password(pw))
				if err != nil {
					t.Fatal(err)
				}
				if bad := r.DamagedIndexFiles(); len(bad) > 0 {
					t.Errorf("index files another key wrote: %q", bad)
				}
				for i, id := range blobs {
					if b, err := r.LoadBlob(ctx, DataBlob, id); err != nil || string(b) != fmt.Sprint("data of ", i) {
						t.Errorf("data of creator %d: %q, %v", i, b, err)
					}
				}
				if n := len(mem.objects("keys/")); pw != "" && n != 1 {
					t.Errorf("%d key files, want the winner's only", n)
				}
			})
		}
	}
}

// A creator that was stopped before it wrote the configuration does not
// block the location, and its key file is not removed.
func TestInitAfterStoppedCreator(t *testing.T) {
	ctx := context.Background()
	mem := newMemBackend()
	left := "keys/" + strings.Repeat("0", 64) // before every other name
	mem.objs[left] = []byte("{}")
	r, err := Init(ctx, mem, Password("pw"), Settle(10*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := mem.objs[left]; !ok {
		t.Error("the key file of another creator was removed")
	}
	again, err := Open(ctx, mem, Password("pw"))
	if err != nil || again.Config().ID != r.Config().ID {
		t.Errorf("open: %v", err)
	}
}

// Of two key files the password opens, the one the configuration names
// decides.
func TestOpenUsesTheKeyOfTheConfig(t *testing.T) {
	ctx := context.Background()
	mem := newMemBackend()
	r := newTestRepo(t, mem, 64<<10, Password("pw"))
	id, _, err := r.SaveBlob(ctx, DataBlob, []byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	for range 3 { // left by creators that were stopped
		if _, _, err := createKey(ctx, mem, "pw", "0"); err != nil {
			t.Fatal(err)
		}
	}
	again, err := Open(ctx, mem, Password("pw"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := again.LoadBlob(ctx, DataBlob, id); err != nil {
		t.Error(err)
	}
}
