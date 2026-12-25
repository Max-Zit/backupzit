package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
)

// Who may reach the web console. Agents always reach their API (enrollment,
// polling, results, downloads, push installation), so the console can be
// published for agents while the web console stays limited to the
// administrators' addresses, and the agent port can serve agents only.

const settingWebAccess = "web_access"

// WebAccess limits the web console.
type WebAccess struct {
	// Allow lists the addresses or networks the web console answers;
	// empty: everyone.
	Allow []string `json:"allow,omitempty"`
	// AgentPortOnly: the main port (8443) serves agents only; the web
	// console is on the web port (Settings → Certificate).
	AgentPortOnly bool `json:"agent_port_only,omitempty"`
	// NoHSTS turns off Strict-Transport-Security on the web port (it is
	// sent there only with a trusted certificate; see webTLS.hsts).
	NoHSTS bool `json:"no_hsts,omitempty"`
}

// Validate checks the networks.
func (a *WebAccess) Validate() error {
	for _, n := range a.Allow {
		if _, err := parsePrefix(n); err != nil {
			return fmt.Errorf("%q is not an IP address or network (e.g. 203.0.113.10 or 10.0.0.0/24)", n)
		}
	}
	return nil
}

// agentPath tells whether p belongs to the agents' API.
func agentPath(p string) bool {
	return strings.HasPrefix(p, "/api/agent/") || strings.HasPrefix(p, "/api/deploy/")
}

type webAccessCache struct {
	mu    sync.Mutex
	at    time.Time
	v     WebAccess
	known bool // v was read from the database
}

func (s *Server) webAccess(ctx context.Context) WebAccess {
	a, _ := s.webAccessKnown(ctx)
	return a
}

// webAccessKnown is webAccess that says whether the setting is known. When it
// cannot be read the last one read stays in force; before there is one, the
// caller must not take the zero value for "everyone may".
func (s *Server) webAccessKnown(ctx context.Context) (WebAccess, bool) {
	s.access.mu.Lock()
	defer s.access.mu.Unlock()
	if s.store == nil { // tests without a database
		return s.access.v, true
	}
	if time.Since(s.access.at) < 15*time.Second {
		return s.access.v, s.access.known
	}
	var a WebAccess
	if err := s.store.protectionSetting(ctx, settingWebAccess, &a); err != nil {
		s.log.Error("read who may use the web console", "err", err)
		s.access.at = time.Now().Add(settingRetry - 15*time.Second)
		return s.access.v, s.access.known
	}
	if a.Validate() != nil {
		a = WebAccess{}
	}
	s.access.v, s.access.at, s.access.known = a, time.Now(), true
	return a, true
}

func (s *Server) reloadWebAccess() {
	s.access.mu.Lock()
	s.access.at = time.Time{}
	s.access.mu.Unlock()
}

// webPortActive tells whether the web port with the trusted certificate
// serves the console.
func (s *Server) webPortActive() bool {
	return s.web != nil && s.web.WebAddress() != ""
}

func loopback(ip string) bool {
	a, err := netip.ParseAddr(ip)
	return err == nil && a.Unmap().IsLoopback()
}

// limitAccess hides the web console from addresses that may not use it.
// main is the agents' port.
func (s *Server) limitAccess(h http.Handler, main bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if agentPath(r.URL.Path) {
			h.ServeHTTP(w, r)
			return
		}
		ip := s.guard.ClientIP(r)
		if loopback(ip) && r.Header.Get("X-Forwarded-For") != "" {
			s.noteUnsetProxy(r)
		}
		if !loopback(ip) {
			a, known := s.webAccessKnown(r.Context())
			if !known {
				http.Error(w, "the console is not ready yet, try again in a moment", http.StatusServiceUnavailable)
				return
			}
			if (main && a.AgentPortOnly && s.webPortActive()) || (len(a.Allow) > 0 && !inPrefixes(ip, a.Allow)) {
				http.NotFound(w, r)
				return
			}
		}
		h.ServeHTTP(w, r)
	})
}

