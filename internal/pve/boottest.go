package pve

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/max-zit/backupzit/internal/leftover"
	"github.com/max-zit/backupzit/internal/repo"
)

// BootResult is the outcome of booting one VM of a backup.
type BootResult struct {
	VMID    int    `json:"vmid"` // guest in the backup
	Name    string `json:"name"`
	Booted  bool   `json:"booted"`  // the QEMU guest agent answered
	Running bool   `json:"running"` // the VM kept running (no guest agent to ask)
	Seconds int    `json:"seconds"`
	Error   string `json:"error,omitempty"`
	// Snapshot is the tested backup (0.61: a test can also boot the oldest
	// kept one); Checks are the job's checks inside the VM; Passed means
	// the guest agent answered and every check passed.
	Snapshot string        `json:"snapshot,omitempty"`
	Checks   []CheckResult `json:"checks,omitempty"`
	Passed   bool          `json:"passed,omitempty"`
	// LeftOut are the settings the isolated copy was started without
	// (hookscript, args, passed-through devices, …, 0.62).
	LeftOut []string `json:"left_out,omitempty"`
	// Skipped: why the VM was not started (then nothing else is set).
	Skipped string `json:"skipped,omitempty"`
	// CleanupError: the test VM could not be removed; the agent tries again.
	CleanupError string `json:"cleanup_error,omitempty"`
}

// bootTests are the IDs of the test VMs of this process: the janitor removes
// only those of one that ended.
var bootTests sync.Map

// discardBootTest removes the test VM vmid with the given mark and what belongs
// to it. Another guest that has the ID by now, or a test VM somebody moved to a
// storage of his own to keep it, is left alone. One without any disk holds nothing
// to keep. The janitor calls it with the guest's vmlock held.
func discardBootTest(ctx context.Context, vmid int, mark string) error {
	conf, ok, err := guestConf(Guest{VMID: vmid, Type: "qemu"})
	switch {
	case err != nil:
		return err
	case !ok:
		if _, err := configPath("lxc", vmid); err == nil {
			return nil
		}
		endInstantServer(ctx, vmid, false)
		return os.RemoveAll(filepath.Join(instantDir, "images", strconv.Itoa(vmid)))
	case !strings.Contains(mainSection(conf), "BackupZit "+mark+" "):
		return nil
	}
	if !strings.Contains(mainSection(conf), InstantStorage+":") {
		disks, passed := configDisks("qemu", conf)
		if len(passed) > 0 || slices.ContainsFunc(disks, func(d diskEntry) bool { return !d.CloudInit }) {
			return nil
		}
	}
	return destroyInstant(ctx, vmid)
}

// noDisksNote: why a VM of the backup is not started.
const noDisksNote = "the backup holds no disk of it"

// BootTest starts a VM of a backup as an isolated instant VM (network cards
// disconnected), waits until its QEMU guest agent answers, and deletes it
// again. VMs without the guest agent count as running when they did not
// stop within a minute. checks run in the booted VM through the guest agent;
// each may take until timeout after the agent answered.
func BootTest(ctx context.Context, sn *repo.Snapshot, vmid int, timeout time.Duration, checks []Check, opts InstantOptions) (res BootResult) {
	res = BootResult{VMID: vmid, Snapshot: sn.ID.String()}
	g, err := FindGuest(sn, vmid)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	res.Name = g.Name
	if len(g.Disks) == 0 {
		res.Skipped = noDisksNote
		return res
	}
	opts.VMID, opts.NewVMID, opts.Start, opts.Isolated = vmid, -1, true, true
	if opts.Name == "" {
		opts.Name = "boot-test-" + strconv.Itoa(vmid)
	}
	// In the ledger before the VM exists: the VM and its disk server live on
	// when the agent is killed in the middle of the test.
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		res.Error = err.Error()
		return res
	}
	it := leftover.Item{Platform: leftover.Proxmox, Kind: leftover.KindBootTest, VMName: opts.Name, Name: "boot test " + hex.EncodeToString(b[:]), Detail: "qemu"}
	opts.mark = it.Name
	opts.held = func(id int) {
		it.VM = strconv.Itoa(id)
		bootTests.Store(id, true)
		leftover.Add(ctx, it)
	}
	defer func() {
		id, err := strconv.Atoi(it.VM)
		if err != nil {
			return // no ID was taken
		}
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Minute)
		defer cancel()
		if err := discardBootTest(c, id, it.Name); err != nil {
			leftover.Failed(it, err)
			res.CleanupError = fmt.Sprintf("the test VM %d could not be removed (%v); the agent tries again and the dashboard lists it until it is gone", id, err)
		} else {
			leftover.Done(it)
		}
		bootTests.Delete(id)
	}()
	start := time.Now()
	ir, err := InstantStart(ctx, sn, opts)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	res.LeftOut = ir.LeftOut
	if !ir.Started {
		res.Error = "the VM did not start: " + strings.Join(ir.Notes, "; ")
		return res
	}
	id := strconv.Itoa(ir.VMID)
	agent := hasGuestAgent(g.Config)
	deadline := start.Add(timeout)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			res.Error = ctx.Err().Error()
			return res
		case <-time.After(5 * time.Second):
		}
		out, _ := command(ctx, "qm", "status", id)
		if !strings.Contains(string(out), "running") {
			res.Error = "the VM stopped by itself (crashed or shut down) " + time.Since(start).Round(time.Second).String() + " after starting"
			return res
		}
		if agent {
			if _, err := command(ctx, "qm", "agent", id, "ping"); err == nil {
				res.Booted, res.Seconds = true, int(time.Since(start).Seconds())
				if len(checks) > 0 {
					res.Checks = runChecks(ctx, id, checks, time.Now().Add(timeout))
				}
				res.Passed = true
				for _, c := range res.Checks {
					if !c.OK {
						res.Passed = false
						res.Error = "check failed: " + c.Check + " (" + c.Detail + ")"
						break
					}
				}
				return res
			}
		} else if time.Since(start) >= time.Minute {
			res.Running, res.Seconds = true, int(time.Since(start).Seconds())
			if len(checks) > 0 {
				res.Error = "the checks need the QEMU guest agent in the VM (agent: 1 in its configuration and qemu-guest-agent installed)"
			}
			return res
		}
	}
	res.Error = fmt.Sprintf("the QEMU guest agent did not answer within %s; the operating system may not have booted", timeout)
	return res
}

var agentOn = regexp.MustCompile(`(?m)^agent:\s*(1|enabled=1|.*,enabled=1)`)

func hasGuestAgent(conf string) bool {
	if i := strings.Index(conf, "\n["); i >= 0 {
		conf = conf[:i]
	}
	return agentOn.MatchString(conf)
}

// isolateConfig disconnects the network cards and drops autostart and the
// settings that reach outside the VM (actsOnHost: raw QEMU arguments can
// add network devices), for VMs that must not reach the network (boot
// tests). It returns the keys it left out (each once).
func isolateConfig(conf string) (string, []string) {
	var b strings.Builder
	var dropped []string
	seen := map[string]bool{}
	for _, l := range strings.SplitAfter(conf, "\n") {
		k, v, ok := configLine("qemu", l)
		switch {
		case ok && k == "onboot":
			continue
		case ok && actsOnHost("qemu", k, v):
			if !seen[k] {
				seen[k] = true
				dropped = append(dropped, k)
			}
			continue
		case ok && qemuNetRe.MatchString(k):
			if !strings.Contains(","+v+",", ",link_down=1,") {
				v += ",link_down=1"
			}
			l = k + ": " + v + "\n"
		}
		b.WriteString(l)
	}
	return b.String(), dropped
}
