package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/imaging"
	"github.com/max-zit/backupzit/internal/repo"
)

// The disk of an image job for one disk (#113). Windows disk numbers change
// after a reboot or when disks are added or removed, so a job names its disk
// by serial number or partition table ID (imaging.JobDisk). The console
// looks the disk up in the agent's disk list before each run and sends its
// current number; agents 0.66 and newer look it up again themselves and
// refuse to back up another disk.

// minJobDiskVersion is the first agent that looks the disk of an image job
// up by its key.
const minJobDiskVersion = "0.66.0"

// jobDiskOfAgent returns the key of disk number disk (with the partition
// numbers parts, nil: whole disk) in the agent's disk list.
func (s *Store) jobDiskOfAgent(ctx context.Context, agentID int64, disk int, parts []int) (*imaging.JobDisk, error) {
	a, err := s.GetAgent(ctx, agentID)
	if err != nil {
		return nil, errors.New("unknown agent")
	}
	for _, d := range a.Disks() {
		if d.Number == disk {
			k, err := imaging.JobDiskOf(d, parts)
			if err != nil {
				return nil, err
			}
			return &k, nil
		}
	}
	return nil, fmt.Errorf("disk %d is not in the disk list of %s; reload the page and choose the disk again", disk, a.Hostname)
}

// errDisksDiffer: the backups of a job from before 0.66 show more than one
// disk, so its disk is not known (#113).
type errDisksDiffer struct{ disks []string }

func (e errDisksDiffer) Error() string {
	return fmt.Sprintf("the backups of this job show different disks (%s), so it is not clear which disk it should back up and nothing was backed up; choose its disk on the job's Edit page", strings.Join(e.disks, "; "))
}

