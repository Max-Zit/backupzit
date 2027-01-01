package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/max-zit/backupzit/internal/anomaly"
	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/imaging"
	"github.com/max-zit/backupzit/internal/update"
)

type ctxKey int

const agentKey ctxKey = 1

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeAPIError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, api.Error{Error: msg})
}

func readJSON(r *http.Request, v any) error { return readJSONMax(r, v, 4<<20) }

// readJSONMax reads a JSON request body of at most max bytes.
func readJSONMax(r *http.Request, v any, max int64) error {
	body, err := io.ReadAll(http.MaxBytesReader(nil, r.Body, max))
	if err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(withoutNUL(body)))
	return dec.Decode(v)
}

// withoutNUL replaces the JSON escape \u0000 with �. PostgreSQL stores
// no NUL character, in text nor in jsonb: a run result holding one (the
// output of a job command that printed a [char]0, such as the empty drive
// letter of a partition in PowerShell) was refused with "unsupported
// Unicode escape sequence", and the agent tried to deliver it again every
// minute, for hours, without starting other runs. Backslashes that are
// escaped themselves (\\u0000 is the text \u0000) are left alone.
func withoutNUL(b []byte) []byte {
	if !bytes.Contains(b, []byte(`\u0000`)) {
		return b
	}
	out := bytes.Clone(b)
	for i := 0; i+1 < len(out); i++ {
		if out[i] != '\\' {
			continue
		}
		if out[i+1] == 'u' && i+6 <= len(out) && string(out[i+2:i+6]) == "0000" {
			copy(out[i+2:i+6], "fffd")
		}
		i++ // skip the escaped character, a backslash included
	}
	return out
}

// agentAuth authenticates "Authorization: Bearer <uuid>:<secret>".
func (s *Server) agentAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		uuid, secret, ok := strings.Cut(auth, ":")
		if !ok {
			writeAPIError(w, http.StatusUnauthorized, "missing agent credentials")
			return
		}
		a, err := s.store.AuthenticateAgent(r.Context(), uuid, secret)
		if err != nil && !errors.Is(err, errUnknownAgent) && !errors.Is(err, errAgentCredentials) {
			// The database did not answer: that says nothing about the agent.
			s.log.Error("authenticate an agent", "err", err)
			writeAPIError(w, http.StatusServiceUnavailable, "the console cannot check the agent now")
			return
		}
		if err != nil {
			writeAPIError(w, http.StatusUnauthorized, err.Error())
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), agentKey, a)))
	}
}

func agentFrom(r *http.Request) Agent { return r.Context().Value(agentKey).(Agent) }

