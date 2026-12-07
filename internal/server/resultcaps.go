package server

import (
	"fmt"

	"github.com/max-zit/backupzit/internal/api"
)

// An agent's report is at most 4 MiB, but every run keeps its result in
// the database and the pages show it: the console stores at most
// maxResultField of a result's statistics, errors and command output, and
// a disk list of at most maxDiskInventory (0.71 S26). The kind-specific
// details stay whole: restores and the VMware connection read them, and a
// large vCenter's inventory exceeds the field limit.
const (
	maxResultField   = 256 << 10
	maxDiskInventory = 1 << 20
)

// capResult bounds the stored fields of a run result.
func capResult(res *api.RunResult) {
	defer func() { // after the errors are bounded, so the note is kept
		if len(res.Stats) > maxResultField {
			res.Stats = nil
			res.Errors = append(res.Errors, fmt.Sprintf("the statistics the agent reported were larger than %d KiB and are not kept", maxResultField>>10))
		}
	}()
	n := 0
	for i, e := range res.Errors {
		if n+len(e) > maxResultField {
			more := len(res.Errors) - i
			res.Errors = append(res.Errors[:i:i], fmt.Sprintf("… and %d more errors (not kept)", more))
			break
		}
		n += len(e)
	}
	left := maxResultField
	for i := range res.Commands {
		c := &res.Commands[i]
		c.Stage, c.Error = clip(c.Stage, 64), clip(c.Error, 4<<10)
		left -= len(c.Stage) + len(c.Error)
		if len(c.Output) > max(left, 0) {
			c.Output = clip(c.Output, max(left, 0)) + "…"
		}
		left -= len(c.Output)
	}
}
