package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

// A Hyper-V cluster job hands every node the cluster's repository and its
// storage access. An agent's claim to be a node is therefore not enough
// (0.71 X1): it joins the cluster's jobs once a trusted node of the
// cluster lists it among the cluster's nodes, or a user confirms it. The
// nodes that reported the cluster before 0.71 were trusted by the update.

// HVClusterTrusted reports whether the agent is a trusted node of the
// Hyper-V cluster it reports.
func (a Agent) HVClusterTrusted() bool {
	c := a.HVCluster()
	return c != "" && strings.EqualFold(a.HVClusterOK, c)
}

// HVClusterWaits reports whether the agent reports a Hyper-V cluster it is
// not trusted for yet.
func (a Agent) HVClusterWaits() bool {
	return a.HVCluster() != "" && !a.HVClusterTrusted() && !a.Recovery && a.RemovedAt == nil
}

// hvNodeName is the short lower-case name of a cluster node.
func hvNodeName(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), ".")
	return strings.ToLower(s)
}

// clusterVouch returns the trusted node of a's cluster that lists a's node
// among the cluster's nodes, nil when none does or when a trusted agent is
// that node already (a second agent claiming its name). The node name is
// the agent's own claim, so a listed name is not enough by itself (0.78
// F1): the agent must have enrolled under that host name, and no other
// agent, trusted or waiting, may claim the same node. Otherwise a user
// confirms it.
func clusterVouch(a Agent, agents []Agent) *Agent {
	if !a.HVClusterWaits() {
		return nil
	}
	node := hvNodeName(a.PVE().Node)
	if node == "" || hvNodeName(a.EnrollHostname) != node {
		return nil
	}
	var by *Agent
	for i, b := range agents {
		if b.ID == a.ID || b.Recovery || b.RemovedAt != nil {
			continue
		}
		inv := b.PVE()
		if b.HVCluster() != "" && hvNodeName(inv.Node) == node {
			return nil // another agent claims this node
		}
		if !b.HVClusterTrusted() || !strings.EqualFold(b.HVCluster(), a.HVCluster()) {
			continue
		}
		if by == nil && slices.ContainsFunc(inv.ClusterNodes, func(n string) bool { return hvNodeName(n) == node }) {
			by = &agents[i]
		}
	}
	return by
}

// setHVClusterOK trusts the agent as a node of the cluster.
func (s *Store) setHVClusterOK(ctx context.Context, id int64, cluster string) error {
	_, err := s.db.Exec(ctx, `UPDATE agents SET hv_cluster_ok=$2 WHERE id=$1`, id, cluster)
	return err
}

// trustClusterNodes trusts the agents a trusted node of their cluster
// lists; it returns what it did, for the audit log.
func (s *Store) trustClusterNodes(ctx context.Context) ([]string, error) {
	agents, err := s.ListAgents(ctx)
	if err != nil {
		return nil, err
	}
	var done []string
	for changed := true; changed; {
		changed = false
		for i, a := range agents {
			by := clusterVouch(a, agents)
			if by == nil {
				continue
			}
			c := a.HVCluster()
			if err := s.setHVClusterOK(ctx, a.ID, c); err != nil {
				return done, err
			}
			agents[i].HVClusterOK = c
			changed = true
			done = append(done, fmt.Sprintf("%s (agent %d) joined the Hyper-V cluster %s: the trusted node %s lists it", a.Hostname, a.ID, c, by.Hostname))
		}
	}
	return done, nil
}

// clusterWaitAttention lists the agents that report a Hyper-V cluster with
// a cluster job but are not trusted as its nodes yet.
func (s *Server) clusterWaitAttention(ctx context.Context, l *language, agents []Agent) []Attention {
	groups, err := s.store.ListJobGroups(ctx)
	if err != nil {
		return nil
	}
	var out []Attention
	for _, a := range agents {
		if !a.HVClusterWaits() {
			continue
		}
		if !slices.ContainsFunc(groups, func(g JobGroup) bool {
			return g.Scope == GroupHVCluster && strings.EqualFold(g.Options.HVCluster, a.HVCluster())
		}) {
			continue
		}
		out = append(out, Attention{"warning", a.Name(),
			l.T("reports itself as a node of the Hyper-V cluster %s; the cluster's jobs wait until a trusted node lists it or you confirm it", a.HVCluster()),
			fmt.Sprintf("/agents/%d", a.ID), fmt.Sprintf("/agents/%d/hvcluster-ok", a.ID),
			"Confirm as cluster node", "The agent then gets the cluster's jobs, with the storage access of the cluster's repository", "agents", ""})
	}
	return out
}

// handleAgentHVClusterOK serves POST /agents/{id}/hvcluster-ok: a user
// confirms that the agent is a node of the cluster it reports.
func (s *Server) handleAgentHVClusterOK(w http.ResponseWriter, r *http.Request, _ string) {
	id, _ := pathID(r)
	back := "/"
	if g, err := strconv.ParseInt(r.FormValue("group"), 10, 64); err == nil && g > 0 {
		back = fmt.Sprintf("/job-groups/%d", g)
	}
	a, err := s.store.GetAgent(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	l := requestLanguage(r)
	c := a.HVCluster()
	if c == "" || a.Recovery {
		redirectErr(w, r, back, errors.New(l.T("This agent reports no Hyper-V cluster.")))
		return
	}
	if err := s.store.setHVClusterOK(r.Context(), a.ID, c); err != nil {
		redirectErr(w, r, back, err)
		return
	}
	s.audit(r, "agent.hvcluster", "%s (agent %d) confirmed as a node of the Hyper-V cluster %s", a.Hostname, a.ID, c)
	if err := s.store.syncGroups(r.Context()); err != nil {
		s.log.Error("group jobs", "err", err)
	}
	redirectMsg(w, r, back, l.T("%s is a node of the Hyper-V cluster %s now; the cluster's jobs include it within a minute.", a.Name(), c))
}