func (s *Server) handleEnroll(w http.ResponseWriter, r *http.Request) {
	var req api.EnrollRequest
	// Anyone may call it, before the token is checked: a small request
	// only, and the fields clipped before the log and the audit chain get
	// them (0.70 review P3).
	if err := readJSONMax(r, &req, 64<<10); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid request")
		return
	}
	req.Hostname, req.OS, req.Arch, req.Version = clipAgentNames(req.Hostname, req.OS, req.Arch, req.Version)
	resp, err := s.store.EnrollAgent(r.Context(), req)
	if err != nil {
		writeAPIError(w, http.StatusForbidden, err.Error())
		return
	}
	s.log.Info("agent enrolled", "hostname", req.Hostname, "uuid", resp.AgentUUID)
	what := "agent"
	if req.Recovery {
		what = "recovery media"
	}
	// A new machine got access to the console: worth an audit entry.
	s.auditAs(r, "", "agent.enroll", fmt.Sprintf("%s %s enrolled (%s %s, agent %s)", what, req.Hostname, req.OS, req.Arch, req.Version))
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handlePoll(w http.ResponseWriter, r *http.Request) {
	a := agentFrom(r)
	var req api.PollRequest
	if err := readJSON(r, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid request")
		return
	}
	// Without control characters before anything logs them (S27).
	req.Hostname, req.OS, req.Arch, req.Version = clipAgentNames(req.Hostname, req.OS, req.Arch, req.Version)
	ch, err := s.store.touchAgent(r.Context(), a.ID, req, remoteIP(r))
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "database error")
		return
	}
	s.noteOtherOS(r.Context(), a, ch, remoteIP(r))
	a.UserMode = req.UserMode // as stored by touchAgent (#161)
	// A new host name is audited: the offer to connect the backups of a
	// removed agent goes by the name (S25).
	if ch.OldHostname != "" && ch.Hostname != ch.OldHostname {
		s.auditAgent(r.Context(), a.ID, "agent.rename", fmt.Sprintf("agent %d reports the host name %s (was %s, enrolled as %s)", a.ID, ch.Hostname, ch.OldHostname, a.EnrollHostname), remoteIP(r))
	}
	if len(req.Progress) > 0 {
		if own, err := s.store.ownProgress(r.Context(), a.ID, req.Progress); err != nil {
			s.log.Error("read the agent's running runs", "agent", a.ID, "err", err)
		} else if len(own) > 0 {
			s.live.set(a.ID, own, s.clock())
			s.noteM365SignIns(r.Context(), own, remoteIP(r))
			s.noteCopyStalls(r.Context())
		}
	}
	// An update that did not take is reported as failed (F15).
	if req.Version != "" {
		a.Version = req.Version
	}
	if err := s.store.checkFailedUpdate(r.Context(), a); err != nil {
		s.log.Error("check the agent update", "agent", a.ID, "err", err)
	}
	if req.FullDiskAccess != "" {
		s.agentFullDiskAccess(r.Context(), a, req.FullDiskAccess, remoteIP(r))
	}
	s.clocks.seen(a.ID, req.Time, s.clock())
	resp := api.PollResponse{PollIntervalSec: s.PollInterval, HideTray: a.HideTray}
	if _, ok := s.inventoryWanted.LoadAndDelete(a.ID); ok {
		resp.SendInventory = true
	}
	// Storage reads wait for this agent (browsing storage reachable by
	// agents only, #63).
	resp.Relay = s.relay.pending(a.ID)
	if req.WantStatus {
		if st, err := s.agentStatus(r.Context(), a.ID); err == nil {
			resp.Status = st
		}
	}
	// Runs wait while two machines use this enrollment (a running copy), and
	// for a new agent process until the previous one fell silent; only agent
	// updates go out, after which agents tell themselves apart.
	held := s.agentDuplicate(r.Context(), a, req.Instance, req.Hostname, req.IPs, remoteIP(r))
	// With two copies polling, one copy's list says nothing about the other
	// (nor does the first list of a copy that just started, M-9).
	if req.ReportsRuns && !held {
		s.failOrphanedRuns(r.Context(), a, req.Runs)
	}
	// A busy agent may take another run if it can run several at once
	// (MaxRuns); agent updates and uninstalls wait until it is idle.
	free := !req.Busy || (req.Parallel && req.Running < max(a.MaxRuns, 1) && !held)
	if req.Busy {
		resp.Cancel, resp.CancelledByUser = s.store.cancelRequests(r.Context(), a.ID)
	}
	if !free && req.Parallel && !held {
		// A check of a VMware host or a storage connection test takes
		// seconds: it does not wait behind the agent's backups (#51, #63).
		if run, err := s.store.claimProbe(r.Context(), a.ID); err == nil && run != nil {
			// What needs root is refused before the run is prepared (#161).
			var ar *api.Run
			err := userModeRunErr(a, run.Kind)
			if err == nil {
				ar, err = s.toAPIRun(r.Context(), run)
			}
			if err == nil {
				err = userModeDispatchErr(a, run, ar)
			}
			if err == nil {
				resp.Run = ar
			} else if s.store.FinishRun(r.Context(), a.ID, run.ID, api.RunResult{Status: api.StatusFailed, Message: err.Error()}) == nil && run.Kind == api.KindVMwareProbe {
				_ = s.store.applyVMwareProbe(r.Context(), *run, api.RunResult{Status: api.StatusFailed, Message: err.Error()})
			}
		}
	}
	if free {
		var active []int64
		if req.ReportsRuns {
			active = req.Runs
		}
		run, err := s.store.claimRunIdle(r.Context(), a.ID, held, !req.Busy, active)
		if err != nil {
			s.log.Error("claim run", "err", err)
			writeAPIError(w, http.StatusInternalServerError, "database error")
			return
		}
		if run != nil {
			// What needs root is refused before the run is prepared (#161).
			var ar *api.Run
			err := userModeRunErr(a, run.Kind)
			if err == nil {
				ar, err = s.toAPIRun(r.Context(), run)
			}
			if err == nil && ar.Repository.NeedsVMBlocks && !req.ConfigurableVMBlocks {
				err = errors.New("update the agent to use configurable VM block sizes")
			}
			if err == nil {
				// What needs root does not go to an agent without it (#161).
				err = userModeDispatchErr(a, run, ar)
			}
			if err != nil {
				if s.store.FinishRun(r.Context(), a.ID, run.ID, api.RunResult{Status: api.StatusFailed, Message: err.Error()}) == nil {
					s.chainAfterRun(r.Context(), run.ID)
				}
			} else {
				resp.Run = ar
				s.log.Info("run assigned", "run", run.ID, "kind", run.Kind, "agent", a.Hostname)
			}
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) toAPIRun(ctx context.Context, run *Run) (*api.Run, error) {
	if run.Kind == api.KindAgentUpdate {
		ar := &api.Run{ID: run.ID, Kind: run.Kind}
		return ar, s.addUpdate(run, ar)
	}
	if run.Kind == api.KindAgentLog || run.Kind == api.KindAgentUninstall {
		return &api.Run{ID: run.ID, Kind: run.Kind}, nil
	}
	if run.Kind == api.KindLeftoverCleanup { // needs no storage
		return s.cleanupRun(ctx, run)
	}
	if run.Kind == api.KindVMwareProbe {
		ar := &api.Run{ID: run.ID, Kind: run.Kind}
		if len(run.Paths) == 2 && run.Paths[0] == fingerprintProbe {
			// Only the fingerprints, before the host is stored (B3).
			ar.VMware = &api.VMwareHost{Name: run.Paths[1], Address: run.Paths[1], FingerprintsOnly: true}
			return ar, nil
		}
		if err := s.addVMware(ctx, run, ar); err != nil {
			return nil, err
		}
		if ar.VMware == nil {
			return nil, errors.New("the VMware host was removed from the console")
		}
		return ar, nil
	}
	if run.Kind == api.KindVMReplicaStart { // needs no storage
		ar := &api.Run{ID: run.ID, Kind: run.Kind}
		return ar, s.addReplica(ctx, run, ar)
	}
	if run.Kind == api.KindVerify {
		if err := s.store.refreshVerify(ctx, run); err != nil {
			return nil, err
		}
	}
	if run.TargetID == nil {
		return nil, errors.New("storage target was deleted")
	}
	t, err := s.store.GetTarget(ctx, *run.TargetID)
	if err != nil {
		return nil, errors.New("storage target was deleted")
	}
	ar := &api.Run{
		ID:         run.ID,
		Kind:       run.Kind,
		Repository: targetRepository(t, run.RepoURL),
	}
	if run.JobName != nil {
		ar.JobName = *run.JobName
	}
	switch run.Kind {
	case api.KindRepoScan:
		ar.Repository = targetRepository(t, t.URL)
	case api.KindTargetTest:
		// The storage and its credentials; the test opens no repository,
		// so the recovery key stays on the console.
		ar.Repository = targetRepository(t, t.URL)
		ar.Repository.Password = ""
	case api.KindRecover:
		ar.RecoverRun = s.store.recoverOf(ctx, run.ID)
		if ar.RecoverRun == 0 {
			return nil, errors.New("the interrupted backup to recover is gone")
		}
		ar.RecoverDismiss = slices.Contains(run.Paths, recoverDismissFlag)
		if run.JobID != nil {
			ar.JobID = *run.JobID
		}
	case api.KindRepoRepair:
		// Removing the affected backups keeps the ones VMs run from (instant
		// recovery) and stops while retention is paused after a suspicious
		// backup (checked again here: the hold may have started since).
		if slices.Contains(run.Paths, repairForgetFlag) && run.TargetID != nil && !s.store.repoRetentionHold(ctx, *run.TargetID, run.RepoURL) {
			if keep, locked, err := s.store.keepLists(ctx); err == nil {
				ar.RepairForget, ar.KeepSnapshots, ar.LockedSnapshots = true, keep, locked
			}
		}
	case api.KindBackup:
		s.addRetention(ctx, run, ar)
		ar.CountSource = s.countSource(ctx, *run)
		ar.Paths, ar.Excludes = run.Paths, run.Excludes
		if err := s.addNAS(ctx, run, ar); err != nil {
			return nil, err
		}
		if err := s.addM365(ctx, run, ar); err != nil {
			return nil, err
		}
		if err := s.addVSSMode(ctx, run, ar); err != nil {
			return nil, err
		}
	case api.KindRestore:
		ar.SnapshotID = run.SnapshotID
		ar.RestoreTarget = run.RestoreTarget
		ar.Includes = run.Paths
		ar.Verify = run.RestoreVerify
		ar.RestoreOtherAgent = s.store.restoreOnOtherAgent(ctx, run)
		ar.FilesOnly = s.store.sourceKind(ctx, *run) == ""
		if err := s.addRestoreNew(ctx, run, ar); err != nil {
			return nil, err
		}
		if run.RestoreTarget == "" {
			if err := s.addNAS(ctx, run, ar); err != nil {
				return nil, err
			}
		}
	case api.KindM365Restore:
		if err := s.addM365Restore(ctx, run, ar); err != nil {
			return nil, err
		}
	case api.KindImageBackup:
		s.addRetention(ctx, run, ar)
		if run.ImageDisk != nil {
			ar.ImageDisk = *run.ImageDisk
			// Older agents read "all disks" as a disk number.
			if *run.ImageDisk == imaging.AllDisks {
				if a, err := s.store.GetAgent(ctx, run.AgentID); err == nil && strings.Count(a.Version, ".") == 2 && update.Newer(minAllDisksVersion, a.Version) {
					return nil, fmt.Errorf("the agent on %s (%s) cannot back up all disks yet; update it to %s or newer (Agents page)", a.Hostname, a.Version, minAllDisksVersion)
				}
				if err := s.addImageExclude(ctx, run, ar); err != nil {
					return nil, err
				}
			}
		}
		ar.ImagePartitions = run.ImagePartitions
		if err := s.addImageDiskKey(ctx, run, ar); err != nil {
			return nil, err
		}
	case api.KindVMFileRestore:
		ar.SnapshotID = run.SnapshotID
		var o api.VMFileRestore
		if json.Unmarshal(run.VMRestore, &o) == nil {
			ar.VMFiles = &o
		}
	case api.KindSystemBackup:
		s.addRetention(ctx, run, ar)
		ar.CountSource = s.countSource(ctx, *run)
		ar.Paths, ar.Excludes = run.Paths, run.Excludes
	case api.KindSystemRestore:
		ar.SnapshotID = run.SnapshotID
		ar.SystemRestore = systemRestoreOptions(*run)
	case api.KindVMBackup:
		s.addRetention(ctx, run, ar)
		ar.VMs, ar.VMExclude = run.Paths, run.Excludes
		if run.JobID != nil {
			if j, err := s.store.GetJob(ctx, *run.JobID); err == nil {
				ar.HVCluster = j.Options.HVCluster
				if j.Options.AppConsistent {
					if a, err := s.store.GetAgent(ctx, run.AgentID); err == nil && strings.Count(a.Version, ".") == 2 && update.Newer(minAppConsistentVersion, a.Version) {
						return nil, fmt.Errorf("the agent on %s (%s) cannot require application-consistent checkpoints yet; update it to %s or newer (Agents page)", a.Hostname, a.Version, minAppConsistentVersion)
					}
					ar.AppConsistent = true
				}
				if len(j.Options.ExcludeDisks) > 0 {
					need := minExcludeDisksVersion
					if j.VMwareHostID != nil {
						need = minVMwareExcludeDisksVersion // #152
					}
					if a, err := s.store.GetAgent(ctx, run.AgentID); err == nil && strings.Count(a.Version, ".") == 2 && update.Newer(need, a.Version) {
						return nil, fmt.Errorf("the agent on %s (%s) cannot exclude disks yet and would back up every disk; update it to %s or newer (Agents page)", a.Hostname, a.Version, need)
					}
					ar.VMExcludeDisks = j.Options.ExcludeDisks
				}
				ar.VMCrashConsistentOK = j.Options.CrashConsistentOK
				ar.VMTempStorage = j.Options.PVETempStorage
				if j.Options.VMwareNoQuiesce {
					if a, err := s.store.GetAgent(ctx, run.AgentID); err == nil && strings.Count(a.Version, ".") == 2 && update.Newer(minNoQuiesceVersion, a.Version) {
						return nil, fmt.Errorf("the agent on %s (%s) cannot take snapshots without quiescing yet and would quiesce the guests; update it to %s or newer (Agents page)", a.Hostname, a.Version, minNoQuiesceVersion)
					}
					ar.VMwareNoQuiesce = true
				}
			}
		}
		if err := s.addVMware(ctx, run, ar); err != nil {
			return nil, err
		}
		if err := s.addPart(ctx, run, ar); err != nil {
			return nil, err
		}
	case api.KindSQLBackup, api.KindSQLLog:
		s.addRetention(ctx, run, ar)
		if err := s.addSQL(ctx, run, ar); err != nil {
			return nil, err
		}
	case api.KindSQLRestore:
		ar.SnapshotID = run.SnapshotID
		ar.SQL = sqlRestoreOptions(*run)
	case api.KindVMReplica, api.KindVMReplicaStart:
		if err := s.addReplica(ctx, run, ar); err != nil {
			return nil, err
		}
	case api.KindVMInstant, api.KindVMInstantFinish, api.KindVMInstantDiscard:
		ar.SnapshotID = run.SnapshotID
		ar.VMRestore = vmRestoreOptions(*run)
		if err := s.addVMware(ctx, run, ar); err != nil {
			return nil, err
		}
	case api.KindVMRestore:
		ar.SnapshotID = run.SnapshotID
		ar.VMRestore = vmRestoreOptions(*run)
		// An older agent would ignore the target and restore onto the
		// backup's own platform (0.74).
		if ar.VMRestore != nil && ar.VMRestore.Target != "" {
			if a, err := s.store.GetAgent(ctx, run.AgentID); err == nil && agentOlder(a, minCrossRestoreVersion) {
				return nil, fmt.Errorf("the agent on %s (%s) cannot restore VMs from another hypervisor yet; update it to %s or newer (Agents page)", a.Hostname, a.Version, minCrossRestoreVersion)
			}
		}
		if err := s.addVMware(ctx, run, ar); err != nil {
			return nil, err
		}
	case api.KindImageFileRestore:
		ar.SnapshotID = run.SnapshotID
		ar.Includes = run.Paths
		ar.RestoreTarget = run.RestoreTarget
		if len(run.ImagePartitions) > 0 {
			ar.ImagePartition = run.ImagePartitions[0]
		}
	case api.KindVerify:
		ar.SnapshotID = run.SnapshotID
		s.addVerifyParams(ctx, *run, ar)
	case api.KindCopy:
		s.addRetention(ctx, run, ar)
		if why, ok := s.retentionSkips.Load(run.ID); ok {
			if a, err := s.store.GetAgent(ctx, run.AgentID); err == nil && agentOlder(a, minCopyRetentionVersion) {
				s.retentionSkips.Delete(run.ID)
				return nil, fmt.Errorf("not copied: %v. Without the retention rules the agent on %s (%s) would copy every old backup; update it to %s or newer, or solve this first", why, a.Hostname, a.Version, minCopyRetentionVersion)
			}
		}
		if err := s.addCopySource(ctx, run, ar); err != nil {
			return nil, err
		}
		if err := s.addCopyPart(ctx, run, ar); err != nil {
			return nil, err
		}
	case api.KindImageRestore:
		ar.SnapshotID = run.SnapshotID
		if run.TargetDisk != nil {
			ar.TargetDisk = *run.TargetDisk
		}
		ar.KeepOffline = run.KeepOffline
		ar.NewHardware, ar.DriverPath = run.NewHardware, run.DriverPath
		if len(run.ImagePartitions) > 0 {
			ar.ImageIndex = run.ImagePartitions[0] // which disk of the backup
		}
		// The target as the user chose it: agents 0.66 and newer write
		// nothing when disk TargetDisk is another disk by now (#113).
		var id *api.DiskIdentity
		if err := s.store.db.QueryRow(ctx, `SELECT target_identity FROM runs WHERE id=$1`, run.ID).Scan(&id); err != nil {
			return nil, err
		}
		ar.TargetIdentity = id
	}
	return ar, nil
}

// handleRunFinish serves POST /api/agent/runs/{id}/finish.
func (s *Server) handleRunFinish(w http.ResponseWriter, r *http.Request) {
	a := agentFrom(r)
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid run id")
		return
	}
	var res api.RunResult
	if err := readJSON(r, &res); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid request")
		return
	}
	// The result is saved first; what follows from it (removed backups,
	// missing VMs, the ransomware check, chained jobs, copies, replicas)
	// must not stop when the agent gives up waiting or the connection
	// drops: its retry would only get "not running" (0.70 review L2).
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 2*time.Minute)
	defer cancel()
	s.retentionSkipNote(id, &res)
	failChained, err := s.store.finishRun(ctx, a.ID, id, res)
	if err == nil {
		s.retentionSkips.Delete(id)
	}
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "run not found or not running")
			return
		}
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.log.Info("run finished", "run", id, "status", res.Status, "agent", a.Hostname)
	s.finishM365Restore(ctx, id, res, remoteIP(r))
	if err := s.store.noteSSHKey(ctx, id, res); err != nil {
		s.log.Error("remember the SSH host key of the ESXi host", "run", id, "err", err)
	}
	if res.Status == api.StatusFailed && res.Message == api.AgentStoppedMessage {
		// The agent stopped in the middle of the run (shutdown, reboot,
		// service stop) and said so: the most common cut-off backup of a
		// laptop. Repeat it like one the agent never finished (#91).
		if rid, err := s.store.catchUpInterrupted(ctx, id, time.Now()); err != nil {
			s.log.Error("queue the interrupted backup again", "run", id, "err", err)
		} else if rid != 0 {
			s.log.Info("interrupted backup queued again", "run", id, "new", rid)
		}
	}
	if run, err := s.store.GetRun(ctx, id); err == nil && run.Kind == api.KindAgentUninstall {
		s.agentUninstalled(ctx, a, id, res)
		writeJSON(w, http.StatusOK, struct{}{})
		return
	} else if err == nil && run.Kind == api.KindVMwareProbe {
		// What the proxy saw of its VMware host (#51): no chains, no alerts.
		if err := s.store.applyVMwareProbe(ctx, run, res); err != nil {
			s.log.Error("store the VMware host check", "run", id, "err", err)
		}
		writeJSON(w, http.StatusOK, struct{}{})
		return
	} else if err == nil && run.Kind == api.KindRecover {
		// The restore point it added (#151): no chains, no alerts.
		if err := s.store.finishRecover(ctx, run, res); err != nil {
			s.log.Error("record the recovered backup", "run", id, "err", err)
		}
		writeJSON(w, http.StatusOK, struct{}{})
		return
	} else if err == nil && run.Kind == api.KindTargetTest {
		// A storage test the user waits for on its page (#63): no chains,
		// no alerts; a failure goes to the console log.
		s.finishTargetTest(ctx, a, run, res)
		writeJSON(w, http.StatusOK, struct{}{})
		return
	}
	s.m365GoneAfter(ctx, id)
	s.m365RightsAfter(ctx, id)
	s.chainAfterRun(ctx, id)
	if failChained && res.Status != api.StatusFailed {
		// The console had given the run up as stale and chained as after a
		// failure; it succeeded after all (MED 10).
		ids, err := s.store.chainAfterLateSuccess(ctx, id)
		if err != nil {
			s.log.Error("queue chained jobs after a late success", "run", id, "err", err)
		}
		if len(ids) > 0 {
			s.log.Info("chained jobs queued after a late success", "after_run", id, "runs", ids)
		}
	}
	if run, err := s.store.GetRun(ctx, id); err == nil && run.JobID != nil && isBackupKind(run.Kind) {
		// A backup split over several proxies is copied once, after its last
		// part: chainAfterRun queues those copies when it decides the chain.
		if res.Status != api.StatusFailed && run.Batch == nil {
			// "Run this job only" (#165): the copies still follow, but the
			// jobs chained after the copy jobs do not.
			// Not readable: the copies follow without their chains (F7).
			cctx := s.store.withLocalStart(ctx, id)
			if noChain, err := s.store.runNoChain(ctx, id); err != nil || noChain {
				if err != nil {
					s.log.Error("queue copy jobs without their chains", "run", id, "err", err)
				}
				cctx = withoutChain(cctx)
			}
			ids, err := s.store.QueueCopiesAfter(cctx, *run.JobID)
			if err != nil {
				s.log.Error("queue copy jobs", "job", *run.JobID, "err", err)
			}
			if len(ids) > 0 {
				s.log.Info("copy jobs queued after backup", "job", *run.JobID, "runs", ids)
			}
		}
		if res.Status != api.StatusFailed {
			if rid, err := s.store.QueueReplica(ctx, run); err != nil {
				s.log.Error("queue replication", "job", *run.JobID, "err", err)
			} else if rid != 0 {
				s.log.Info("replication queued after backup", "job", *run.JobID, "run", rid)
			}
		}
	}
	if s.Notifier != nil {
		go func() { // #nosec G118 -- background work that outlives the request on purpose
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			s.Notifier.Alerts(ctx, time.Now())
		}()
	}
	writeJSON(w, http.StatusOK, struct{}{})
}

