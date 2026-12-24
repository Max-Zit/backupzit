package server

import (
	"context"
	"errors"
	"net/url"
	"path"
	"slices"
	"strings"

	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/m365"
	"github.com/max-zit/backupzit/internal/repo"
)

// What a backup or a copy holds is kept with its run (source_kind and
// source_ref, 0.81): the job may be deleted, or back up another share or
// tenant by the time somebody restores.

// minSourceCheckVersion is the first agent version that checks by itself
// that a restore to the original location reaches the share, and that a
// copy of unknown content holds files.
const minSourceCheckVersion = "0.81.0"

// sourceJob is the job whose data run holds: its own, for a copy the
// source job.
func (s *Store) sourceJob(ctx context.Context, run Run) (Job, bool) {
	if run.JobID == nil {
		return Job{}, false
	}
	j, err := s.GetJob(ctx, *run.JobID)
	if err == nil && j.Kind == JobCopy {
		if j.SourceJobID == nil {
			return Job{}, false
		}
		j, err = s.GetJob(ctx, *j.SourceJobID)
	}
	return j, err == nil
}

// sourceKind is the kind of the job whose data run holds, "" when it is not
// known (a copy made before 0.81 whose job is gone).
func (s *Store) sourceKind(ctx context.Context, run Run) string {
	if run.SourceKind != "" {
		return run.SourceKind
	}
	if j, ok := s.sourceJob(ctx, run); ok {
		return j.Kind
	}
	return reportedKind(run)
}

// reportedKind is what the agent's report tells about a run whose jobs are
// gone. Copies of file and image backups report nothing.
func reportedKind(run Run) string {
	switch {
	case vmDetails(run) != nil:
		return JobVM
	case sysDetails(run) != nil:
		return JobSystem
	}
	return ""
}

// copyUnclear reports whether nobody knows what a copy holds any more. It
// is restored as files by an agent that looks into the backup first.
func (s *Store) copyUnclear(ctx context.Context, run Run) bool {
	return run.Kind == api.KindCopy && s.sourceKind(ctx, run) == ""
}

// sourceRef is what a new run of job j backs up besides its paths: the
// share of a NAS job, the tenant of a Microsoft 365 job.
func (j Job) sourceRef() string {
	switch j.Kind {
	case JobNAS:
		return j.Options.NASURL
	case JobM365:
		return j.Options.M365Tenant
	}
	return ""
}

// copySourceRef is the sourceRef of the backups a copy of src takes: that
// of its newest one ("" when not known).
func (s *Store) copySourceRef(ctx context.Context, src Job) string {
	if src.Kind != JobNAS {
		return src.sourceRef()
	}
	var ref string
	_ = s.db.QueryRow(ctx, `SELECT source_ref FROM runs WHERE job_id=$1 AND kind='backup' AND snapshot_id<>'' ORDER BY id DESC LIMIT 1`, src.ID).Scan(&ref)
	return ref
}

// setSourceRef records what a run backs up when it is handed to the agent:
// the job may have changed since it was queued.
func (s *Store) setSourceRef(ctx context.Context, run *Run, ref string) error {
	if run.SourceRef == ref {
		return nil
	}
	_, err := s.db.Exec(ctx, `UPDATE runs SET source_ref=$2 WHERE id=$1`, run.ID, ref)
	run.SourceRef = ref
	return err
}

// importedSource is the source_kind and source_ref of a backup found on
// storage.
func importedSource(sn *repo.Snapshot) (kind, ref string) {
	if sn.SQL != nil || sn.System != nil || len(sn.Guests) > 0 || len(sn.Images) > 0 {
		return "", "" // the kind of the run tells
	}
	if t, ok := strings.CutPrefix(sn.Hostname, "m365-"); ok && (guidRE.MatchString(t) || domainRE.MatchString(t)) && slices.Contains(sn.Tags, m365.Tag) {
		return JobM365, strings.ToLower(t)
	}
	for _, p := range sn.Paths {
		if strings.HasPrefix(p, api.NASMountDir+"/") || strings.HasPrefix(p, `\\`) {
			return JobNAS, ""
		}
	}
	return JobFiles, ""
}

