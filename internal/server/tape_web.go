package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/max-zit/backupzit/internal/api"
)

// tapeTarget is the tape target of the request's {id}.
func (s *Server) tapeTarget(r *http.Request) (Target, bool) {
	id, err := pathID(r)
	if err != nil {
		return Target{}, false
	}
	t, err := s.store.GetTarget(r.Context(), id)
	return t, err == nil && t.IsTape()
}

func tapePagePath(t Target) string { return fmt.Sprintf("/targets/%d/tape", t.ID) }

// tapeTargetFromForm reads the tape fields of the Add storage target form;
// CreateTarget checks them (checkTapeTarget).
func tapeTargetFromForm(r *http.Request, t *Target) error {
	num := func(name string, def int) (int, error) {
		v := strings.TrimSpace(r.FormValue(name))
		if v == "" {
			return def, nil
		}
		n, err := strconv.Atoi(v)
		if err != nil {
			return 0, fmt.Errorf("%q is not a number", v)
		}
		return n, nil
	}
	var err error
	t.TapeAgentID = formID(r, "tape_agent")
	t.TapeDrive = strings.TrimSpace(r.FormValue("tape_drive"))
	t.TapeChanger = strings.TrimSpace(r.FormValue("tape_changer"))
	if t.TapeDriveIndex, err = num("tape_drive_index", 0); err != nil {
		return err
	}
	kib, err := num("tape_block_kib", defaultTapeBlockSize/1024)
	if err != nil {
		return err
	}
	if kib < 0 || kib > 1024 {
		return errors.New("the block size is 64, 128, 256, 512 or 1024 KiB")
	}
	t.TapeBlockSize = kib * 1024
	if t.TapeKeepSets, err = num("tape_keep_sets", defaultTapeKeepSets); err != nil {
		return err
	}
	if t.TapeKeepSets == 0 {
		return fmt.Errorf("keep 1 to %d tape sets", maxTapeKeepSets)
	}
	t.TapePools = parseTapePools(r.FormValue("tape_pools"))
	t.TapeMirrorDir = strings.TrimSpace(r.FormValue("tape_mirror"))
	t.TapeBufferDir = strings.TrimSpace(r.FormValue("tape_buffer"))
	if t.TapeBufferGiB, err = num("tape_buffer_gib", defaultTapeBufferGiB); err != nil {
		return err
	}
	t.URL = "tape://" + t.TapeDrive
	return nil
}

// handleTapePage serves GET /targets/{id}/tape: the library inventory, the
// tapes with their states, the tape sets with their restore points.
func (s *Server) handleTapePage(w http.ResponseWriter, r *http.Request, user string) {
	t, ok := s.tapeTarget(r)
	if !ok {
		http.NotFound(w, r)
		return
	}
	ctx := r.Context()
	// Looking at the page changes nothing: sets whose restore points are all
	// gone are recycled when a run of the target ends and by the
	// scheduler (review L5).
	media, err := s.store.tapeMedia(ctx, t.ID)
	if err != nil {
		s.serverError(w, err)
		return
	}
	sets, err := s.store.tapeSets(ctx, t.ID)
	if err != nil {
		s.serverError(w, err)
		return
	}
	openSets := false
	for _, x := range sets {
		if x.State != "expired" {
			openSets = true
		}
	}
	inv, invAt, pending := s.store.lastTapeInventory(ctx, t)
	agents, err := s.store.ListAgents(ctx)
	if err != nil {
		s.serverError(w, err)
		return
	}
	agent := ""
	if a, err := s.store.GetAgent(ctx, t.TapeAgentID); err == nil {
		agent = a.Name()
	}
	var waits []TapeWait
	if all, err := s.store.tapeWaits(ctx); err == nil {
		for _, x := range all {
			if x.TargetName == t.Name {
				waits = append(waits, x)
			}
		}
	}
	s.render(w, r, "target_tape", pageData{Title: t.Name, Nav: "targets", User: user, Data: map[string]any{
		"Target": t, "Agent": agent, "Media": media, "Sets": sets, "Inventory": inv, "InventoryAt": invAt, "InventoryRun": pending,
		"Waits": waits, "PoolText": strings.Join(t.TapePools, ", "), "OpenSets": openSets, "TapeAgents": linuxAgents(agents),
	}})
}