// addRetention attaches the job's retention policy to a backup run.
func (s *Server) addRetention(ctx context.Context, run *Run, ar *api.Run) {
	if run.JobID == nil {
		return
	}
	j, err := s.store.GetJob(ctx, *run.JobID)
	if err != nil {
		return
	}
	s.retentionSkips.Delete(run.ID) // of an earlier hand-out of this run
	ar.JobID = j.ID
	j.Options.apply(ar, run.Kind)
	// Backups found on storage that may carry this job's tag (G3).
	foreignErr := s.addForeign(ctx, run, ar)
	originErr := s.addOrigins(ctx, run, j, ar)
	if originErr != nil {
		s.log.Warn("list the job's earlier backups", "run", run.ID, "err", originErr)
	}
	if has, err := s.store.repoHasBackups(ctx, run); err != nil {
		s.log.Warn("look for earlier backups in the repository", "run", run.ID, "err", err)
	} else {
		ar.RepoHasBackups = has
	}
	if p := j.Retention; run.Kind == api.KindCopy && !p.Empty() {
		// While it removes nothing (below), it must not copy every old backup
		// either; with ar.Retention this is not used.
		ar.CopyRetention = &p
	}
	if j.RetentionHold {
		return // paused after a suspicious backup
	}
	if j.Kind == "copy" && j.SourceJobID != nil {
		// A copy job removes nothing while its source job is paused after a
		// suspicious backup: the damaged backups it copies must not push the
		// clean copies out.
		if src, err := s.store.GetJob(ctx, *j.SourceJobID); err != nil || src.RetentionHold {
			return
		}
	}
	// The agent may free what an interrupted backup left (0.72, #143 idea):
	// it deletes under its own exclusive lock and judges other agents'
	// locks by its clock, so not while one of them is off (S29). Retention
	// prunes the same way (S6).
	clockErr := s.writerClockOff(ctx, ar.Repository.URL)
	ar.AutoPrune = clockErr == nil
	if !j.Retention.Empty() {
		p := j.Retention
		if clockErr != nil {
			if !errors.As(clockErr, new(textError)) {
				s.log.Warn("check the agents' clocks", "run", run.ID, "err", clockErr)
				clockErr = errRetentionUnsure
			}
			s.skipRetention(run, ar, clockErr)
			return
		}
		if foreignErr != nil || originErr != nil { // L4
			s.skipRetention(run, ar, errRetentionUnsure)
			return
		}
		if p.KeepYearly > 0 {
			// An agent before 0.62 does not know the yearly rule and would
			// apply the others alone, removing exactly the yearly backups
			// (#77): it gets no policy, so it removes nothing until it is
			// updated. The job page says so.
			if a, err := s.store.GetAgent(ctx, run.AgentID); err != nil || agentOlder(a, minYearlyAgent) {
				s.log.Warn("retention not applied: the yearly rule needs a newer agent", "job", j.ID, "agent", run.AgentID)
				return
			}
		}
		ar.Retention = &p
		// VMs running from a backup (instant recovery) need it, and locked
		// restore points stay.
		if keep, locked, err := s.store.keepLists(ctx); err == nil {
			ar.KeepSnapshots, ar.LockedSnapshots = keep, locked
		} else {
			s.skipRetention(run, ar, errRetentionUnsure)
		}
		// The agent compares the new backup with these before it applies
		// the retention (B5): a suspicious backup removes nothing.
		// Not for a job that only warns or is not checked: retention goes on.
		if ar.Retention != nil && anomaly.Checked(run.Kind) && j.AnomalyMode == anomalyHold {
			hist, err := s.store.recentStats(ctx, j.ID, run.ID, run.Kind, run.Part)
			if err != nil {
				// The agent could not tell a suspicious backup (L4).
				s.log.Warn("list the earlier backups for the ransomware check", "run", run.ID, "err", err)
				s.skipRetention(run, ar, errRetentionUnsure)
			} else if len(hist) >= anomaly.MinHistory {
				ar.RecentStats = hist
				if usual, err := s.store.usualBytes(ctx, j.ID, run.Kind, run.Part); err != nil {
					s.log.Warn("read the accepted amount of new data", "run", run.ID, "err", err)
				} else if usual > 0 {
					ar.UsualBytes = usual
					if a, err := s.store.GetAgent(ctx, run.AgentID); err == nil && agentOlder(a, "0.83.0") {
						ar.RecentStats = raiseVolume(hist, usual)
					}
				}
				if ar.UsualFiles, err = s.store.usualFiles(ctx, j.ID, run.Kind, run.Part); err != nil {
					s.log.Warn("read the accepted numbers of changed files", "run", run.ID, "err", err)
				}
				// A job that backs up more than before expects new data (#111).
				ar.ScopeGrew, _ = s.store.scopeGrewSinceEdit(ctx, j.ID, run.ID, run.Kind, run.Part)
				if run.Kind == api.KindVMBackup {
					ar.KnownGuests, _ = s.store.knownGuests(ctx, j.ID, run.ID, run.Part)
				}
			}
		}
	}
}