// imageDiskFromHistory returns the disk a job from before 0.66 has backed
// up, from the disk layouts its successful runs recorded, never from the
// disk that has the job's number now: on a Hyper-V cluster node another
// disk may have it (#113). It returns nil when the job has no such run yet,
// and errDisksDiffer when its runs show more than one disk.
func (s *Store) imageDiskFromHistory(ctx context.Context, j Job) (*imaging.JobDisk, error) {
	rows, err := s.db.Query(ctx, `SELECT details FROM runs
		WHERE job_id=$1 AND kind='image-backup' AND status IN ('success','warning') AND details IS NOT NULL
		ORDER BY id DESC LIMIT 200`, j.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var found []imaging.JobDisk
	var names []string
	var latest *repo.DiskImage
	for rows.Next() {
		var details json.RawMessage
		if err := rows.Scan(&details); err != nil {
			return nil, err
		}
		if strings.HasPrefix(strings.TrimSpace(string(details)), "[") {
			continue // an All disks run (the job was changed since)
		}
		var img repo.DiskImage
		if json.Unmarshal(details, &img) != nil || img.Size == 0 {
			continue
		}
		k, err := imaging.JobDiskOfImage(img, nil)
		if err != nil {
			continue
		}
		if latest == nil {
			latest = &img
		}
		// Backups of agents 0.66 and newer record the serial number,
		// older ones do not: the same disk without it is no other disk.
		if slices.ContainsFunc(found, func(f imaging.JobDisk) bool { return sameDiskLoose(f, k) }) {
			continue
		}
		found = append(found, k)
		names = append(names, fmt.Sprintf("disk %d, %s", img.Number, k))
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	switch len(found) {
	case 0:
		return nil, nil
	case 1:
	default:
		return nil, errDisksDiffer{names}
	}
	k, err := imaging.JobDiskOfImage(*latest, j.ImagePartitions)
	if err != nil {
		return nil, fmt.Errorf("the partitions of this job are not all on the disk its backups show (%v); choose its disk on the job's Edit page", err)
	}
	return &k, nil
}

// sameDiskLoose reports whether a and b name the same disk, where one of
// them may lack the serial number.
func sameDiskLoose(a, b imaging.JobDisk) bool {
	if a.Serial == "" || b.Serial == "" {
		a.Serial, b.Serial = "", ""
	}
	return a.SameDisk(b)
}

// SetJobImageDisk sets the disk of an image job for one disk: its key and
// the numbers it has now.
func (s *Store) SetJobImageDisk(ctx context.Context, jobID int64, disk int, parts []int, k *imaging.JobDisk) error {
	b, err := json.Marshal(k)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(ctx, `UPDATE jobs SET image_disk=$2, image_partitions=$3,
		options=jsonb_set(coalesce(options, '{}'::jsonb), '{image_disk_key}', $4::jsonb) WHERE id=$1 AND image_disk <> $5`,
		jobID, disk, parts, string(b), imaging.AllDisks)
	return err
}

// addImageDiskKey looks the disk of a one-disk image run up by the job's
// key and sends its current number (and the key to agents that check it
// themselves). A job from before 0.66 gets its key here first.
func (s *Server) addImageDiskKey(ctx context.Context, run *Run, ar *api.Run) error {
	if run.JobID == nil {
		return nil
	}
	j, err := s.store.GetJob(ctx, *run.JobID)
	if errors.Is(err, ErrNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	if j.Kind != JobImage || j.ImageDisk == nil || *j.ImageDisk == imaging.AllDisks {
		return nil
	}
	a, err := s.store.GetAgent(ctx, run.AgentID)
	if err != nil {
		return err
	}
	k := j.Options.ImageDiskKey
	if k == nil {
		if k, err = s.store.imageDiskFromHistory(ctx, j); err != nil {
			return err
		}
		how := "the disk its backups show"
		if k == nil {
			// No backup yet: the disk chosen when the job was created,
			// which has its number in the agent's disk list.
			if k, err = s.store.jobDiskOfAgent(ctx, j.AgentID, *j.ImageDisk, j.ImagePartitions); err != nil {
				return fmt.Errorf("the disk of this job cannot be told apart from other disks: %v", err)
			}
			how = "the disk with its number"
		}
		if err := s.store.SetJobImageDisk(ctx, j.ID, *j.ImageDisk, j.ImagePartitions, k); err != nil {
			return err
		}
		_, _ = s.store.AppendAudit(ctx, "", "job.disk", fmt.Sprintf("#%d %s: disk named by %s from now on (%s)", j.ID, j.Name, how, k), "")
	}
	d, parts, rerr := k.Resolve(a.Disks())
	old := agentOlder(a, minJobDiskVersion)
	switch {
	case rerr == nil:
		ar.ImageDisk, ar.ImagePartitions = d.Number, parts
		if d.Number != *j.ImageDisk || !slices.Equal(parts, j.ImagePartitions) {
			_ = s.store.SetJobImageDisk(ctx, j.ID, d.Number, parts, k)
		}
	case old:
		// An older agent would back up whatever disk has the number.
		return fmt.Errorf("%v (the agent on %s is %s; agents %s and newer look the disk up themselves, update it on the Agents page)", rerr, a.Hostname, a.Version, minJobDiskVersion)
	}
	// The disk list is up to 15 minutes old: the agent looks again.
	if !old {
		ar.ImageDiskKey = apiJobDisk(k)
	}
	return nil
}

// apiJobDisk converts a job's disk key for the agent.
func apiJobDisk(k *imaging.JobDisk) *api.JobDisk {
	out := &api.JobDisk{Model: k.Model, Serial: k.Serial, Size: k.Size, GPTDiskID: k.GPTDiskID, MBRSignature: k.MBRSignature}
	for _, p := range k.Partitions {
		out.Partitions = append(out.Partitions, api.JobPartition(p))
	}
	return out
}

// jobDiskView is the disk of an image job for one disk on the job pages.
type jobDiskView struct {
	Key *imaging.JobDisk
	// Number is the disk's number in the agent's disk list now, -1 when
	// it is not in the list.
	Number int
	// Problem says why the job does not know its disk, or why the disk
	// cannot be found (English, translated on the page).
	Problem string
}

// jobDiskOf describes the disk of j for the job pages; nil for other jobs.
func (s *Server) jobDiskOf(ctx context.Context, j Job) *jobDiskView {
	if j.Kind != JobImage || j.ImageDisk == nil || *j.ImageDisk == imaging.AllDisks {
		return nil
	}
	v := &jobDiskView{Key: j.Options.ImageDiskKey, Number: -1}
	if v.Key == nil {
		k, err := s.store.imageDiskFromHistory(ctx, j)
		if err != nil {
			v.Problem = err.Error()
			return v
		}
		if k == nil {
			return v // named at its first run
		}
		v.Key = k
	}
	a, err := s.store.GetAgent(ctx, j.AgentID)
	if err != nil {
		return v
	}
	if d, _, err := v.Key.Resolve(a.Disks()); err == nil {
		v.Number = d.Number
	} else if len(a.Disks()) > 0 {
		v.Problem = err.Error()
	}
	return v
}

// diskChoice is a disk of the agent offered on the edit page of an image
// job for one disk (#113).
type diskChoice struct {
	Number int
	Key    imaging.JobDisk
	System bool
	Bus    string
	Parts  []partChoice
}

type partChoice struct {
	Number  int
	Text    string
	Checked bool
}

// diskChoices lists the disks of the agent that an image job can back up,
// with the partitions of the job's disk ticked as the job has them.
func diskChoices(a Agent, current *jobDiskView) []diskChoice {
	var out []diskChoice
	for _, d := range a.Disks() {
		k, err := imaging.JobDiskOf(d, nil)
		if err != nil || d.Style == imaging.StyleRaw || len(d.Partitions) == 0 {
			continue
		}
		var sel []int
		if current != nil && current.Key != nil && current.Number == d.Number {
			if _, parts, err := current.Key.Resolve([]imaging.Disk{d}); err == nil {
				sel = parts
			}
		}
		c := diskChoice{Number: d.Number, Key: k, System: d.System, Bus: d.Bus}
		for _, p := range d.Partitions {
			text := fmt.Sprintf("%d: %s", p.Number, p.Kind())
			if len(p.MountPoints) > 0 {
				text += " " + strings.Join(p.MountPoints, " ")
			}
			if p.FileSystem != "" {
				text += " " + p.FileSystem
			}
			if p.Label != "" {
				text += " “" + p.Label + "”"
			}
			text += ", " + humanBytes(p.Length)
			c.Parts = append(c.Parts, partChoice{Number: p.Number, Text: text, Checked: sel == nil || slices.Contains(sel, p.Number)})
		}
		out = append(out, c)
	}
	return out
}
