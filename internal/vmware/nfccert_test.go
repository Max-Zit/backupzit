package vmware

import (
	"context"
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/vim25/soap"
)

// #192: an import through vCenter uploads to the ESXi host itself. Another
// address is accepted only with the certificate vCenter named for exactly
// that address, never with one named for another host.
func TestOtherHostNeedsNamedCertificate(t *testing.T) {
	ctx := context.Background()
	model := simulator.VPX()
	defer model.Remove()
	if err := model.Create(); err != nil {
		t.Fatal(err)
	}
	model.Service.TLS = new(tls.Config)
	s := model.Service.NewServer()
	defer s.Close()
	pw, _ := s.URL.User.Password()
	c, err := Connect(ctx, Conn{Host: s.URL.Host, User: s.URL.User.Username(), Password: pw})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Logout()

	esx := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) }))
	defer esx.Close()
	host := strings.TrimPrefix(esx.URL, "https://")
	get := func() error {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, esx.URL, nil)
		return c.vim.Do(ctx, req, func(*http.Response) error { return nil })
	}
	if err := get(); err == nil {
		t.Fatal("a host vCenter named no certificate for was accepted")
	}
	// A thumbprint named for this address must match its certificate
	// (httptest servers all share one certificate, so take another value).
	c.vim.SetThumbprint(host, strings.Repeat("AB:", 19)+"AB")
	if err := get(); err == nil {
		t.Fatal("a certificate that does not match the named thumbprint was accepted")
	}
	c.vim.SetThumbprint(host, soap.ThumbprintSHA1(esx.Certificate()))
	if err := get(); err != nil {
		t.Fatalf("the certificate vCenter named was refused: %v", err)
	}
	// The connection's own host keeps working (pinned on first use).
	if _, err := c.Hosts(ctx); err != nil {
		t.Fatalf("vCenter itself: %v", err)
	}
}
