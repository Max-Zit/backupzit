package server

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// 0.78 S5: a host name from the request with characters that no host name
// has is not taken as the console's address (it goes into install scripts
// and enrollment codes).
func TestPublicURLRefusesOddHost(t *testing.T) {
	s := &Server{AgentPort: "8443"}
	for _, host := range []string{"a'b", `a"b`, `a\b`, "a$(id)", "a`id`", "a;b", "a b", "a\nb", "a\tb", "a’b"} {
		r := httptest.NewRequest("GET", "/agents", nil)
		r.Host = host
		if got := s.publicURL(r); got != "" {
			t.Errorf("%q: %q, want none", host, got)
		}
	}
	for host, want := range map[string]string{
		"backup.lan":           "https://backup.lan:8443",
		"backup_1.lan:443":     "https://backup_1.lan:8443",
		"[fe80::1%25eth0]:443": "https://[fe80::1%25eth0]:8443",
	} {
		r := httptest.NewRequest("GET", "/agents", nil)
		r.Host = host
		if got := s.publicURL(r); got != want {
			t.Errorf("%q: %q, want %q", host, got, want)
		}
	}
}

func TestScriptQuoting(t *testing.T) {
	for in, want := range map[string]string{
		"https://a:8443/x": "'https://a:8443/x'",
		"a'b":              `'a'\''b'`,
		"$(id);`x`":        "'$(id);`x`'",
		"''":               `''\'''\'''`,
	} {
		if got := shellQuote(in); got != want {
			t.Errorf("shellQuote(%q) = %s, want %s", in, got, want)
		}
	}
	for in, want := range map[string]string{
		"https://a:8443/x": "'https://a:8443/x'",
		"a'b":              "'a''b'",
		"a’b‘c‚d‛e":        "'a’’b‘‘c‚‚d‛‛e'",
		"$x":               "'$x'",
	} {
		if got := psq(in); got != want {
			t.Errorf("psq(%q) = %s, want %s", in, got, want)
		}
	}
}

// An install refuses a console address with such characters, whether it
// came from the request or the public URL.
func TestDeployRefusesOddConsoleAddress(t *testing.T) {
	s := &Server{}
	q := deployRequest{Host: "127.0.0.1", Port: 22, OS: "linux", User: "root", Password: "pw-1"}
	for _, u := range []string{"", "https://a'b:8443", "https://a;b:8443", "https://a b:8443"} {
		if _, err := s.startDeploy(q, u); err != errDeployConsoleAddress {
			t.Errorf("%q: %v", u, err)
		}
	}
}

// The package address goes into the Linux install script as one quoted
// word, whatever it holds.
func TestDeployLinuxQuotesURL(t *testing.T) {
	dist := t.TempDir()
	os.WriteFile(filepath.Join(dist, "backupzit-agent_0.63.0_amd64.deb"), []byte("deb"), 0o644)
	s := &Server{DistDir: dist}
	f := &fakeSSH{t: t, uid: "0"}
	host, port, _ := net.SplitHostPort(f.serve(t))
	q := deployRequest{Host: host, OS: "linux", User: "root", Password: "pw-1"}
	q.Port, _ = strconv.Atoi(port)
	if err := q.validate(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := s.deployLinux(ctx, &deployment{secrets: q.secrets()}, q, "https://con'sole:8443", "BZ1-CODE123"); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var script string
	for _, r := range f.runs {
		if strings.Contains(r.stdin, "package installed") {
			script = r.stdin
		}
	}
	if !strings.Contains(script, `curl -fsSk -o "$t/backupzit-agent_0.63.0_amd64.deb" 'https://con'\''sole:8443/api/deploy/`) ||
		!strings.Contains(script, `wget -q --no-check-certificate -O "$t/backupzit-agent_0.63.0_amd64.deb" 'https://con'\''sole:8443/api/deploy/`) {
		t.Errorf("the URL is not quoted in the script:\n%s", script)
	}
}

// 0.78 S5: the port-80 server limits every phase of a connection.
func TestPort80ServerTimeouts(t *testing.T) {
	hs := newPort80Server(http.NotFoundHandler())
	if hs.ReadHeaderTimeout <= 0 || hs.ReadTimeout <= 0 || hs.WriteTimeout <= 0 || hs.IdleTimeout <= 0 {
		t.Errorf("timeouts: header %v, read %v, write %v, idle %v", hs.ReadHeaderTimeout, hs.ReadTimeout, hs.WriteTimeout, hs.IdleTimeout)
	}
}
