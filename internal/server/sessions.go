package server

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"sync"
	"time"
)

const settingSessions = "sessions"

// SessionSettings control how long a sign-in lasts.
type SessionSettings struct {
	// LifetimeHours is the maximum session length after signing in.
	LifetimeHours int `json:"lifetime_hours"`
	// IdleMinutes signs a user out after this much inactivity; 0 = never.
	IdleMinutes int `json:"idle_minutes"`
	// Require2FA: "" (optional), "admins" or "all".
	Require2FA string `json:"require_2fa,omitempty"`
	// SSOTokenDays: API tokens of single sign-on users stop after this many
	// days without a sign-in; 0 = never (ssotoken.go). Not omitted when 0:
	// settings saved before 0.82 have no such field and get the default.
	SSOTokenDays int `json:"sso_token_days"`
}

var defaultSessions = SessionSettings{LifetimeHours: 12, IdleMinutes: 60, SSOTokenDays: defaultSSOTokenDays}

func (x SessionSettings) Validate() error {
	if x.LifetimeHours < 1 || x.LifetimeHours > 24*90 {
		return errors.New("session length must be between 1 hour and 90 days")
	}
	if x.IdleMinutes < 0 || x.IdleMinutes > 60*24*30 {
		return errors.New("inactivity timeout must be between 0 (off) and 30 days")
	}
	if x.Require2FA != "" && x.Require2FA != "admins" && x.Require2FA != "all" {
		return errors.New("invalid two-factor policy")
	}
	if x.SSOTokenDays != 0 && (x.SSOTokenDays < minSSOTokenDays || x.SSOTokenDays > maxDirectoryTokenDays) {
		return errSSOTokenDays
	}
	return nil
}

func (x SessionSettings) Lifetime() time.Duration { return time.Duration(x.LifetimeHours) * time.Hour }
func (x SessionSettings) Idle() time.Duration     { return time.Duration(x.IdleMinutes) * time.Minute }

// sessionCache avoids a settings query on every request.
type sessionCache struct {
	mu    sync.Mutex
	val   SessionSettings
	at    time.Time
	known bool // val was read from the database
}

// settingRetry is the wait before a protection setting that could not be
// read is read again.
const settingRetry = 2 * time.Second

// protectionSetting reads a setting that protects the console, for a cache
// all requests share. Not with the request's own context: a client that
// hangs up at once would otherwise make the read fail, and the defaults
// (nobody blocked, no second factor required) would hold for everybody.
func (s *Store) protectionSetting(ctx context.Context, key string, v any) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return s.GetSetting(ctx, key, v)
}

func (s *Server) sessionSettings(ctx context.Context) SessionSettings {
	c := &s.sessCache
	c.mu.Lock()
	defer c.mu.Unlock()
	if time.Since(c.at) < 30*time.Second {
		return c.val
	}
	x := defaultSessions
	if err := s.store.protectionSetting(ctx, settingSessions, &x); err != nil {
		// The last rules read stay in force; before there are any, the
		// strictest ones hold for this request.
		s.log.Error("read the session settings", "err", err)
		if !c.known {
			x = defaultSessions
			x.Require2FA = "all"
			return x
		}
		c.at = time.Now().Add(settingRetry - 30*time.Second)
		return c.val
	}
	if x.Validate() != nil {
		x = defaultSessions
	}
	c.val, c.at, c.known = x, time.Now(), true
	return x
}

// ApplySessionSettings shortens existing sessions to a new lifetime.
func (s *Store) ApplySessionSettings(ctx context.Context, x SessionSettings) error {
	if err := s.SetSetting(ctx, settingSessions, x); err != nil {
		return err
	}
	_, err := s.db.Exec(ctx, `UPDATE sessions SET expires_at = LEAST(expires_at, created_at + make_interval(hours => $1))`, x.LifetimeHours)
	return err
}

func (s *Server) handleSettingsSessions(w http.ResponseWriter, r *http.Request, user string) {
	// Session length and the two-factor requirement: a stolen session could
	// turn the requirement off or stretch every session (M-41).
	if err := s.confirmAdmin(r); err != nil {
		redirectErr(w, r, "/settings/security", err)
		return
	}
	life, err1 := strconv.Atoi(r.FormValue("lifetime_hours"))
	idle, err2 := strconv.Atoi(r.FormValue("idle_minutes"))
	x := SessionSettings{LifetimeHours: life, IdleMinutes: idle, Require2FA: r.FormValue("require_2fa"), SSOTokenDays: s.sessionSettings(r.Context()).SSOTokenDays}
	var err3 error
	if v := r.FormValue("sso_token_days"); v != "" { // a form without the field leaves it as it is
		x.SSOTokenDays, err3 = strconv.Atoi(v)
	}
	if err1 != nil || err2 != nil || err3 != nil {
		redirectErr(w, r, "/settings/security", errors.New("enter whole numbers"))
		return
	}
	if err := x.Validate(); err != nil {
		redirectErr(w, r, "/settings/security", err)
		return
	}
	if err := s.store.ApplySessionSettings(r.Context(), x); err != nil {
		s.serverError(w, err)
		return
	}
	s.sessCache.mu.Lock()
	s.sessCache.at = time.Time{}
	s.sessCache.mu.Unlock()
	s.log.Info("session settings changed", "user", user, "lifetime_hours", x.LifetimeHours, "idle_minutes", x.IdleMinutes, "sso_token_days", x.SSOTokenDays)
	s.audit(r, "settings.sessions", "lifetime %dh, idle %dmin, require 2FA %q, tokens of single sign-on users stop after %d days without a sign-in", x.LifetimeHours, x.IdleMinutes, x.Require2FA, x.SSOTokenDays)
	redirectMsg(w, r, "/settings/security", "Session settings saved. They apply to new sign-ins; existing sessions were shortened if needed.")
}