func (s *Server) handleSettingsWebAccess(w http.ResponseWriter, r *http.Request, user string) {
	const back = "/settings/security#web-access"
	// Who may reach the console at all (M-41).
	if err := s.confirmAdmin(r); err != nil {
		redirectErr(w, r, back, err)
		return
	}
	a := WebAccess{Allow: splitNetworks(r.FormValue("allow")), AgentPortOnly: r.FormValue("agent_port_only") == "on", NoHSTS: s.webAccess(r.Context()).NoHSTS}
	if r.FormValue("hsts_shown") == "1" { // a form without the switch (scripts) keeps it
		a.NoHSTS = r.FormValue("hsts") != "on"
	}
	if err := a.Validate(); err != nil {
		redirectErr(w, r, back, err)
		return
	}
	ip := s.guard.ClientIP(r)
	if len(a.Allow) > 0 && !loopback(ip) && !inPrefixes(ip, a.Allow) {
		redirectErr(w, r, back, fmt.Errorf("your own address %s is not in the list; add it, or you would lock yourself out", ip))
		return
	}
	if a.AgentPortOnly && !s.webPortActive() {
		redirectErr(w, r, back, errors.New("the web console needs its own port first: set up a certificate under Settings → Certificate"))
		return
	}
	if a.AgentPortOnly && s.onMainPort(r) {
		redirectErr(w, r, back, fmt.Errorf("you are using the agents' port; open the console at %s and change this setting there", s.web.WebAddress()))
		return
	}
	if err := s.store.SetSetting(r.Context(), settingWebAccess, a); err != nil {
		s.serverError(w, err)
		return
	}
	s.reloadWebAccess()
	s.audit(r, "settings.web_access", "allowed %v, agent port for agents only %v, HSTS on the web port %v", a.Allow, a.AgentPortOnly, !a.NoHSTS)
	redirectMsg(w, r, back, "Web console access saved.")
}

// onMainPort tells whether r arrived on the agents' port (not the web port).
func (s *Server) onMainPort(r *http.Request) bool {
	if s.web == nil {
		return true
	}
	addr, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
	if !ok {
		return true
	}
	_, port, _ := net.SplitHostPort(addr.String())
	s.web.mu.Lock()
	webPort := s.web.cfg.Port
	s.web.mu.Unlock()
	return port != fmt.Sprint(webPort)
}

// ResetWebAccess lets everyone use the web console again on every port
// (the appliance's setup menu, for a lock-out). The HSTS switch is not an
// access limit and is kept.
func (s *Store) ResetWebAccess(ctx context.Context) error {
	var old WebAccess
	if err := s.GetSetting(ctx, settingWebAccess, &old); err != nil {
		old = WebAccess{}
	}
	return s.SetSetting(ctx, settingWebAccess, WebAccess{NoHSTS: old.NoHSTS})
}

// noteUnsetProxy remembers a request from this machine that names another
// client in X-Forwarded-For although no reverse proxy is set: a proxy on
// the console server itself (nginx, Caddy) makes every browser look like
// 127.0.0.1, so the brute-force protection counts them all as one
// address and the web access limits do not apply (A20). A warning only,
// logged at most once an hour and shown under Settings → Sign-in &
// security.
func (s *Server) noteUnsetProxy(r *http.Request) {
	if len(s.guard.settings(r.Context()).TrustedProxies) > 0 {
		return
	}
	now := time.Now().Unix()
	s.proxySeen.Store(now)
	if last := s.proxyLogged.Load(); now-last >= 3600 && s.proxyLogged.CompareAndSwap(last, now) {
		s.log.Warn("requests come through a reverse proxy on this machine (X-Forwarded-For), but no reverse proxy is set under Settings → Sign-in & security: brute-force protection and web access limits see every client as this machine")
	}
}

// unsetProxyHint tells the settings page to show the warning of
// noteUnsetProxy (seen within a day, still no proxy set).
func (s *Server) unsetProxyHint(ctx context.Context) bool {
	seen := s.proxySeen.Load()
	return seen > 0 && time.Now().Unix()-seen < 86400 && len(s.guard.settings(ctx).TrustedProxies) == 0
}
