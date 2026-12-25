package server

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// deadStore is a store whose database does not answer.
func deadStore(t *testing.T) *Store {
	t.Helper()
	cfg, err := pgxpool.ParseConfig("postgres://x:y@127.0.0.1:1/x?connect_timeout=1")
	if err != nil {
		t.Fatal(err)
	}
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return &Store{db: pool}
}

// A setting that cannot be read must not switch the protection off for
// everybody: the last one read stays, and before there is one nobody but
// the console's own computer gets in.
func TestProtectionStaysWithoutDatabase(t *testing.T) {
	st := deadStore(t)
	s := &Server{store: st, log: slog.New(slog.NewTextHandler(io.Discard, nil)), clock: time.Now}
	s.guard = newLoginGuard(st, time.Now)
	h := s.limitAccess(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) }), false)
	get := func(ip string) int {
		r := httptest.NewRequest("GET", "/login", nil)
		r.RemoteAddr = ip + ":1234"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	if c := get("203.0.113.9"); c != http.StatusServiceUnavailable {
		t.Errorf("setting never read: %d", c)
	}
	if c := get("127.0.0.1"); c != http.StatusTeapot {
		t.Errorf("the console's own computer: %d", c)
	}
	if x := s.sessionSettings(t.Context()); x.Require2FA != "all" {
		t.Errorf("session rules never read: %+v", x)
	}
	// Known settings, now too old: they stay.
	old := time.Now().Add(-time.Hour)
	s.access.v, s.access.at, s.access.known = WebAccess{Allow: []string{"10.0.0.0/8"}}, old, true
	s.guard.cfg, s.guard.cfgAt, s.guard.cfgKnown = LoginProtection{TrustedProxies: []string{"10.9.9.9"}}, old, true
	s.sessCache.val, s.sessCache.at, s.sessCache.known = SessionSettings{LifetimeHours: 1, IdleMinutes: 5, Require2FA: "admins"}, old, true
	if c := get("203.0.113.9"); c != http.StatusNotFound {
		t.Errorf("a blocked address: %d", c)
	}
	if c := get("10.1.1.1"); c != http.StatusTeapot {
		t.Errorf("an allowed address: %d", c)
	}
	if x := s.sessionSettings(t.Context()); x.Require2FA != "admins" || x.IdleMinutes != 5 {
		t.Errorf("session rules: %+v", x)
	}
	if x := s.guard.settings(t.Context()); len(x.TrustedProxies) != 1 {
		t.Errorf("trusted proxies: %+v", x)
	}
}
