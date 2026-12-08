package sysbackup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 0.72 review R1-3: when lsblk cannot list a device's mounts, the restore
// does not take it for unused; a plain file still is.
func TestInUseFailsSafe(t *testing.T) {
	old := command
	t.Cleanup(func() { command = old })
	command = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		return nil, errors.New("lsblk: unknown column")
	}
	if _, err := os.Stat("/dev/null"); err == nil {
		if _, err := inUse("/dev/null"); err == nil {
			t.Error("device with unreadable mounts taken for unused")
		}
	}
	f := filepath.Join(t.TempDir(), "disk.img")
	if err := os.WriteFile(f, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if m, err := inUse(f); err != nil || m != "" {
		t.Errorf("image file: %q, %v", m, err)
	}
}

// An older lsblk refuses MOUNTPOINTS: MOUNTPOINT is asked for instead,
// also when its --help could not be read.
func TestInUseFallsBackToMountpoint(t *testing.T) {
	if _, err := os.Stat("/dev/null"); err != nil {
		t.Skip("no /dev/null")
	}
	old := command
	t.Cleanup(func() { command = old })
	command = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		a := strings.Join(args, " ")
		switch {
		case a == "--help":
			return []byte("Verfügbare Ausgabespalten:\n NAME x\n"), nil
		case strings.Contains(a, "MOUNTPOINTS"):
			return nil, errors.New("lsblk: unknown column: MOUNTPOINTS")
		default:
			return []byte(`{"blockdevices":[{"name":"null","mountpoint":"/data","type":"disk"}]}`), nil
		}
	}
	m, err := inUse("/dev/null")
	if err != nil || !strings.Contains(m, "/data") {
		t.Fatalf("got %q, %v", m, err)
	}
}

// The parsed tools run with LC_ALL=C.
func TestCommandCLocale(t *testing.T) {
	t.Setenv("LC_ALL", "de_DE.UTF-8")
	out, err := command(context.Background(), "sh", "-c", "echo $LC_ALL")
	if err != nil {
		t.Skip(err)
	}
	if strings.TrimSpace(string(out)) != "C" {
		t.Fatalf("LC_ALL=%q", out)
	}
}
