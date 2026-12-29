package server

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// The metadata of a SAML provider is read again after a while, as it changes its
// certificate; one that does not answer then keeps what is known.
func TestSAMLMetadataIsReadAgain(t *testing.T) {
	xml := []byte(`<EntityDescriptor xmlns="urn:oasis:names:tc:SAML:2.0:metadata" entityID="https://idp.example"><IDPSSODescriptor protocolSupportEnumeration="urn:oasis:names:tc:SAML:2.0:protocol"><SingleSignOnService Binding="urn:oasis:names:tc:SAML:2.0:bindings:HTTP-Redirect" Location="https://idp.example/sso"/></IDPSSODescriptor></EntityDescriptor>`)
	var reads atomic.Int32
	var down atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reads.Add(1)
		if down.Load() {
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write(xml)
	}))
	defer ts.Close()
	key, crt, err := newSPKey()
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	c := SSOSettings{Protocol: "saml", MetadataURL: ts.URL, SPKey: key, SPCert: crt, SPBaseURL: "https://console.test"}
	ssoProviders.forget()
	defer ssoProviders.forget()
	r := httptest.NewRequest("GET", "https://console.test/login", nil)
	get := func(what string, want int32) {
		t.Helper()
		if _, err := s.serviceProvider(context.Background(), c, r); err != nil {
			t.Errorf("%s: %v", what, err)
		}
		if n := reads.Load(); n != want {
			t.Errorf("%s: read %d times, want %d", what, n, want)
		}
	}
	old := func() {
		ssoProviders.mu.Lock()
		ssoProviders.idpAt = time.Now().Add(-2 * idpMaxAge)
		ssoProviders.mu.Unlock()
	}
	get("first", 1)
	get("known", 1)
	old()
	get("after an hour", 2)
	old()
	down.Store(true)
	get("provider down", 3)
	get("not asked at every sign-in", 3)
}

// An archive tells what is not in it, and a file that ends early is an error.
func TestArchiveNamesMissingFiles(t *testing.T) {
	var b bytes.Buffer
	zw := zip.NewWriter(&b)
	if err := errors.Join(noteMissing(zw, []string{`\a.doc: why`}), zw.Close()); err != nil {
		t.Fatal(err)
	}
	zr, err := zip.NewReader(bytes.NewReader(b.Bytes()), int64(b.Len()))
	if err != nil || len(zr.File) != 1 {
		t.Fatal(err)
	}
	f, _ := zr.File[0].Open()
	if s, _ := io.ReadAll(f); !strings.Contains(string(s), `\a.doc: why`) {
		t.Errorf("%q", s)
	}
	if err := copyWhole(io.Discard, strings.NewReader("abc"), 4); err == nil {
		t.Error("a short file is no error")
	}
	if err := copyWhole(io.Discard, strings.NewReader("abc"), 3); err != nil {
		t.Error(err)
	}
}

func TestUserInfoRefused(t *testing.T) {
	for s, want := range map[string]bool{
		"403 Forbidden: no": true, "401 Unauthorized: ": true, "oidc: failed to decode userinfo: x": true,
		"429 Too Many Requests: ": false, "408 Request Timeout: ": false, "503 Service Unavailable: ": false,
		"context deadline exceeded": false, "unexpected EOF": false, `Get "https://idp/userinfo": dial tcp: refused`: false,
	} {
		if got := userInfoRefused(errors.New(s)); got != want {
			t.Errorf("%s: %v", s, got)
		}
	}
	if (SSOSettings{DefaultRole: "viewer"}).usesGroups() || !(SSOSettings{ViewerGroup: "x"}).usesGroups() {
		t.Error("usesGroups")
	}
}
