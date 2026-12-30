package pve

import (
	"os"
	"slices"
	"strings"

	"github.com/max-zit/backupzit/internal/repo"
)

// hostRule decides which of a backup's settings that act on the host
// (actsOnHost) a restored guest gets.
type hostRule struct {
	keep bool     // all of them: the user ticked it
	now  []string // "key: value" of those the guest has on this node now
	why  string   // why the others are left out
}

func (h hostRule) keeps(k, v string) bool { return h.keep || slices.Contains(h.now, k+": "+v) }

// hostRuleFor makes the rule for restoring g on node. The name of the node in a
// backup alone proves nothing (another host can have it, and whoever can write
// to the storage can change it): on the backup's own node the guest keeps the
// settings it has there now, and no others unless the user keeps them.
func hostRuleFor(g *repo.Guest, node string, keepAll bool) hostRule {
	h := hostRule{keep: keepAll}
	switch {
	case keepAll:
	case g.Node == "":
		h.why = "the backup does not say on which node it was made"
	case g.Node != node:
		h.why = "the guest was backed up on another node"
	default:
		h.why = "the guest does not have them on this node now"
		b, err := os.ReadFile(guestConfigFile(node, g.Type, g.VMID))
		if err != nil {
			break // deleted
		}
		for _, line := range strings.Split(mainSection(string(b)), "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "#") {
				continue
			}
			if k, v, ok := configLine(g.Type, line); ok && (actsOnHost(g.Type, k, v) || hostPath(v)) {
				h.now = append(h.now, k+": "+v)
			}
		}
	}
	return h
}
