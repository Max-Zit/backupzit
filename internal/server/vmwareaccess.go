package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/max-zit/backupzit/internal/api"
)

// The user and password of an ESXi host or vCenter change, for example because
// the password expired. Until 0.89 the host had to be removed and added again,
// which deletes its jobs and starts a new repository. The address and the pinned
// certificate stay, so the password goes only where it went before.

// handleVMwareAccessPage serves GET /vmware/{id}/access.
func (s *Server) handleVMwareAccessPage(w http.ResponseWriter, r *http.Request, user string) {
	id, _ := pathID(r)
	h, err := s.store.GetVMwareHost(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	s.render(w, r, "vmware_access", pageData{Title: "Change credentials", Nav: "agents", User: user, Data: map[string]any{"Host": h}})
}

// handleVMwareAccess serves POST /vmware/{id}/access.
func (s *Server) handleVMwareAccess(w http.ResponseWriter, r *http.Request, _ string) {
	const list = "/agents#vmware"
	id, _ := pathID(r)
	back := fmt.Sprintf("/vmware/%d/access", id)
	old, err := s.store.GetVMwareHost(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := s.confirmAdmin(r); err != nil {
		redirectErr(w, r, back, err)
		return
	}
	l := requestLanguage(r)
	h, changed := old, []string{}
	if u := strings.TrimSpace(r.FormValue("username")); u != "" && u != old.Username {
		h.Username, changed = u, append(changed, "user")
	}
	if p := r.FormValue("password"); p != "" && p != old.Password {
		h.Password, changed = p, append(changed, "password")
	}
	if len(changed) == 0 {
		redirectMsg(w, r, back, l.T("Nothing changed: the fields were empty or the same as before."))
		return
	}
	// Checked before it is saved: wrong data never replaces working data.
	if !h.ViaProxy {
		if _, _, _, err := probeVMware(r.Context(), h); err != nil {
			redirectErr(w, r, back, fmt.Errorf("%s %w", l.T("Not saved: the host cannot be reached with the new credentials."), err))
			return
		}
	} else if _, err := s.store.probeAgent(r.Context(), h); err != nil {
		redirectErr(w, r, back, err)
		return
	}
	if err := s.store.changeVMwareAccess(r.Context(), old, h); err != nil {
		redirectErr(w, r, back, err)
		return
	}
	note := ""
	if h.ViaProxy {
		// Only the proxy reaches the host, and it gets the credentials from
		// the stored host: it checks them now, and wrong ones are taken back.
		ok, err := s.checkVMwareAccess(r.Context(), h)
		if err != nil {
			if rerr := s.store.changeVMwareAccess(context.WithoutCancel(r.Context()), h, old); rerr != nil {
				s.log.Error("VMware host: put the earlier credentials back", "host", h.Name, "err", rerr)
				s.audit(r, "vmware.access", "%s: changed %s; the check failed", h.Name, strings.Join(changed, ", "))
				redirectErr(w, r, back, err)
				return
			}
			_, _ = s.store.queueVMwareProbe(context.WithoutCancel(r.Context()), old, "manual")
			redirectErr(w, r, back, fmt.Errorf("%s %w", l.T("Not saved: the host cannot be reached with the new credentials."), err))
			return
		}
		if !ok {
			note = " " + l.T("The proxy agent checks them as soon as it is free; an error shows in the host's row.")
		}
	} else if err := s.store.RefreshVMwareHost(r.Context(), h); err != nil {
		s.log.Warn("VMware host: refresh after new credentials", "host", h.Name, "err", err)
	}
	s.audit(r, "vmware.access", "%s: changed %s", h.Name, strings.Join(changed, ", "))
	redirectMsg(w, r, list, l.T("Credentials of %s saved; backups and restores use them from their next run.", h.Name)+note)
}

// checkVMwareAccess lets the proxy agent of h sign in with the stored
// credentials. ok is false when it has not answered yet; err is why the host
// refused.
func (s *Server) checkVMwareAccess(ctx context.Context, h VMwareHost) (ok bool, err error) {
	id, err := s.store.queueVMwareProbe(ctx, h, "manual")
	if errors.Is(err, errProbeQueued) {
		return false, nil // maybe with the credentials from before: says nothing
	}
	if err != nil {
		return false, err
	}
	run, done := s.store.waitProbe(ctx, id, 25*time.Second)
	if !done {
		return false, nil
	}
	if run.Status != api.StatusSuccess {
		return false, errors.New(run.Message)
	}
	return true, nil
}

// changeVMwareAccess stores the user and password of to, unless they are no
// longer the ones of from.
func (s *Store) changeVMwareAccess(ctx context.Context, from, to VMwareHost) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var user, sealed, address, thumbprint string
	if err := tx.QueryRow(ctx, `SELECT username, password, address, thumbprint FROM vmware_hosts WHERE id=$1 FOR UPDATE`, from.ID).Scan(&user, &sealed, &address, &thumbprint); err != nil {
		return err
	}
	password := sealed
	if s.box != nil {
		if password, err = s.box.open(ctxVMware, sealed); err != nil {
			return err
		}
	}
	if user != from.Username || password != from.Password || address != from.Address || thumbprint != from.Thumbprint && from.Thumbprint != "" {
		return errVMwareChanged
	}
	if _, err := tx.Exec(ctx, `UPDATE vmware_hosts SET username=$2, password=$3, last_error='' WHERE id=$1`, from.ID, to.Username, s.seal(ctxVMware, to.Password)); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
