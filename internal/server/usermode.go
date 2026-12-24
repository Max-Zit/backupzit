package server

import (
	"context"
	"fmt"
	"net/http"

	"github.com/max-zit/backupzit/internal/api"
)

// User mode (#161): a Linux agent run by an ordinary user, without root,
// reports it with every poll (Agent.UserMode). It runs files, Microsoft 365
// and copy jobs, restores files as its user and does the storage work
// (api.UserModeKind). The console refuses to create jobs or queue runs for
// it that need root, also through job groups and the REST API, hands such
// runs out to it as failed should one have been queued before (an older
// agent that became one, a run queued before the agent's report), and
// offers no automatic update: dpkg and rpm need root. The agent refuses
// them as well.

// userModeJob reports whether an agent in user mode can run jobs of kind:
// files, Microsoft 365 and Google Workspace (over HTTPS) and copies. NAS shares
// are mounted, databases are read as root or postgres, disk images, Linux
// systems and VMs need the devices or the hypervisor: all root.
func userModeJob(kind string) bool {
	switch kind {
	case JobFiles, JobM365, JobGWS, JobCopy:
		return true
	}
	return false
}

// userModeJobErr says why agent a cannot run jobs of kind (nil when it can).
func userModeJobErr(a Agent, kind string) error {
	if !a.UserMode || userModeJob(kind) {
		return nil
	}
	// An API error too: the REST API answers 409 with the reason.
	return apiErr(http.StatusConflict, "%s runs the agent without root (user mode): it runs files, Microsoft 365, Google Workspace and copy jobs only; for %s jobs install the agent package as root", a.Name(), jobKindTitle(kind))
}

// userModeRunErr says why a run cannot go to agent a (nil when it can).
func userModeRunErr(a Agent, kind string) error {
	if !a.UserMode || api.UserModeKind(kind) {
		return nil
	}
	if kind == api.KindAgentUpdate {
		return fmt.Errorf("%s runs the agent without root (user mode): update it by hand (Documentation → Agents → Linux agent without root)", a.Name())
	}
	return fmt.Errorf("%s runs the agent without root (user mode) and cannot run this (%s): choose an agent installed as root", a.Name(), kindTitleEN(kind))
}

// refuseUserMode is userModeRunErr for the agent with this ID; an unknown
// agent is left to the caller's own check.
func (s *Store) refuseUserMode(ctx context.Context, agentID int64, kind string) error {
	a, err := s.GetAgent(ctx, agentID)
	if err != nil {
		return nil
	}
	return userModeRunErr(a, kind)
}

// userModeDispatchErr is checked before a queued run goes to agent a: a run
// it cannot do (queued before it reported user mode) fails with the reason
// instead, and so does one that would mount a network share (a restore of
// a NAS shares backup to its original place).
func userModeDispatchErr(a Agent, run *Run, ar *api.Run) error {
	if err := userModeRunErr(a, run.Kind); err != nil {
		return err
	}
	if a.UserMode && ar != nil && ar.NAS != nil {
		return fmt.Errorf("%s runs the agent without root (user mode) and cannot connect network shares: restore into a folder, or choose an agent installed as root", a.Name())
	}
	return nil
}

// userModeGroupIssue is why the group page lists an agent in user mode
// without a member job (translated there).
const userModeGroupIssue = "this kind of job needs root, and the agent runs without it (user mode)"
