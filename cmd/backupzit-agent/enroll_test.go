package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/api"
)

// MED 15a: "enroll --code -" reads the code from the input, so a script
// (the console's push-install) need not put it on the command line.
func TestReadEnrollCode(t *testing.T) {
	code := api.EncodeEnrollCode("https://console:8443", "token-1", "SHA256:abc")
	got, err := readEnrollCode(strings.NewReader("\ufeff\ufeff" + code + "\r\n"))
	if err != nil || got != code {
		t.Fatalf("read %q, %v", got, err)
	}
	if s, tok, fp, err := api.DecodeEnrollCode(got); err != nil || s != "https://console:8443" || tok != "token-1" || fp != "SHA256:abc" {
		t.Fatalf("decode: %s %s %s %v", s, tok, fp, err)
	}
	if _, err := readEnrollCode(strings.NewReader(" \n")); err == nil {
		t.Error("empty input accepted")
	}
}

// X4: the MSI's repair runs "enroll --keep-enrolled": an enrolled agent, or
// one waiting to enroll, keeps its console whatever code the repair was
// given; only an agent with neither enrolls.
func TestEnrollKeepEnrolled(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "backupzit", "agent.json")
	if why := keptEnrollment(cfg); why != "" {
		t.Fatalf("not enrolled: %q", why)
	}
	if err := agent.SavePendingEnrollment(cfg, "https://first:8443", "tok", "SHA256:first"); err != nil {
		t.Fatal(err)
	}
	if why := keptEnrollment(cfg); !strings.Contains(why, "https://first:8443") {
		t.Errorf("pending enrollment: %q", why)
	}
	old := `{"server_url":"https://first:8443","server_fingerprint":"SHA256:first","agent_uuid":"u1","secret":"s1"}`
	if err := os.WriteFile(cfg, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	if why := keptEnrollment(cfg); !strings.Contains(why, "already enrolled") {
		t.Errorf("enrolled: %q", why)
	}
	// The whole command: no connection to the other console, nothing changed.
	code := api.EncodeEnrollCode("https://127.0.0.1:1", "attacker-token", "SHA256:other")
	if err := cmdEnroll(context.Background(), []string{"--config", cfg, "--keep-enrolled", "--if-not-enrolled", "--pending-ok", "--code", code}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(cfg); string(b) != old {
		t.Errorf("configuration changed: %s", b)
	}
	if s := agent.PendingServer(cfg); s != "https://first:8443" {
		t.Errorf("pending enrollment changed to %q", s)
	}
}
