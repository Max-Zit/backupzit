package agent

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/max-zit/backupzit/internal/update"
)

// #133: once the updated agent runs, the package it was installed from is
// checked again and kept for a rollback of the next update; an update that
// did not take (another version runs), a package of another system or a
// changed one keeps nothing.
func TestKeepUpdatedPackage(t *testing.T) {
	pub, key, _ := ed25519.GenerateKey(rand.Reader)
	keys := []string{base64.StdEncoding.EncodeToString(pub)}
	write := func(dir, version, format string) update.File {
		data := []byte("agent " + version + " " + format)
		sum := sha256.Sum256(data)
		f := update.File{Name: "backupzit-agent_" + version + "_amd64." + format, Kind: "agent", Format: format, Arch: "amd64", Size: int64(len(data)), SHA256: hex.EncodeToString(sum[:])}
		raw, _ := json.Marshal(update.Manifest{Product: "backupzit", Version: version, Files: []update.File{f}})
		if err := os.WriteFile(filepath.Join(dir, f.Name), data, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := update.WriteJSON(filepath.Join(dir, pendingUpdateFile), pendingUpdate{Manifest: string(raw), Signature: update.Sign(raw, key), File: f.Name}, 0o600); err != nil {
			t.Fatal(err)
		}
		return f
	}
	kept := func(dir, version string) error {
		_, _, err := update.KeptPackage(keptUpdateDir(dir), keys, version, agentKinds, "deb")
		return err
	}

	dir := t.TempDir()
	write(dir, "0.72.0", "deb")
	if err := keepUpdatedPackage(dir, "0.72.0", keys, "linux", "amd64"); err != nil {
		t.Fatal(err)
	}
	if err := kept(dir, "0.72.0"); err != nil {
		t.Fatalf("not kept: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, pendingUpdateFile)); err == nil {
		t.Error("pending list not consumed")
	}
	// Nothing pending: nothing to do.
	if err := keepUpdatedPackage(dir, "0.72.0", keys, "linux", "amd64"); err != nil {
		t.Errorf("nothing pending: %v", err)
	}

	for what, c := range map[string]struct {
		own, goarch string
		change      bool
	}{
		"update did not take": {own: "0.72.0", goarch: "amd64"},
		"other processor":     {own: "0.73.0", goarch: "arm64"},
		"changed package":     {own: "0.73.0", goarch: "amd64", change: true},
	} {
		f := write(dir, "0.73.0", "deb")
		if c.change {
			_ = os.WriteFile(filepath.Join(dir, f.Name), []byte("evil"), 0o600)
		}
		if err := keepUpdatedPackage(dir, c.own, keys, "linux", c.goarch); err == nil {
			t.Errorf("%s: kept", what)
		}
		if err := kept(dir, "0.72.0"); err != nil {
			t.Errorf("%s: the package kept before is gone: %v", what, err)
		}
		if _, err := os.Stat(filepath.Join(dir, pendingUpdateFile)); err == nil {
			t.Errorf("%s: pending list not consumed", what)
		}
	}
	// The next good update replaces it.
	write(dir, "0.73.0", "deb")
	if err := keepUpdatedPackage(dir, "0.73.0-legacy", keys, "linux", "amd64"); err != nil || kept(dir, "0.73.0") != nil || kept(dir, "0.72.0") == nil {
		t.Errorf("0.73.0 not kept instead of 0.72.0: %v", err)
	}
}
