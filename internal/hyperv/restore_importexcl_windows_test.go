package hyperv

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 0.72 review R1-2: the import writes only new configuration files. One
// that exists (a VM this host cannot see, e.g. on another node of a
// Cluster Shared Volume) is neither overwritten nor removed, and a failed
// import removes only the files it wrote.
func TestImportRestoreKeepsExistingFiles(t *testing.T) {
	cfg := vmInfo{ID: "a64fb4a9-6ab2-4437-ac94-dc1964d2eca4", Name: "Win-VM1"}
	originalPS := ps
	defer func() { ps = originalPS }()
	calls := 0
	ps = func(context.Context, string) ([]byte, error) {
		calls++
		return nil, errors.New("Hyper-V refused the configuration")
	}

	dir := t.TempDir()
	cfgDir := filepath.Join(dir, "Virtual Machines")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	live := filepath.Join(cfgDir, cfg.ID+".vmgs")
	if err := os.WriteFile(live, []byte("live vTPM state"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := importRestore(context.Background(), cfg, dir, nil, []byte("config"), []byte("guest state"), []byte("rs"), ""); err == nil || !strings.Contains(err.Error(), "exists already") {
		t.Fatalf("import over an existing file: %v", err)
	}
	if b, _ := os.ReadFile(live); string(b) != "live vTPM state" {
		t.Errorf("existing guest state overwritten: %q", b)
	}
	if _, err := os.Stat(filepath.Join(cfgDir, cfg.ID+".vmcx")); !os.IsNotExist(err) {
		t.Error("the configuration written before the refusal was left behind")
	}
	if calls != 0 {
		t.Error("Hyper-V was asked to import")
	}

	// A runtime state file the import did not write survives its failure.
	dir2 := t.TempDir()
	cfgDir2 := filepath.Join(dir2, "Virtual Machines")
	if err := os.MkdirAll(cfgDir2, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := importRestore(context.Background(), cfg, dir2, nil, []byte("config"), []byte("guest state"), nil, ""); err == nil {
		t.Fatal("failed import reported success")
	}
	for _, ext := range []string{".vmcx", ".vmgs"} {
		if _, err := os.Stat(filepath.Join(cfgDir2, cfg.ID+ext)); !os.IsNotExist(err) {
			t.Errorf("%s of the failed import left behind", ext)
		}
	}
	rs := filepath.Join(cfgDir2, cfg.ID+".VMRS")
	if err := os.WriteFile(rs, []byte("foreign"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := importRestore(context.Background(), cfg, dir2, nil, []byte("config"), []byte("guest state"), nil, ""); err == nil {
		t.Fatal("import with a foreign runtime state file")
	}
	if b, _ := os.ReadFile(rs); string(b) != "foreign" {
		t.Error("a runtime state file the import did not write was removed")
	}
}

// A failed VM lookup stops the restore instead of reading as "the VM is
// gone" (which recreates it next to the one that exists).
func TestLookupVMErrors(t *testing.T) {
	originalPS := ps
	defer func() { ps = originalPS }()
	ps = func(context.Context, string) ([]byte, error) { return nil, errors.New("WMI timeout") }
	if _, err := lookupVM(context.Background(), "a64fb4a9-6ab2-4437-ac94-dc1964d2eca4"); err == nil {
		t.Error("lookupVM: failure read as no VM")
	}
	if _, err := findByName(context.Background(), "Win-VM1"); err == nil {
		t.Error("findByName: failure read as no VM")
	}
	ps = func(context.Context, string) ([]byte, error) { return nil, nil }
	if vm, err := lookupVM(context.Background(), "a64fb4a9-6ab2-4437-ac94-dc1964d2eca4"); vm != nil || err != nil {
		t.Errorf("no VM: %v %v", vm, err)
	}
}
