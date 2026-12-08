package server

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// Strict-Transport-Security comes only from the web port with a trusted
// certificate, never from the agents' port 8443 with the console's own
// certificate, never with includeSubDomains or preload; the switch under
// Settings → Sign-in & security turns it into max-age=0 (browsers forget).
func TestWebPortHSTS(t *testing.T) {
	ca := newTestCA(t)
	w, addr := testWeb(t)
	c, k := ca.leaf(t, []string{"backup.example.com"}, time.Now().Add(-time.Hour), time.Now().Add(90*24*time.Hour))
	if err := w.saveCert(c, k); err != nil {
		t.Fatal(err)
	}
	if err := w.apply(CertSettings{Mode: "upload", Hostname: "backup.example.com", Port: 443}); err != nil {
		t.Fatal(err)
	}
	cl := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: ca.pool, ServerName: "backup.example.com"}}}
	hsts := func() string {
		t.Helper()
		resp, err := cl.Get("https://" + addr(":443") + "/login")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.Header.Get("Strict-Transport-Security")
	}
	if got := hsts(); got != "max-age=86400" {
		t.Errorf("web port with a trusted certificate: %q, want max-age=86400 (no includeSubDomains, no preload)", got)
	}

	// The agents' port (main handler, the console's own certificate) never.
	main := httptest.NewTLSServer(w.s.MainHandler())
	defer main.Close()
	resp, err := main.Client().Get(main.URL + "/login")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if got := resp.Header.Get("Strict-Transport-Security"); got != "" {
		t.Errorf("port 8443 sends HSTS: %q", got)
	}

	// Turned off: max-age=0 on the web port.
	w.s.access.mu.Lock()
	w.s.access.v, w.s.access.at = WebAccess{NoHSTS: true}, time.Now()
	w.s.access.mu.Unlock()
	if got := hsts(); got != "max-age=0" {
		t.Errorf("switched off: %q, want max-age=0", got)
	}

	// Not trusted: self-signed upload, the Let's Encrypt test system, the
	// console certificate only.
	self := &tls.Certificate{Certificate: [][]byte{ca.cert.Raw}}
	leaf, err := parseKeyPair(c, k, "backup.example.com", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for name, x := range map[string]struct {
		c   *tls.Certificate
		cfg CertSettings
		ok  bool
	}{
		"uploaded, CA-signed": {leaf, CertSettings{Mode: "upload"}, true},
		"Let's Encrypt":       {leaf, CertSettings{Mode: "acme"}, true},
		"self-signed upload":  {self, CertSettings{Mode: "upload"}, false},
		"Let's Encrypt test":  {leaf, CertSettings{Mode: "acme", ACMEDirectory: letsEncryptStaging}, false},
		"console only":        {leaf, CertSettings{Mode: "self"}, false},
		"no certificate":      {nil, CertSettings{Mode: "upload"}, false},
	} {
		if got := trustedWebCert(x.c, x.cfg); got != x.ok {
			t.Errorf("%s: trusted %v, want %v", name, got, x.ok)
		}
	}
	// Plain HTTP (no TLS): nothing.
	if v := w.hstsValue(httptest.NewRequest("GET", "http://backup.example.com/login", nil)); v != "" {
		t.Errorf("plain HTTP: %q", v)
	}
}
