package server

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"

	"github.com/max-zit/backupzit/internal/api"
)

// maxResourceBytes bounds a reported size (1 EiB): larger is not a disk.
const maxResourceBytes = 1 << 60

// cleanResources bounds and checks the disks, Proxmox VE storages and
// memory an agent reported (#163): the agent is not trusted. Nil if
// nothing usable is left.
func cleanResources(r *api.AgentResources) *api.AgentResources {
	if r == nil {
		return nil
	}
	out := &api.AgentResources{}
	seen := map[string]bool{}
	for _, d := range r.Disks {
		if len(out.Disks) >= api.MaxAgentDisks {
			break
		}
		d.Mount = strings.TrimSpace(clipName(d.Mount, 256))
		if d.Mount == "" || seen[d.Mount] || d.Total == 0 || d.Total > maxResourceBytes {
			continue
		}
		seen[d.Mount] = true
		d.Free = min(d.Free, d.Total)
		out.Disks = append(out.Disks, d)
	}
	seen = map[string]bool{}
	for _, st := range r.Storages {
		if len(out.Storages) >= api.MaxAgentStorages {
			break
		}
		if !pveStorageName.MatchString(st.Name) || !pveStorageType.MatchString(st.Type) || seen[st.Name] || st.Total == 0 || st.Total > maxResourceBytes {
			continue
		}
		seen[st.Name] = true
		st.Free = min(st.Free, st.Total)
		out.Storages = append(out.Storages, st)
	}
	if r.MemTotal > 0 && r.MemTotal <= maxResourceBytes {
		out.MemTotal, out.MemAvailable = r.MemTotal, min(r.MemAvailable, r.MemTotal)
	}
	if len(out.Disks) == 0 && len(out.Storages) == 0 && out.MemTotal == 0 {
		return nil
	}
	return out
}

// pveStorageName and pveStorageType are what Proxmox VE allows as a
// storage ID and type; a reported storage that differs is dropped.
var (
	pveStorageName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.-]{0,63}$`)
	pveStorageType = regexp.MustCompile(`^[a-z][a-z0-9]{0,31}$`)
)

// saveResources stores the disks and memory an agent reported.
func (s *Store) saveResources(ctx context.Context, id int64, r *api.AgentResources) error {
	r = cleanResources(r)
	if r == nil {
		return nil
	}
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(ctx, `UPDATE agents SET resources=$2, resources_at=now() WHERE id=$1`, id, b)
	return err
}

// decodeResources reads the stored resources (nil: none reported).
func decodeResources(b []byte) *api.AgentResources {
	if len(b) == 0 {
		return nil
	}
	var r api.AgentResources
	if json.Unmarshal(b, &r) != nil {
		return nil
	}
	return &r
}

// rowDisks is how many disks the Agents table shows in an agent's row;
// the agent's page shows all.
const rowDisks = 3

// RowDisks are the disks shown in the agent's row of the Agents table.
func (a Agent) RowDisks() []api.DiskSpace {
	if a.Resources == nil {
		return nil
	}
	return a.Resources.Disks[:min(len(a.Resources.Disks), rowDisks)]
}

// MoreDisks is how many disks the row leaves out.
func (a Agent) MoreDisks() int {
	if a.Resources == nil {
		return 0
	}
	return max(len(a.Resources.Disks)-rowDisks, 0)
}

// FreeSpace sums up the free space of the agent's disks for the agent
// choice of the restore forms ("C:\ 40.1 GiB, D:\ 1.2 TiB"; "" if not
// reported); at most four disks, the rest as "…".
func (a Agent) FreeSpace() string {
	if a.Resources == nil || len(a.Resources.Disks) == 0 {
		return ""
	}
	var parts []string
	for i, d := range a.Resources.Disks {
		if i == 4 {
			parts = append(parts, "…")
			break
		}
		parts = append(parts, d.Mount+" "+humanBytes(d.Free))
	}
	return strings.Join(parts, ", ")
}

// RowStorages are the Proxmox VE storages shown in the agent's row of the
// Agents table; the agent's page shows all.
func (a Agent) RowStorages() []api.StorageSpace {
	if a.Resources == nil {
		return nil
	}
	return a.Resources.Storages[:min(len(a.Resources.Storages), rowDisks)]
}

// MoreStorages is how many storages the row leaves out.
func (a Agent) MoreStorages() int {
	if a.Resources == nil {
		return 0
	}
	return max(len(a.Resources.Storages)-rowDisks, 0)
}

// StorageFree is the free space of a Proxmox VE storage of the agent's
// host for the restore forms ("" if not reported).
func (a Agent) StorageFree(name string) string {
	if a.Resources == nil {
		return ""
	}
	for _, st := range a.Resources.Storages {
		if st.Name == name {
			return humanBytes(st.Free)
		}
	}
	return ""
}
