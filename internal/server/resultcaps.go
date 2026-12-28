package server

import (
	"fmt"
	"strings"

	"github.com/max-zit/backupzit/internal/api"
)

// An agent's report is at most 4 MiB, but every run keeps its result in
// the database and the pages show it: the console stores at most
// maxResultField of a result's statistics, errors and command output, and
// a disk list of at most maxDiskInventory (0.71 S26). The kind-specific
// details have a larger limit (capDetails): restores and the VMware connection
// read them, and a large vCenter's inventory exceeds the field limit.
const (
	maxResultField   = 256 << 10
	maxDiskInventory = 1 << 20
	// maxResultMessage bounds a run's message: it goes into every list,
	// mail and report. One of several MiB made mail servers refuse the daily
	// report of all agents.
	maxResultMessage = 16 << 10
	// maxStorageBytes is the largest size of a repository or a storage an
	// agent can report (1 EiB); more is a mistake or an attempt to upset the
	// sums of a storage target other agents use too.
	maxStorageBytes = 1 << 60
)

// maxResultDetails bounds the details of kinds that describe one computer;
// those of virtual machines and storage scans can fill a whole report.
const maxResultDetails = 1 << 20

// bigDetails are the kinds whose details stay whole.
var bigDetails = map[string]bool{api.KindVMBackup: true, api.KindCopy: true, api.KindVMwareProbe: true, api.KindRepoScan: true, api.KindRecover: true}

// capDetails drops details no run of this kind can need.
func capDetails(kind string, res *api.RunResult) {
	if len(res.Details) > maxResultDetails && !bigDetails[kind] {
		res.Details = nil
		res.Errors = append(res.Errors, fmt.Sprintf("the details the agent reported were larger than %d KiB and are not kept", maxResultDetails>>10))
	}
}

// capResult bounds the stored fields of a run result.
func capResult(res *api.RunResult) {
	res.Message = strings.ReplaceAll(strings.ToValidUTF8(res.Message, "?"), "\x00", "")
	if len(res.Message) > maxResultMessage {
		res.Message = clip(res.Message, maxResultMessage) + "…"
	}
	res.SnapshotID = clip(res.SnapshotID, 128)
	if res.RepoBytes > maxStorageBytes {
		res.RepoBytes = 0 // not recorded
	}
	if res.StorageTotal > maxStorageBytes || res.StorageFree > res.StorageTotal {
		res.StorageTotal, res.StorageFree = 0, 0
	}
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
