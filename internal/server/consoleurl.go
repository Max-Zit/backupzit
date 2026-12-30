package server

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
)

// Links in emails, chat messages and reports point to the console. Without
// --public-url (the appliance default) the console remembers the address
// its administrators open it with: the first one, and later ones that are
// its own (ownHost). Another name behind a proxy is set with --public-url.

const settingConsoleURL = "console_url"

type seenURL struct {
	mu  sync.Mutex
	url string
}

// ConsoleURL is the console's address for links: the web port with the
// trusted certificate when it is on, else PublicURL, else the address a
// browser last used ("" if none is known). PublicURL is the address agents
// use (often port 8443); with "Port 8443 serves agents only" the web
// console does not answer there (issue #37).
func (s *Server) ConsoleURL() string {
	if s.web != nil {
		if u := s.web.WebAddress(); u != "" {
			return u
		}
	}
	if s.PublicURL != "" {
		return s.PublicURL
	}
	s.seen.mu.Lock()
	defer s.seen.mu.Unlock()
	if s.seen.url == "" && s.store != nil {
		_ = s.store.GetSetting(context.Background(), settingConsoleURL, &s.seen.url)
	}
	return s.seen.url
}

// ownHost tells whether host (with or without a port) is this server by its
// own knowledge: its name, an address of its network cards, or the address
// saved for single sign-on. A loopback address is no use in a link.
func (s *Server) ownHost(ctx context.Context, host string) bool {
	h := host
	if x, _, err := net.SplitHostPort(host); err == nil {
		h = x
	}
	h = strings.Trim(h, "[]")
	if ip := net.ParseIP(h); ip != nil {
		if ip.IsLoopback() {
			return false
		}
		addrs, _ := localAddrs()
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok && n.IP.Equal(ip) {
				return true
			}
		}
		return false
	}
	if name, err := os.Hostname(); err == nil && name != "" && (strings.EqualFold(h, name) || strings.EqualFold(h, name+".local")) {
		return true
	}
	base := s.ssoSettings(ctx).SPBaseURL
	return base != "" && sameHost(base, "https://"+host)
}

// localAddrs are the addresses of the network cards (tests replace it).
var localAddrs = net.InterfaceAddrs

// loopbackURL tells whether an address only works on the console itself.
func loopbackURL(u string) bool {
	p, err := url.Parse(u)
	if err != nil {
		return false
	}
	ip := net.ParseIP(p.Hostname())
	return strings.EqualFold(p.Hostname(), "localhost") || ip != nil && ip.IsLoopback()
}

// noteConsoleURL remembers the address a signed-in user opened a page with.
// The name in a request is whatever its sender writes, and the next approval
// mail links there: once an address is known, only one the server knows as
// its own replaces it (0.86), or a new sign-in (signedInAt). A name never gives
// way to an IP address: one page opened by it would send everybody there.
func (s *Server) noteConsoleURL(r *http.Request) {
	if s.PublicURL != "" || r.Host == "" || !safeConsoleAddress(r.Host) {
		return
	}
	if known := s.ConsoleURL(); known != "" && !loopbackURL(known) && (!s.ownHost(r.Context(), r.Host) || !ipURL(known) && ipURL("https://"+r.Host)) {
		return
	}
	s.setConsoleURL(r)
}

// ipURL tells whether an address names the console by its IP address.
func ipURL(u string) bool {
	p, err := url.Parse(u)
	return err == nil && net.ParseIP(p.Hostname()) != nil
}

// signedInAt remembers the address somebody who may change the settings signed
// in at: that is how the console moves to another name, and a stolen session
// cannot do it. An identity provider answers only at an address that is
// registered there.
func (s *Server) signedInAt(r *http.Request, u User) {
	if s.PublicURL != "" || !u.Can(string(PermSettings)) || r.Host == "" || !safeConsoleAddress(r.Host) || loopbackURL("https://"+r.Host) {
		return
	}
	if known := s.ConsoleURL(); known != "" && !loopbackURL(known) && !ipURL(known) && ipURL("https://"+r.Host) {
		return // a name stays, see noteConsoleURL
	}
	s.setConsoleURL(r)
}

func (s *Server) setConsoleURL(r *http.Request) {
	scheme := "https"
	if r.TLS == nil {
		scheme = "http" // --dev-http
	}
	u := scheme + "://" + r.Host
	if s.ConsoleURL() == u {
		return
	}
	s.seen.mu.Lock()
	s.seen.url = u
	s.seen.mu.Unlock()
	if err := s.store.SetSetting(context.WithoutCancel(r.Context()), settingConsoleURL, u); err != nil {
		s.log.Error("remember the console address", "err", err)
	}
}
