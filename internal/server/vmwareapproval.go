package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
)

// Whoever gets the password of an ESXi host or vCenter gets its VMs: adding
// a connection, giving it another proxy agent and accepting another
// certificate or SSH host key ask for a confirmation, and with four-eyes
// approval on wait for a second user (0.86).

// vmwareProxyRef names a proxy agent in a request.
type vmwareProxyRef struct {
	ID       int64  `json:"id"`
	Hostname string `json:"hostname"`
}

// vmwareRequest is the payload of the vmware.* requests: what the approver
// sees, and for a new connection its password, sealed with the secrets key.
type vmwareRequest struct {
	Address    string           `json:"address,omitempty"`
	Username   string           `json:"username,omitempty"`
	Method     string           `json:"method,omitempty"`
	ViaProxy   bool             `json:"via_proxy,omitempty"`
	Thumbprint string           `json:"thumbprint,omitempty"`
	Before     string           `json:"before,omitempty"` // the certificate until now
	SSHHostKey string           `json:"ssh_host_key,omitempty"`
	Proxies    []vmwareProxyRef `json:"proxies,omitempty"`
	// Had are the proxies at the time of the request (nil in requests of
	// consoles before 0.87): one removed meanwhile must not come back.
	Had    *[]int64 `json:"had,omitempty"`
	Sealed string   `json:"sealed,omitempty"`
}

// vmwareSecret is what Sealed holds: the request once more, so that nothing
// the approver saw can be exchanged, and the password.
type vmwareSecret struct {
	Name     string        `json:"name"`
	Request  vmwareRequest `json:"request"`
	Password string        `json:"password"`
}

// VMwareRequest is the payload of a vmware.* request for the page Approvals,
// without its password (nil for other requests).
func (a Approval) VMwareRequest() *vmwareRequest {
	switch a.Action {
	case "vmware.create", "vmware.proxy", "vmware.proxies", "vmware.certificate", "vmware.ssh_key":
	default:
		return nil
	}
	var p vmwareRequest
	if json.Unmarshal(a.Payload, &p) != nil {
		return nil
	}
	p.Sealed = ""
	return &p
}

// ProxyNames lists the agents of the request.
func (p vmwareRequest) ProxyNames() string {
	var out []string
	for _, x := range p.Proxies {
		out = append(out, fmt.Sprintf("%s (#%d)", x.Hostname, x.ID))
	}
	return strings.Join(out, ", ")
}

// auditText describes an approved request in the audit log.
func (p vmwareRequest) auditText(name string) string {
	out := name
	if p.Address != "" {
		out += " (" + p.Address + ")"
	}
	if p.Username != "" {
		out += ", user " + p.Username
	}
	if p.Thumbprint != "" {
		out += ", certificate " + p.Thumbprint
	}
	if p.Before != "" {
		out += " (was " + p.Before + ")"
	}
	if p.SSHHostKey != "" {
		out += ", SSH host key " + p.SSHHostKey
	}
	if len(p.Proxies) > 0 {
		out += " via " + p.ProxyNames()
	}
	if p.ViaProxy {
		out += ", connected through the proxy agent"
	}
	return out
}

