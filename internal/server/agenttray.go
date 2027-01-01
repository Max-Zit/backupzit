package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
)

// The Windows tray icon (#146): the console's choice per agent goes out with
// every poll; the agent writes it where the tray apps read it. New Windows
// agents hide it when settingNewAgentsHideTray is on.
const settingNewAgentsHideTray = "new_agents_hide_tray"

// newAgentsHideTray reports whether new Windows agents hide their tray icon.
func (s *Store) newAgentsHideTray(ctx context.Context) bool {
	var on bool
	_ = s.GetSetting(ctx, settingNewAgentsHideTray, &on)
	return on
}

// SetAgentHideTray sets the console's choice for the agent's tray icon; nil
// leaves it to the installation (HIDETRAY).
func (s *Store) SetAgentHideTray(ctx context.Context, id int64, hide *bool) error {
	ct, err := s.db.Exec(ctx, `UPDATE agents SET hide_tray=$2 WHERE id=$1 AND removed_at IS NULL`, id, hide)
	if err == nil && ct.RowsAffected() == 0 {
		err = ErrNotFound
	}
	return err
}

// TrayChoice is the agent's tray setting for the page: "installed" (as the
// installation set it), "show" or "hide".
func (a Agent) TrayChoice() string {
	switch {
	case a.HideTray == nil:
		return "installed"
	case *a.HideTray:
		return "hide"
	}
	return "show"
}

// TrayState is what the agent reports: "hidden", "shown", or "" when it
// does not report it (agents before 0.72).
func (a Agent) TrayState() string {
	switch {
	case a.TrayHidden == nil:
		return ""
	case *a.TrayHidden:
		return "hidden"
	}
	return "shown"
}

// trayChoiceText is a choice for the audit log.
func trayChoiceText(hide *bool) string {
	switch {
	case hide == nil:
		return "as installed"
	case *hide:
		return "hidden"
	}
	return "shown"
}

// handleAgentTray serves POST /agents/{id}/tray.
func (s *Server) handleAgentTray(w http.ResponseWriter, r *http.Request, _ string) {
	id, err := pathID(r)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	back := fmt.Sprintf("/agents/%d#tray", id)
	a, err := s.store.GetAgent(r.Context(), id)
	if errors.Is(err, ErrNotFound) {
		http.NotFound(w, r)
		return
	} else if err != nil {
		s.serverError(w, err)
		return
	}
	if !a.IsWindows() || a.Recovery {
		redirectErr(w, r, back, errors.New("Only Windows agents have a tray icon."))
		return
	}
	var hide *bool
	switch r.FormValue("tray") {
	case "installed":
	case "show":
		hide = new(false)
	case "hide":
		hide = new(true)
	default:
		redirectErr(w, r, back, errors.New("Choose how the tray icon is shown."))
		return
	}
	if err := s.store.SetAgentHideTray(r.Context(), id, hide); err != nil {
		redirectErr(w, r, back, err)
		return
	}
	if a.TrayChoice() != (Agent{HideTray: hide}).TrayChoice() {
		s.audit(r, "agent.tray", "agent %d (%s): tray icon %s → %s", a.ID, a.Hostname, trayChoiceText(a.HideTray), trayChoiceText(hide))
	}
	redirectMsg(w, r, back, "Saved.")
}

// handleNewAgentsTray serves POST /agents/tray-default: whether new Windows
// agents hide their tray icon.
func (s *Server) handleNewAgentsTray(w http.ResponseWriter, r *http.Request, _ string) {
	on := r.FormValue("hide_tray") == "1"
	if was := s.store.newAgentsHideTray(r.Context()); was != on {
		if err := s.store.SetSetting(r.Context(), settingNewAgentsHideTray, on); err != nil {
			s.serverError(w, err)
			return
		}
		s.audit(r, "agent.tray_default", "new Windows agents: tray icon %s", map[bool]string{true: "hidden", false: "as installed"}[on])
	}
	redirectMsg(w, r, "/agents/new#tray-default", "Saved.")
}