// minCopyRetentionVersion is the first agent that knows CopyRetention.
const minCopyRetentionVersion = "0.80.0"

// errRetentionUnsure is why a run gets no retention when the console could
// not read what the agent must know to remove the right backups.
var errRetentionUnsure = errors.New("the console could not read which backups must stay (a database error); the next run tries again")

// skipRetention hands the run out without its job's retention: nothing
// is removed after it, and its message says why (retentionSkipNote).
func (s *Server) skipRetention(run *Run, ar *api.Run, why error) {
	ar.Retention = nil
	s.log.Warn("run without retention", "run", run.ID, "why", why)
	s.retentionSkips.Store(run.ID, why.Error())
}

// retentionSkipNote adds to the result of a run why the console gave it no
// retention (skipRetention). After a console restart the reason is only in
// the log.
func (s *Server) retentionSkipNote(runID int64, res *api.RunResult) {
	why, ok := s.retentionSkips.Load(runID)
	if !ok || res.Status == api.StatusFailed {
		return
	}
	if res.Message != "" {
		res.Message += " — "
	}
	res.Message += "Retention skipped: " + why.(string)
}

// remoteIP is the address an agent's request comes from.
func remoteIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// addVSSMode passes a files job's VSS mode (#90) to a Windows agent. An
// agent before 0.64 ignores it, reading with VSS and its fallback anyway:
// such a run fails with what to do. The mode does not apply to Linux and
// macOS agents (members of a job for all agents), which back up as before.
func (s *Server) addVSSMode(ctx context.Context, run *Run, ar *api.Run) error {
	if run.JobID == nil {
		return nil
	}
	j, err := s.store.GetJob(ctx, *run.JobID)
	if err != nil || j.Kind != JobFiles || j.Options.VSSMode == "" {
		return nil
	}
	a, err := s.store.GetAgent(ctx, run.AgentID)
	if err != nil || agentPlatform(a) != GroupWindows {
		return nil
	}
	if agentOlder(a, minVSSModeVersion) {
		what := "require VSS snapshots"
		if j.Options.VSSMode == api.VSSDisabled {
			what = "back up without VSS"
		}
		return fmt.Errorf("the agent on %s (%s) cannot %s yet; update it to %s or newer (Agents page)", a.Hostname, a.Version, what, minVSSModeVersion)
	}
	ar.VSSMode = j.Options.VSSMode
	return nil
}

