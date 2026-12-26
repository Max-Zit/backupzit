package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/hyperv"
	"github.com/max-zit/backupzit/internal/pve"
)

// hypervisorTimeout bounds one look at the hypervisor. It runs beside the
// polls, so a slow host may take its time (#197: 55 VMs needed more than
// the minute it had before).
const hypervisorTimeout = 10 * time.Minute

// hypervisorScan is the state of the hypervisor inventory: it is read in
// the background and sent with the next poll after it is ready.
type hypervisorScan struct {
	running bool
	again   bool // asked for while running: what is read now may be old already
	ready   bool // not received by the console yet
	gen     int  // counts the results, so a poll only clears the one it sent
	result  json.RawMessage
	err     string
	// asked: the scan for the inventory that is due now was started, at
	// startedAt. It stays due until a poll succeeds, and a failing one must
	// not start the scan again and again (#205).
	asked     bool
	startedAt time.Time
}

// readHypervisor reads the guest list when the agent runs on a Proxmox VE
// node or a Hyper-V host, nil otherwise. A variable for tests.
var readHypervisor = func(ctx context.Context) (json.RawMessage, error) {
	var inv *pve.Inventory
	var err error
	switch {
	case pve.Available():
		inv, err = pve.GetInventory(ctx)
	case hyperv.Available():
		inv, err = hyperv.GetInventory(ctx)
	default:
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return json.Marshal(inv)
}

// inventoryChanged makes the inventory due at the next idle poll: what was read
// before is old.
func (a *Agent) inventoryChanged() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.inventoryAt, a.hv.asked = time.Time{}, false
}

// scanWanted reports whether a due inventory needs a new scan, and notes that
// it is started. While no poll gets through, that is once per interval.
func (a *Agent) scanWanted(every time.Duration) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.hv.asked && time.Since(a.hv.startedAt) < every {
		return false
	}
	a.hv.asked, a.hv.startedAt = true, time.Now()
	return true
}

// scanHypervisor starts reading the hypervisor inventory, one at a time. The
// polls go on meanwhile: a slow list must not make the agent look offline.
func (a *Agent) scanHypervisor(ctx context.Context) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.hv.running {
		a.hv.again = true
		return
	}
	a.hv.running = true
	go func() {
		for a.scanHypervisorOnce(ctx) {
		}
	}()
}

// scanHypervisorOnce reads the inventory once and reports whether it was
// asked for again meanwhile.
func (a *Agent) scanHypervisorOnce(ctx context.Context) bool {
	cctx, cancel := context.WithTimeout(ctx, hypervisorTimeout)
	b, err := readHypervisor(cctx)
	timedOut := errors.Is(cctx.Err(), context.DeadlineExceeded)
	cancel()
	a.mu.Lock()
	defer a.mu.Unlock()
	if ctx.Err() != nil { // the agent stops
		a.hv.running = false
		return false
	}
	text := ""
	if err != nil {
		if timedOut {
			err = fmt.Errorf("not finished after %d minutes: %w", int(hypervisorTimeout.Minutes()), err)
		}
		a.log.Warn("hypervisor inventory", "err", err)
		text = clipText(err.Error(), api.MaxHypervisorError)
	}
	a.hv.result, a.hv.err, a.hv.ready = b, text, true
	a.hv.gen++
	again := a.hv.again
	a.hv.again, a.hv.running = false, again
	a.pollSoon()
	return again
}

// addHypervisor puts a finished inventory into the poll; the returned
// function is called when the console has received it.
func (a *Agent) addHypervisor(req *api.PollRequest) (sent func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.hv.ready {
		return func() {}
	}
	text, gen := a.hv.err, a.hv.gen
	req.Hypervisor, req.HypervisorError = a.hv.result, &text
	return func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.hv.gen == gen {
			a.hv.ready, a.hv.result = false, nil
		}
	}
}

// clipText makes s one line of at most n bytes of valid UTF-8.
func clipText(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > n {
		s = s[:n]
	}
	return strings.ToValidUTF8(s, "")
}