// handleTapeInventory serves POST /targets/{id}/tape/inventory: the agent
// of the drive lists the library (or the tape in the drive).
func (s *Server) handleTapeInventory(w http.ResponseWriter, r *http.Request, _ string) {
	t, ok := s.tapeTarget(r)
	if !ok {
		http.NotFound(w, r)
		return
	}
	rid, a, err := s.store.queueTapeRun(r.Context(), t, api.RunTapeInventory, nil)
	if err != nil {
		redirectErr(w, r, tapePagePath(t), err)
		return
	}
	s.audit(r, "tape.inventory", "inventory of the tapes of %s by the agent on %s, run %d", t.Name, a.Name(), rid)
	redirectMsg(w, r, tapePagePath(t), "Inventory queued: the page shows the result when the agent has read the library.")
}

// handleTapeLabel serves POST /targets/{id}/tape/label: the agent writes a
// label on a tape (by its barcode in a library, else the one in the
// drive). A tape that holds data is overwritten only when it is marked
// recyclable, which the recycle confirmation (and four-eyes approval)
// protects; that is checked again when the agent takes the run
// (tapeParams), and the agent overwrites only the tape with the label
// that was recycled.
func (s *Server) handleTapeLabel(w http.ResponseWriter, r *http.Request, _ string) {
	t, ok := s.tapeTarget(r)
	if !ok {
		http.NotFound(w, r)
		return
	}
	back := tapePagePath(t)
	barcode := strings.TrimSpace(r.FormValue("barcode"))
	pool := strings.TrimSpace(r.FormValue("pool"))
	if barcode != "" && !tapeBarcodeRe.MatchString(barcode) {
		redirectErr(w, r, back, errors.New("a barcode has 1 to 32 letters, digits, dots, dashes or underscores"))
		return
	}
	if barcode == "" && t.TapeChanger != "" {
		redirectErr(w, r, back, errors.New("enter the barcode of the tape to label"))
		return
	}
	if pool == "" {
		pool = t.TapeDefaultPool()
	}
	if _, err := checkTapePools([]string{pool}); err != nil || !(len(t.TapePools) == 0 || slices.Contains(t.TapePools, pool)) {
		redirectErr(w, r, back, fmt.Errorf("the tape target has no pool %q", pool))
		return
	}
	force := ""
	if barcode != "" {
		for _, m := range mustTapeMedia(s.store.tapeMedia(r.Context(), t.ID)) {
			if m.Barcode == barcode && m.State == TapeRecyclable {
				force = "force"
			}
		}
	}
	foreign := ""
	if r.FormValue("overwrite") == "on" {
		// A tape with data of another program (#124): the user confirms
		// with password or code, and with four-eyes approval a second
		// user approves. The agent overwrites it only when it has no
		// BackupZit label.
		if err := s.confirmIdentity(r); err != nil {
			redirectErr(w, r, back, errors.New(requestLanguage(r).T(err.Error())))
			return
		}
		what := barcode
		if what == "" {
			what = "the tape in the drive"
		}
		if s.needsApproval(w, r, back, "tape.overwrite", t.ID, fmt.Sprintf("%s: %s", t.Name, what), tapeOverwritePayload{Target: t.ID, Barcode: barcode, Pool: pool}) {
			return
		}
		foreign = "foreign"
	}
	rid, a, err := s.store.queueTapeRun(r.Context(), t, api.RunTapeLabel, []string{barcode, pool, force, foreign})
	if err != nil {
		redirectErr(w, r, back, err)
		return
	}
	what := barcode
	if what == "" {
		what = "the tape in the drive"
	}
	note := map[bool]string{true: " (overwrites the recyclable tape)"}[force != ""]
	if foreign != "" {
		note += " (overwrites data of another program)"
	}
	s.audit(r, "tape.label", "label %s for pool %s of %s by the agent on %s, run %d%s", what, pool, t.Name, a.Name(), rid, note)
	redirectMsg(w, r, back, "Labeling queued.")
}