// minVSSModeVersion is the first agent that honours a job's VSS mode.
const minVSSModeVersion = "0.64.0"

// minAllDisksVersion is the first agent that images all disks in one job.
const minAllDisksVersion = "0.33.7"

// addImageExclude adds the disks the All disks job of run leaves out
// (#83), as the job has them now. An agent too old to leave disks out gets
// no run: it would image them all.
func (s *Server) addImageExclude(ctx context.Context, run *Run, ar *api.Run) error {
	if run.JobID == nil {
		return nil
	}
	j, err := s.store.GetJob(ctx, *run.JobID)
	if errors.Is(err, ErrNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	if len(j.Options.ImageExclude) == 0 {
		return nil
	}
	if a, err := s.store.GetAgent(ctx, run.AgentID); err == nil && agentOlder(a, minImageExcludeVersion) {
		return fmt.Errorf("the agent on %s (%s) cannot leave disks out of All disks yet; update it to %s or newer (Agents page)", a.Hostname, a.Version, minImageExcludeVersion)
	}
	for _, k := range j.Options.ImageExclude {
		ar.ImageExclude = append(ar.ImageExclude, api.DiskKey(k))
	}
	return nil
}

// minAppConsistentVersion is the first agent that honours AppConsistent;
// older agents would quietly fall back to crash-consistent checkpoints.
const minAppConsistentVersion = "0.48.0"

// minNoQuiesceVersion is the first agent that honours VMwareNoQuiesce;
// older ones would still quiesce the guests.
const minNoQuiesceVersion = "0.58.0"

// minExcludeDisksVersion is the first agent that honours VMExcludeDisks;
// older ones would silently back up the excluded disks.
const minExcludeDisksVersion = "0.49.0"

// minVMwareExcludeDisksVersion is the first proxy agent that honours
// VMExcludeDisks for VMware VMs (#152); older ones would back up every disk.
const minVMwareExcludeDisksVersion = "0.73.0"

// minYearlyAgent is the first agent version that applies the yearly
// retention rule (#77).
const minYearlyAgent = "0.62.0"
