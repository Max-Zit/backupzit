package server

import (
	"crypto/sha256"
	"encoding/base64"
	"regexp"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/tlsutil"
)

// The Windows install script pins the console certificate. PowerShell
// compares what [Convert]::ToBase64String gives (padded base64 of the
// certificate's SHA-256) with the value in the script: that value must be
// exactly this string, and compared case-sensitively, or every Windows
// installation fails (or accepts a certificate whose hash differs in case).
func TestWindowsDeployCertPin(t *testing.T) {
	cert, err := tlsutil.LoadOrCreateCert(t.TempDir(), []string{"localhost"})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(cert.Certificate[0])
	powershell := base64.StdEncoding.EncodeToString(sum[:]) // what the target computes

	ps := psCertPin(tlsutil.CertFingerprint(cert))
	m := regexp.MustCompile(`\$fp = '([^']*)'`).FindStringSubmatch(ps)
	if m == nil {
		t.Fatalf("no pinned value in the script:\n%s", ps)
	}
	if m[1] != powershell {
		t.Errorf("pinned %q, but PowerShell computes %q for the console's certificate", m[1], powershell)
	}
	if !strings.Contains(ps, "-ceq $fp") || strings.Contains(ps, " -eq $fp") {
		t.Errorf("the comparison must be case-sensitive (-ceq):\n%s", ps)
	}
	if strings.Contains(ps, "{ $true }") {
		t.Error("a valid fingerprint must not accept every certificate")
	}
	// Without a usable fingerprint the old acceptance stays (the package's
	// SHA-256 is still checked).
	for _, fp := range []string{"", "SHA256:not base64!", "abc"} {
		if got := psCertPin(fp); !strings.Contains(got, "{ $true }") {
			t.Errorf("%q: %s", fp, got)
		}
	}
}