func mustTapeMedia(m []TapeMediaRow, _ error) []TapeMediaRow { return m }

// handleTapeRecycle serves POST /targets/{id}/tape/media/{mid}/recycle: the
// tape may be overwritten. For a tape of a set the whole set is recycled
// and its restore points expire, like deleting restore points: the user
// confirms with password or code, and with four-eyes approval a second
// user approves.
func (s *Server) handleTapeRecycle(w http.ResponseWriter, r *http.Request, _ string) {
	t, ok := s.tapeTarget(r)
	if !ok {
		http.NotFound(w, r)
		return
	}
	back := tapePagePath(t)
	l := requestLanguage(r)
	mid, _ := strconv.ParseInt(r.PathValue("mid"), 10, 64)
	m, err := s.store.tapeMediaByID(r.Context(), t.ID, mid)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if m.State == TapeRecyclable {
		redirectMsg(w, r, back, "The tape is recyclable already.")
		return
	}
	if err := s.confirmIdentity(r); err != nil {
		redirectErr(w, r, back, errors.New(l.T(err.Error())))
		return
	}
	p := tapeRecyclePayload{Target: t.ID, Media: m.ID, Name: m.Name(), SetID: m.SetID}
	if s.needsApproval(w, r, back, "tape.recycle", m.ID, fmt.Sprintf("%s: %s", t.Name, m.Name()), p) {
		return
	}
	set, err := s.store.recycleTape(r.Context(), t, m.ID)
	if err != nil {
		redirectErr(w, r, back, err)
		return
	}
	if set != "" {
		s.audit(r, "tape.recycle", "tape %s of %s: its set %s recycled, restore points expired", m.Name(), t.Name, set)
		redirectMsg(w, r, back, "The tape set is recycled: its restore points expired and its tapes may be overwritten.")
		return
	}
	s.audit(r, "tape.recycle", "tape %s of %s marked recyclable", m.Name(), t.Name)
	redirectMsg(w, r, back, "The tape is recyclable: copies may overwrite it.")
}

// handleTapeMark serves POST /targets/{id}/tape/media/{mid}/mark: where a
// tape is (taken off-site, back on site) or that it is damaged.
func (s *Server) handleTapeMark(w http.ResponseWriter, r *http.Request, _ string) {
	t, ok := s.tapeTarget(r)
	if !ok {
		http.NotFound(w, r)
		return
	}
	back := tapePagePath(t)
	mid, _ := strconv.ParseInt(r.PathValue("mid"), 10, 64)
	m, err := s.store.tapeMediaByID(r.Context(), t.ID, mid)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	var q, msg string
	switch r.FormValue("what") {
	case "offsite":
		q, msg = `UPDATE tape_media SET location='offsite', slot=0, updated_at=now() WHERE id=$1 AND target_id=$2`, "The tape is marked off-site."
	case "onsite":
		q, msg = `UPDATE tape_media SET location='offline', updated_at=now() WHERE id=$1 AND target_id=$2`, "The tape is marked back on site; the next inventory finds it in the library."
	case "damaged":
		q, msg = `UPDATE tape_media SET state='damaged', updated_at=now() WHERE id=$1 AND target_id=$2`, "The tape is marked damaged: copies do not use it."
	default:
		redirectErr(w, r, back, errors.New("unknown choice"))
		return
	}
	if _, err := s.store.db.Exec(r.Context(), q, m.ID, t.ID); err != nil {
		s.serverError(w, err)
		return
	}
	s.audit(r, "tape.mark", "tape %s of %s: %s", m.Name(), t.Name, r.FormValue("what"))
	redirectMsg(w, r, back, msg)
}