// Why a backup of a network share is not restored to its original location.
// Without the share connected the agent would write below its mount folder,
// that is onto its own disk, and report success (C1).
var (
	errNASJobGone    = errors.New("this backup is of a network share, and the job with the share's address and password is gone. Restore it into a folder")
	errNASOtherShare = errors.New("this backup is of another network share than the one its job backs up now. Restore it into a folder")
	errNASOtherOS    = errors.New("this backup of a network share was made by an agent on another operating system, which connects shares in another place. Choose an agent on the same system (Windows or Linux) as the one that made it, or restore into a folder")
	errNASOldAgent   = errors.New("the console does not know from which network share this backup was made. Update the agent to 0.81.0 or newer, which checks it, or restore into a folder")
)

// sameShare reports whether two share addresses are connected in the same
// place: folders below an SMB share do not matter, the share is connected.
func sameShare(a, b string) bool {
	key := func(raw string) string {
		u, err := url.Parse(raw)
		if err != nil {
			return raw
		}
		p := strings.Trim(u.Path, "/")
		if u.Scheme == "smb" {
			p, _, _ = strings.Cut(p, "/")
		}
		return u.Scheme + "://" + u.Host + "/" + p
	}
	return key(a) == key(b)
}

// originalShare is the NAS job that connects the share for a restore of run
// to its original location; nil without an error when run is not of a share.
func (s *Store) originalShare(ctx context.Context, run Run) (*Job, error) {
	if s.sourceKind(ctx, run) != JobNAS {
		return nil, nil
	}
	j, ok := s.sourceJob(ctx, run)
	if !ok || j.Kind != JobNAS {
		return nil, errNASJobGone
	}
	if run.SourceRef != "" && !sameShare(run.SourceRef, j.Options.NASURL) {
		return nil, errNASOtherShare
	}
	return &j, nil
}

// checkOriginal refuses a restore of backup b to its original location by
// agent a when the files would not get there.
func (s *Store) checkOriginal(ctx context.Context, b Run, a Agent) error {
	if s.copyUnclear(ctx, b) {
		return nil // only agents that check it get here (QueueRestore)
	}
	j, err := s.originalShare(ctx, b)
	if j == nil || err != nil {
		return err
	}
	by := b.AgentID
	if b.Kind == api.KindCopy {
		by = j.AgentID
	}
	if made, err := s.agentAny(ctx, by); err == nil && windowsOS(made.OS) != windowsOS(a.OS) {
		return errNASOtherOS
	}
	if b.SourceRef == "" && agentOlder(a, minSourceCheckVersion) {
		return errNASOldAgent
	}
	return nil
}

// originalNote is why the pages do not offer the original location for a
// backup ("" when they do).
func (s *Store) originalNote(ctx context.Context, run Run) string {
	if _, err := s.originalShare(ctx, run); err != nil {
		return err.Error()
	}
	return ""
}

// repoFolder is the last folder of a repository's address.
func repoFolder(loc string) string {
	if u, err := url.Parse(loc); err == nil && u.Path != "" {
		loc = u.Path
	}
	return path.Base(strings.TrimRight(loc, "/"))
}

// m365Tenant is the tenant a Microsoft 365 backup was made of, "" when it is
// not known: the job may be deleted or back up another tenant now (C14).
func (s *Store) m365Tenant(ctx context.Context, run Run) string {
	if run.SourceRef != "" {
		return run.SourceRef
	}
	dir := repoFolder(run.RepoURL)
	if j, ok := s.sourceJob(ctx, run); ok && j.Kind == JobM365 && m365RepoDir(j.Options.M365Tenant) == dir {
		return j.Options.M365Tenant
	}
	if t := strings.TrimPrefix(dir, "m365-"); guidRE.MatchString(t) {
		return t
	}
	return ""
}

// errCopyOfImages: the console restores copies of files, systems and VMs.
var errCopyOfImages = errors.New("copies of disk images are restored with the command line agent (see Documentation)")

// errCopyUnclearAgent: only agents that look into the copy first restore one
// of unknown content; an older one would restore nothing from a disk image
// and report success (K1).
var errCopyUnclearAgent = errors.New("the job of this copy is gone, and the console does not know whether the copy holds files or disk images. Update the agent to 0.81.0 or newer: it looks into the copy and restores it when it holds files")
