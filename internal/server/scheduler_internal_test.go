package server

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// 0.80 L3: a pass of the notifier that hangs (a webhook that does not
// answer) does not hold up the scheduler; no second one starts meanwhile,
// and stopping waits for it.
func TestNotifierDoesNotHoldScheduler(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	// No database answers there: a pass ends as soon as it may start.
	pool, err := pgxpool.New(context.Background(), "postgres://x@127.0.0.1:1/x?connect_timeout=1")
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	s := NewScheduler(&Store{db: pool}, log)
	s.Notifier = NewNotifier(s.store, log, func() string { return "" })

	s.Notifier.mu.Lock() // the running pass hangs
	ticks := make(chan struct{})
	go func() {
		defer close(ticks)
		for range 3 {
			s.notify(context.Background(), time.Now())
		}
	}()
	select {
	case <-ticks:
	case <-time.After(20 * time.Second):
		t.Fatal("the scheduler waits for the notifier")
	}
	if !s.notifying.Load() {
		t.Error("no pass was started")
	}
	stopped := make(chan struct{})
	go func() { s.notices.Wait(); close(stopped) }()
	select {
	case <-stopped:
		t.Error("stopping did not wait for the pass")
	case <-time.After(50 * time.Millisecond):
	}
	s.Notifier.mu.Unlock()
	<-stopped
	if s.notifying.Load() {
		t.Error("no further pass could start")
	}
	(&Scheduler{}).notify(context.Background(), time.Now()) // no notifier: nothing
}