// handleTapeSettings serves POST /targets/{id}/tape/settings: the pools and
// how many tape sets of each copy job are kept. Keeping fewer sets recycles
// restore points: confirmed like deleting them, and with four-eyes
// approval a second user approves.
func (s *Server) handleTapeSettings(w http.ResponseWriter, r *http.Request, _ string) {
	t, ok := s.tapeTarget(r)
	if !ok {
		http.NotFound(w, r)
		return
	}
	back := tapePagePath(t)
	l := requestLanguage(r)
	keep, err := strconv.Atoi(strings.TrimSpace(r.FormValue("keep_sets")))
	if err != nil {
		redirectErr(w, r, back, fmt.Errorf("keep 1 to %d tape sets", maxTapeKeepSets))
		return
	}
	pools := parseTapePools(r.FormValue("pools"))
	if _, err := checkTapePools(pools); err != nil {
		redirectErr(w, r, back, err)
		return
	}
	if keep < t.TapeKeep() {
		if err := s.confirmIdentity(r); err != nil {
			redirectErr(w, r, back, errors.New(l.T(err.Error())))
			return
		}
		if s.needsApproval(w, r, back, "tape.keep_sets", t.ID, fmt.Sprintf("%s: %d → %d", t.Name, t.TapeKeep(), keep), tapeKeepPayload{Keep: keep, Pools: pools}) {
			return
		}
	}
	if err := s.store.setTapeSettings(r.Context(), t, keep, pools); err != nil {
		redirectErr(w, r, back, err)
		return
	}
	s.audit(r, "tape.settings", "tape target %s: keep %d sets (was %d), pools %s", t.Name, keep, t.TapeKeep(), strings.Join(pools, ", "))
	redirectMsg(w, r, back, "Tape settings saved.")
}

// executeTapeApproval carries out an approved tape request.
func (s *Server) executeTapeApproval(ctx context.Context, a Approval) (bool, error) {
	switch a.Action {
	case "tape.recycle":
		var p tapeRecyclePayload
		if err := json.Unmarshal(a.Payload, &p); err != nil {
			return true, err
		}
		t, err := s.store.GetTarget(ctx, p.Target)
		if err != nil || !t.IsTape() {
			return true, errors.New("the tape target was removed")
		}
		// The tape as the requester saw it: in another set by now (labelled
		// again, written by a new set) it is not recycled (review L2).
		m, err := s.store.tapeMediaByID(ctx, t.ID, p.Media)
		if err != nil {
			return true, errors.New("the tape is no longer in the catalog")
		}
		if m.SetID != p.SetID {
			return true, fmt.Errorf("tape %s is in another tape set now than when recycling it was requested: nothing recycled, request it again", m.Name())
		}
		_, err = s.store.recycleTape(ctx, t, p.Media)
		return true, err
	case "tape.overwrite":
		var p tapeOverwritePayload
		if err := json.Unmarshal(a.Payload, &p); err != nil {
			return true, err
		}
		t, err := s.store.GetTarget(ctx, p.Target)
		if err != nil || !t.IsTape() {
			return true, errors.New("the tape target was removed")
		}
		_, _, err = s.store.queueTapeRun(ctx, t, api.RunTapeLabel, []string{p.Barcode, p.Pool, "", "foreign"})
		return true, err
	case "tape.keep_sets":
		var p tapeKeepPayload
		if err := json.Unmarshal(a.Payload, &p); err != nil {
			return true, err
		}
		t, err := s.store.GetTarget(ctx, a.ObjectID)
		if err != nil || !t.IsTape() {
			return true, errors.New("the tape target was removed")
		}
		return true, s.store.setTapeSettings(ctx, t, p.Keep, p.Pools)
	}
	return false, nil
}

// agentRun is the run {id} of the agent of the request, if it is its own.
func (s *Server) agentRun(r *http.Request) (Run, bool) {
	a := agentFrom(r)
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return Run{}, false
	}
	run, err := s.store.GetRun(r.Context(), id)
	if err != nil || run.AgentID != a.ID {
		return Run{}, false
	}
	return run, true
}