// newVMwareNeedsApproval records the request to add h, whose fingerprints
// were confirmed, when four-eyes approval is on, and tells whether the
// handler stops.
func (s *Server) newVMwareNeedsApproval(w http.ResponseWriter, r *http.Request, h VMwareHost) bool {
	const back = "/agents#vmware"
	ctx := r.Context()
	if !s.store.fourEyes(ctx) {
		return false
	}
	var exists bool
	if err := s.store.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM vmware_hosts WHERE name=$1)`, h.Name).Scan(&exists); err != nil {
		s.serverError(w, err)
		return true
	}
	if exists {
		redirectErr(w, r, back, fmt.Errorf("a VMware host named %q already exists", h.Name))
		return true
	}
	p := vmwareRequest{Address: h.Address, Username: h.Username, Method: h.Method, ViaProxy: h.ViaProxy, Thumbprint: h.Thumbprint, SSHHostKey: h.SSHHostKey}
	if h.ProxyAgentID != nil {
		a, err := s.store.GetAgent(ctx, *h.ProxyAgentID)
		if err != nil {
			redirectErr(w, r, back, errors.New("unknown proxy agent"))
			return true
		}
		p.Proxies = []vmwareProxyRef{{a.ID, a.Hostname}}
	}
	sealed, err := s.store.sealPayload(vmwareSecret{Name: h.Name, Request: p, Password: h.Password})
	if err != nil {
		s.serverError(w, err)
		return true
	}
	p.Sealed = sealed.Sealed
	return s.needsApproval(w, r, back, "vmware.create", 0, h.Name, p)
}

// requestedProxies are the agents of a request, still the ones the approver
// saw.
func (s *Server) requestedProxies(ctx context.Context, p vmwareRequest) ([]Agent, error) {
	var out []Agent
	for _, x := range p.Proxies {
		a, err := s.store.GetAgent(ctx, x.ID)
		if err != nil || a.RemovedAt != nil {
			return nil, errors.New("the proxy agent was removed")
		}
		if a.Hostname != x.Hostname {
			return nil, fmt.Errorf("the agent %s is called %s now; request the change again", x.Hostname, a.Hostname)
		}
		out = append(out, a)
	}
	return out, nil
}

// executeVMwareApproval carries out an approved vmware.* request, with the
// checks of the change itself.
func (s *Server) executeVMwareApproval(ctx context.Context, a Approval) error {
	var p vmwareRequest
	if err := json.Unmarshal(a.Payload, &p); err != nil {
		return err
	}
	agents, err := s.requestedProxies(ctx, p)
	if err != nil {
		return err
	}
	if a.Action == "vmware.create" {
		var x vmwareSecret
		if err := s.store.openPayload(a.Payload, &x); err != nil {
			return err
		}
		// What is added is what the approver saw.
		p.Sealed = ""
		if x.Name != a.ObjectName || !sameJSON(x.Request, p) {
			return errors.New("the request does not match the VMware host it holds")
		}
		h := VMwareHost{Name: x.Name, Address: p.Address, Username: p.Username, Password: x.Password, Method: p.Method, ViaProxy: p.ViaProxy, Thumbprint: p.Thumbprint, SSHHostKey: p.SSHHostKey}
		if len(agents) > 0 {
			if err := userModeJobErr(agents[0], JobVM); err != nil {
				return err
			}
			h.ProxyAgentID = &agents[0].ID
		}
		if h.ViaProxy {
			_, _, err = s.storeVMwareViaProxy(ctx, h)
		} else {
			_, _, _, err = s.storeVMwareDirect(ctx, h)
		}
		return err
	}
	h, err := s.store.GetVMwareHost(ctx, a.ObjectID)
	if err != nil {
		return errors.New("unknown VMware host")
	}
	if p.Had != nil && !sameIDs(*p.Had, proxyIDs(h)) {
		return errVMwareChanged
	}
	switch a.Action {
	case "vmware.proxy":
		if len(agents) != 1 {
			return errors.New("unknown agent")
		}
		if err := s.checkVMwareProxy(ctx, agents[0]); err != nil {
			return err
		}
		// The host's row shows when its VM list cannot be read through it.
		_, err := s.changeVMwareProxy(ctx, h, agents[0].ID)
		return err
	case "vmware.proxies":
		ids := make([]int64, 0, len(agents))
		for _, x := range agents {
			if h.ProxyAgentID == nil || *h.ProxyAgentID != x.ID {
				ids = append(ids, x.ID)
			}
		}
		if _, err := s.checkVMwareProxies(ctx, h, ids); err != nil {
			return err
		}
		return s.store.setVMwareExtraProxies(ctx, h.ID, ids)
	case "vmware.certificate":
		if h.Thumbprint != p.Before {
			return errVMwareChanged
		}
		return s.acceptVMwareCertificate(ctx, h, p.Thumbprint)
	case "vmware.ssh_key":
		return s.acceptVMwareSSHKey(ctx, h, p.SSHHostKey)
	}
	return fmt.Errorf("unknown action %q", a.Action)
}

// proxyIDs are the agents that work for a connection now.
func proxyIDs(h VMwareHost) []int64 {
	ids := []int64{}
	if h.ProxyAgentID != nil {
		ids = append(ids, *h.ProxyAgentID)
	}
	return append(ids, h.ExtraProxies...)
}

// proxiesNow is proxyIDs for vmwareRequest.Had.
func proxiesNow(h VMwareHost) *[]int64 { ids := proxyIDs(h); return &ids }

func sameIDs(a, b []int64) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

// errProxyOffline refuses a proxy that would never run the backups.
var errProxyOffline = errors.New("Choose an installed agent that is online as the proxy agent.")

// checkVMwareProxy tells whether a can be the proxy of a connection. A
// recovery or removed agent never runs the backups; with four-eyes approval
// an offline one is refused too: a proxy switch must not stop the VMware
// backups quietly (0.72 review R2-2).
func (s *Server) checkVMwareProxy(ctx context.Context, a Agent) error {
	if a.Recovery || a.RemovedAt != nil || (!a.Online() && s.store.fourEyes(ctx)) {
		return errProxyOffline
	}
	return userModeJobErr(a, JobVM)
}

// changeVMwareProxy gives the connection another proxy. probeErr: the VM
// list cannot be read through it.
func (s *Server) changeVMwareProxy(ctx context.Context, h VMwareHost, agentID int64) (probeErr, err error) {
	if err := s.store.UpdateVMwareProxy(ctx, h.ID, agentID); err != nil {
		return nil, err
	}
	if h.ViaProxy {
		h.ProxyAgentID = &agentID
		if _, err := s.store.queueVMwareProbe(ctx, h, "manual"); err != nil && !errors.Is(err, errProbeQueued) {
			return err, nil
		}
	}
	return nil, nil
}

// checkVMwareProxies tells whether the agents ids can be the further proxies
// of h, and names them.
func (s *Server) checkVMwareProxies(ctx context.Context, h VMwareHost, ids []int64) (refs []vmwareProxyRef, err error) {
	if !h.IsVCenter() {
		return nil, errors.New("further proxies need a vCenter Server connection")
	}
	for _, id := range ids {
		a, err := s.store.GetAgent(ctx, id)
		if err != nil || a.RemovedAt != nil {
			return nil, errors.New("unknown agent")
		}
		// As for the connection's own proxy: one that is offline would keep
		// its part of every backup waiting, and with it the whole job.
		if !a.Online() && !slices.Contains(h.ExtraProxies, id) && s.store.fourEyes(ctx) {
			return nil, errProxyOffline
		}
		if err := userModeJobErr(a, JobVM); err != nil {
			return nil, err
		}
		if !proxyAgentOK(a) {
			return nil, fmt.Errorf("%s is not a Linux agent; a proxy for hot-add runs Linux in a VM of the vCenter", a.Hostname)
		}
		if agentOlder(a, minPartsVersion) {
			return nil, fmt.Errorf("the agent on %s (%s) cannot be a further proxy yet; update it to %s or newer", a.Hostname, a.Version, minPartsVersion)
		}
		refs = append(refs, vmwareProxyRef{a.ID, a.Hostname})
	}
	// With further proxies even the connection's own proxy runs parts: an
	// older one would refuse every backup of the connection.
	if len(ids) > 0 && h.ProxyAgentID != nil {
		if pa, err := s.store.GetAgent(ctx, *h.ProxyAgentID); err == nil && agentOlder(pa, minPartsVersion) {
			return nil, fmt.Errorf("update the connection's proxy agent %s (%s) to %s or newer first", pa.Hostname, pa.Version, minPartsVersion)
		}
	}
	if len(ids) > maxExtraProxies {
		return nil, fmt.Errorf("at most %d further proxies", maxExtraProxies)
	}
	return refs, nil
}

// acceptVMwareCertificate pins the new certificate fp of h and checks the
// host with it.
func (s *Server) acceptVMwareCertificate(ctx context.Context, h VMwareHost, fp string) error {
	h.Thumbprint = fp
	if h.ViaProxy {
		// The proxy saw this fingerprint; its next check uses it (#51).
		if err := s.store.UpdateVMwareThumbprint(ctx, h.ID, fp); err != nil {
			return err
		}
		_, _ = s.store.db.Exec(ctx, `UPDATE vmware_hosts SET last_error='' WHERE id=$1`, h.ID)
		_, _ = s.store.queueVMwareProbe(ctx, h, "manual")
		return nil
	}
	if err := s.store.RefreshVMwareHost(ctx, h); err != nil {
		return fmt.Errorf("%s: %w", h.Name, err)
	}
	return s.store.UpdateVMwareThumbprint(ctx, h.ID, fp)
}

// newVMwareRepoDir is the repository folder of a new connection.
func newVMwareRepoDir(name string) string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return agentRepoDir("esxi-"+name, hex.EncodeToString(b))
}

// storeVMwareViaProxy stores a host reached through its proxy agent and
// queues the first check there.
func (s *Server) storeVMwareViaProxy(ctx context.Context, h VMwareHost) (VMwareHost, int64, error) {
	if _, err := s.store.probeAgent(ctx, h); err != nil {
		return h, 0, err
	}
	h.ViaProxy, h.RepoDir = true, newVMwareRepoDir(h.Name)
	id, err := s.store.CreateVMwareHost(ctx, h)
	if err != nil {
		return h, 0, err
	}
	h.ID = id
	runID, err := s.store.queueVMwareProbe(ctx, h, "manual")
	return h, runID, err
}
