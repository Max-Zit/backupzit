//go:build !windows

package hyperv

import (
	"context"

	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/vmspec"
)

// RestoreSpec is only available on Windows.
func RestoreSpec(context.Context, *repo.Repository, *repo.Snapshot, vmspec.Spec, SpecOptions) (*RestoreResult, error) {
	return nil, errUnsupported
}
