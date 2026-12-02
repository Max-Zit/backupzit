//go:build !windows

// Package hyperv backs up Hyper-V VMs from the agent on a Hyper-V host
// (Windows only).
package hyperv

import (
	"context"
	"errors"

	"github.com/max-zit/backupzit/internal/hypinv"
	"github.com/max-zit/backupzit/internal/repo"
)

var errUnsupported = errors.New("Hyper-V backups run on a Windows Hyper-V host")

func Available() bool { return false }

func VMIDFor(string) int { return 0 }

func GetInventory(context.Context) (*hypinv.Inventory, error) { return nil, errUnsupported }

func CleanupCheckpoints(context.Context) ([]string, error) { return nil, errUnsupported }

func CleanLeftovers(context.Context, func(string, ...any)) ([]string, error) {
	return nil, errUnsupported
}

type BackupOptions struct {
	VMIDs    []int
	Exclude  []int
	Cluster  bool
	Hostname string
	Version  string
	Tags     []string
	// RequireAppConsistent: no crash-consistent fallback (see ErrNotAppConsistent).
	RequireAppConsistent bool
	// ExcludeDisks are disk files left out (see DiskExcluded).
	ExcludeDisks      []string
	CrashConsistentOK []string
	Progress          func(done, total uint64)
	Log               func(msg string, args ...any)
	// VMStarted and VMFinished (optional) tell which VM the backup works
	// on and the result of each, for the run's progress (0.57).
	VMStarted  func(name string, total int)
	VMFinished func(name string, failed bool)
}

func Backup(context.Context, *repo.Repository, BackupOptions) (*repo.Snapshot, error) {
	return nil, errUnsupported
}

type RestoreOptions struct {
	VMID      int
	AsNew     bool
	Name      string
	Folder    string
	Overwrite bool
	Start     bool
	Cluster   bool
	Progress  func(done, total uint64)
	Log       func(msg string, args ...any)
}

type RestoreResult struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	Host    string   `json:"host"`
	Disks   []string `json:"disks"`
	Bytes   uint64   `json:"bytes"`
	Started bool     `json:"started,omitempty"`
	NewMACs bool     `json:"new_macs,omitempty"`
	Notes   []string `json:"notes,omitempty"`
}

func Restore(context.Context, *repo.Repository, *repo.Snapshot, RestoreOptions) (*RestoreResult, error) {
	return nil, errUnsupported
}

func RCTInfo(string, string) (bool, string, uint64, int, error) {
	return false, "", 0, 0, errUnsupported
}