// handleTapeWaitReport serves POST /api/agent/runs/{id}/tape-wait: the run
// waits for a tape (a standalone drive, or no suitable tape in the
// changer). The console shows it and tells the alert channels; the agent
// then polls GET until a user answers.
func (s *Server) handleTapeWaitReport(w http.ResponseWriter, r *http.Request) {
	run, ok := s.agentRun(r)
	if !ok || run.Status != api.StatusRunning {
		writeAPIError(w, http.StatusNotFound, "run not found or not running")
		return
	}
	if run.TargetID == nil || !s.store.isTapeTarget(r.Context(), *run.TargetID) {
		writeAPIError(w, http.StatusBadRequest, "the run does not use a tape target")
		return
	}
	if !s.tapeWaitPosts.allow(run.ID, s.clock()) {
		w.Header().Set("Retry-After", "60")
		writeAPIError(w, http.StatusTooManyRequests, "too many tape-wait reports for this run")
		return
	}
	var tw api.TapeWait
	if err := readJSONMax(r, &tw, maxTapeWaitBody); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid request")
		return
	}
	if err := checkTapeWait(run.ID, tw); err != nil {
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return
	}
	isNew, err := s.store.setTapeWait(r.Context(), run.ID, tw)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "database error")
		return
	}
	if !isNew {
		// The same wait reported again: the alert channels were told once.
		writeJSON(w, http.StatusOK, struct{}{})
		return
	}
	x := TapeWait{Reason: tw.Reason, Pool: tw.Pool, WantUUID: tw.WantUUID, WantBarcode: tw.WantBarcode, WantSeq: tw.WantSeq}
	s.log.Info("run waits for a tape", "run", run.ID, "agent", agentFrom(r).Hostname, "wants", x.TextEN())
	if s.Notifier != nil {
		go func() { // #nosec G118 -- background work that outlives the request on purpose
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			s.Notifier.Pass(ctx, s.clock())
		}()
	}
	writeJSON(w, http.StatusOK, struct{}{})
}

// tapeWaitLimiter caps the tape-wait reports of a run: an agent reports a
// wait once, then again only after a user answered; a run that reports
// over and over would flood the alert channels (review L3).
type tapeWaitLimiter struct {
	mu    sync.Mutex
	posts map[int64][]time.Time
}

const (
	tapeWaitMaxPosts = 20
	tapeWaitWindow   = 10 * time.Minute
)

// allow records a report of run at now and tells whether it is within the
// cap.
func (l *tapeWaitLimiter) allow(run int64, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.posts == nil {
		l.posts = map[int64][]time.Time{}
	}
	keep := func(ts []time.Time) []time.Time {
		return slices.DeleteFunc(ts, func(t time.Time) bool { return now.Sub(t) > tapeWaitWindow })
	}
	if len(l.posts) > 1000 {
		for id, ts := range l.posts {
			if ts = keep(ts); len(ts) == 0 {
				delete(l.posts, id)
			} else {
				l.posts[id] = ts
			}
		}
	}
	ts := keep(l.posts[run])
	if len(ts) >= tapeWaitMaxPosts {
		l.posts[run] = ts
		return false
	}
	l.posts[run] = append(ts, now)
	return true
}

// handleTapeWaitPoll serves GET /api/agent/runs/{id}/tape-wait: {"continue":
// true} once a user inserted the tape, {"cancel": true} when the run was
// cancelled or ended, {} while it waits.
func (s *Server) handleTapeWaitPoll(w http.ResponseWriter, r *http.Request) {
	run, ok := s.agentRun(r)
	if !ok {
		writeAPIError(w, http.StatusNotFound, "run not found")
		return
	}
	writeJSON(w, http.StatusOK, s.store.tapeWaitAnswerOf(r.Context(), run))
}

