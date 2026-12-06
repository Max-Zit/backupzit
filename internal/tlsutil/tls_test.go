package tlsutil

import (
	"context"
	"crypto/tls"
	"errors"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"
)

func startPinnedServer(t *testing.T, dir string) (*httptest.Server, tls.Certificate, *int) {
	t.Helper()
	cert, err := LoadOrCreateCert(dir, []string{"127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	requests := new(int)
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*requests++
		w.WriteHeader(http.StatusNoContent)
	}))
	ts.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	ts.StartTLS()
	t.Cleanup(ts.Close)
	return ts, cert, requests
}

func pinnedClient(fp string) *http.Client {
	return &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: PinnedConfig(fp)}}
}

// M-43: a client pinned to a fingerprint talks to the server with that
// certificate and to no other, whatever else the other server presents.
func TestPinnedConfigAcceptsOnlyThePinnedCertificate(t *testing.T) {
	ts, cert, requests := startPinnedServer(t, t.TempDir())
	fp := CertFingerprint(cert)

	resp, err := pinnedClient(fp).Get(ts.URL)
	if err != nil {
		t.Fatalf("pinned server refused: %v", err)
	}
	resp.Body.Close()
	if *requests != 1 {
		t.Fatalf("requests: %d", *requests)
	}

	// Another certificate for the same address (a man in the middle, or the
	// console after its certificate was replaced) is not accepted, and the
	// request is never sent.
	other, otherCert, otherRequests := startPinnedServer(t, t.TempDir())
	if CertFingerprint(otherCert) == fp {
		t.Fatal("two generated certificates are equal")
	}
	_, err = pinnedClient(fp).Get(other.URL)
	if err == nil || !errors.Is(err, ErrFingerprintMismatch) && !strings.Contains(err.Error(), "fingerprint mismatch") {
		t.Fatalf("a different certificate was accepted or failed oddly: %v", err)
	}
	if *otherRequests != 0 {
		t.Errorf("a request reached the server whose certificate was not pinned")
	}

	// Garbage and empty pins pin nothing.
	for _, bad := range []string{"", "SHA256:", "sha256:" + strings.TrimPrefix(fp, "SHA256:"), strings.TrimPrefix(fp, "SHA256:")} {
		if resp, err := pinnedClient(bad).Get(ts.URL); err == nil {
			resp.Body.Close()
			t.Errorf("pin %q accepted the server", bad)
		}
	}
}

func TestPinnedConfigNeedsTLS12(t *testing.T) {
	if got := PinnedConfig("x").MinVersion; got < tls.VersionTLS12 {
		t.Errorf("minimum TLS version %x", got)
	}
}

func TestFetchFingerprintMatchesTheCertificate(t *testing.T) {
	ts, cert, _ := startPinnedServer(t, t.TempDir())
	addr := strings.TrimPrefix(ts.URL, "https://")
	fp, err := FetchFingerprint(context.Background(), addr)
	if err != nil || fp != CertFingerprint(cert) {
		t.Fatalf("%q %v, want %q", fp, err, CertFingerprint(cert))
	}
	if !strings.HasPrefix(fp, "SHA256:") {
		t.Errorf("format: %s", fp)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := FetchFingerprint(ctx, "127.0.0.1:1"); err == nil {
		t.Error("fingerprint of a closed port")
	}
}

func TestLoadOrCreateCertKeepsItsCertificate(t *testing.T) {
	dir := t.TempDir()
	first, err := LoadOrCreateCert(dir, []string{"example.test", "127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	second, err := LoadOrCreateCert(dir, []string{"other.test"})
	if err != nil {
		t.Fatal(err)
	}
	if CertFingerprint(first) != CertFingerprint(second) {
		t.Error("the certificate changed when the folder already held one: every pinned client would break")
	}
	if exp, ok := Expires(first); !ok || time.Until(exp) < 300*24*time.Hour {
		t.Errorf("certificate expires %v (ok %v)", exp, ok)
	}
	if runtime.GOOS != "windows" {
		// the private key is for the owner only
		// (checked by file mode on systems that have one)
		assertPrivate(t, dir)
	}
	if _, ok := Expires(tls.Certificate{}); ok {
		t.Error("an empty certificate has an expiry")
	}
	if CertFingerprint(tls.Certificate{}) != "" {
		t.Error("an empty certificate has a fingerprint")
	}
}
