package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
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
	// maxHypervisor bounds the stored VM list of an agent or a VMware
	// connection (its report is below 4 MiB).
	maxHypervisor = 8 << 20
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

// maxBigDetails bounds them as the database writes them out: the report itself
// is at most 4 MiB, but numbers with an exponent get longer.
const maxBigDetails = 6 << 20

// bigDetails are the kinds whose details stay whole.
var bigDetails = map[string]bool{api.KindVMBackup: true, api.KindCopy: true, api.KindVMwareProbe: true, api.KindRepoScan: true, api.KindRecover: true}

// capDetails drops details no run of this kind can need.
func capDetails(kind string, res *api.RunResult) {
	if !storableJSON(res.Details) {
		res.Details = nil
		res.Errors = append(res.Errors, "the details the agent reported held numbers the console cannot store and are not kept")
	}
	limit := maxResultDetails
	if bigDetails[kind] {
		limit = maxBigDetails
	}
	if writtenSize(res.Details) > limit {
		res.Details = nil
		res.Errors = append(res.Errors, fmt.Sprintf("the details the agent reported were larger than %d KiB and are not kept", limit>>10))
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
		if writtenSize(res.Stats) > maxResultField {
			res.Stats = nil
			res.Errors = append(res.Errors, fmt.Sprintf("the statistics the agent reported were larger than %d KiB and are not kept", maxResultField>>10))
		}
		if !storableJSON(res.Stats) {
			res.Stats = nil
			res.Errors = append(res.Errors, "the statistics the agent reported held numbers the console cannot store and are not kept")
		}
	}()
	n := 0
	for i, e := range res.Errors {
		// The number counts too: empty ones have no size of their own.
		if n+len(e) > maxResultField || i >= maxResultErrors {
			more := len(res.Errors) - i
			res.Errors = append(res.Errors[:i:i], fmt.Sprintf("… and %d more errors (not kept)", more))
			break
		}
		n += len(e)
	}
	if len(res.Commands) > maxResultCommands {
		res.Commands = res.Commands[:maxResultCommands:maxResultCommands]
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

// maxResultErrors and maxResultCommands bound the lists of a result, which
// every list of runs reads (a run has a command before and one after it).
const (
	maxResultErrors   = 5000
	maxResultCommands = 16
)

// maxNumberLen and maxNumberExp bound a number in JSON an agent reports.
const (
	maxNumberLen = 40
	maxNumberExp = 30
)

// writtenSize is about how long the JSON raw gets when PostgreSQL writes it
// out: 1e30 comes back as all its 31 digits.
func writtenSize(raw []byte) int {
	size := len(raw)
	eachNumber(raw, func(num []byte) bool {
		if e := bytes.IndexAny(num, "eE"); e >= 0 {
			n, _ := strconv.Atoi(string(num[e+1:]))
			size += max(n, -n)
		}
		return true
	})
	return size
}

// storableJSON reports whether every number in raw (valid JSON) is of a
// sane length and exponent. PostgreSQL keeps a jsonb number like 1e100000 in
// a few bytes and writes out all its digits when the row is read: a small
// report could make a row, and every list with it, unreadable.
func storableJSON(raw []byte) bool {
	return eachNumber(raw, func(num []byte) bool {
		if len(num) > maxNumberLen {
			return false
		}
		if e := bytes.IndexAny(num, "eE"); e >= 0 {
			if n, err := strconv.Atoi(string(num[e+1:])); err != nil || n > maxNumberExp || n < -maxNumberExp {
				return false
			}
		}
		return true
	})
}

// eachNumber calls f for the numbers in the JSON raw until it returns false.
func eachNumber(raw []byte, f func(num []byte) bool) bool {
	for i := 0; i < len(raw); i++ {
		switch c := raw[i]; {
		case c == '"':
			for i++; i < len(raw) && raw[i] != '"'; i++ {
				if raw[i] == '\\' {
					i++
				}
			}
		case c == '-' || c >= '0' && c <= '9':
			start := i
			for i < len(raw) && strings.IndexByte("+-.eE0123456789", raw[i]) >= 0 {
				i++
			}
			num := raw[start:i]
			i-- // the loop steps over it
			if !f(num) {
				return false
			}
		}
	}
	return true
}

// typedJSON decodes a list an agent reported into the type the console
// reads it as and encodes it again, so that nothing else is stored. ok is
// false for one that does not decode or gets larger than limit: the list
// stored before stays.
func typedJSON[T any](raw []byte, limit int) (b []byte, ok bool) {
	var v T
	if json.Unmarshal(raw, &v) != nil {
		return nil, false
	}
	b, err := json.Marshal(v)
	return b, err == nil && len(b) <= limit
}