// handleTapeContinue serves POST /runs/{id}/tape-continue: the tape the
// run waits for is in the drive or the library.
func (s *Server) handleTapeContinue(w http.ResponseWriter, r *http.Request, _ string) {
	id, _ := pathID(r)
	back := fmt.Sprintf("/runs/%d", id)
	if b := r.FormValue("back"); b == "/" {
		back = b
	}
	by := "api"
	if u := currentUser(r); u != nil {
		by = u.Username
	}
	if err := s.store.continueTapeWait(r.Context(), id, by); err != nil {
		redirectErr(w, r, back, err)
		return
	}
	s.audit(r, "run.tape_continue", "run %d: tape inserted, continue", id)
	redirectMsg(w, r, back, "The agent continues with the tape within a few seconds.")
}

// handleTapeDevices serves POST /targets/{id}/tape/devices: new names of
// the drive and the changer, another tape folder while the target has no
// tape sets, or another agent (#124). Another agent gets the target's
// recovery key and the credentials its copy jobs read with: that needs the
// right to change jobs and a confirmation.
func (s *Server) handleTapeDevices(w http.ResponseWriter, r *http.Request, _ string) {
	t, ok := s.tapeTarget(r)
	if !ok {
		http.NotFound(w, r)
		return
	}
	back := tapePagePath(t)
	idx := 0
	if v := strings.TrimSpace(r.FormValue("drive_index")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			redirectErr(w, r, back, errors.New("the drive number in the changer is 0 to 255"))
			return
		}
		idx = n
	}
	gib := defaultTapeBufferGiB
	if v := strings.TrimSpace(r.FormValue("buffer_gib")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			redirectErr(w, r, back, fmt.Errorf("the buffer chunk is 1 to %d GiB", maxTapeBufferGiB))
			return
		}
		gib = n
	}
	d := TapeDevices{BufferDir: strings.TrimSpace(r.FormValue("buffer")), BufferGiB: gib, Drive: r.FormValue("drive"), Changer: r.FormValue("changer"), DriveIndex: idx, MirrorDir: r.FormValue("mirror"), AgentID: formID(r, "agent")}
	moved := ""
	if d.AgentID != 0 && d.AgentID != t.TapeAgentID {
		if u := currentUser(r); u == nil || !u.Can(string(PermJobs)) {
			redirectErr(w, r, back, errors.New("changing the agent also changes the copy jobs: that needs the right to change jobs"))
			return
		}
		if err := s.confirmAdmin(r); err != nil {
			redirectErr(w, r, back, err)
			return
		}
		name := func(id int64) string {
			if a, err := s.store.GetAgent(r.Context(), id); err == nil {
				return a.Hostname
			}
			return "a removed agent"
		}
		moved = fmt.Sprintf("; agent %s (was %s), its copy jobs moved with it", name(d.AgentID), name(t.TapeAgentID))
	}
	if err := s.store.setTapeDevices(r.Context(), t, d); err != nil {
		redirectErr(w, r, back, err)
		return
	}
	s.audit(r, "tape.devices", "tape target %s: drive %s (was %s), changer %s (was %s), drive number %d (was %d), tape folder %q (was %q), buffer folder %q with %d GiB (was %q with %d GiB)%s",
		t.Name, strings.TrimSpace(d.Drive), t.TapeDrive, strings.TrimSpace(d.Changer), t.TapeChanger, d.DriveIndex, t.TapeDriveIndex, strings.TrimSpace(d.MirrorDir), t.TapeMirrorDir,
		d.BufferDir, d.BufferGiB, t.TapeBufferDir, t.TapeBufferGiB, moved)
	if n, err := s.store.GetTarget(r.Context(), t.ID); err == nil {
		t = n // the inventory runs on the agent the drive has now
	}
	if rid, _, err := s.store.queueTapeRun(r.Context(), t, api.RunTapeInventory, nil); err == nil {
		s.audit(r, "tape.inventory", "inventory of the tapes of %s after the device change, run %d", t.Name, rid)
	}
	redirectMsg(w, r, back, "Devices saved. An inventory checks them now.")
}
