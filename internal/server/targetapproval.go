package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
)

// targetRequest is the payload of a storage.create request: what the
// approver sees, and the whole target sealed with the secrets key, as it
// holds access data and maybe a recovery key.
type targetRequest struct {
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	URL       string `json:"url"`
	Encrypted bool   `json:"encrypted"`
	Sealed    string `json:"sealed,omitempty"`
}

func requestOfTarget(t Target) targetRequest {
	return targetRequest{Name: t.Name, Kind: t.Kind, URL: t.URL, Encrypted: t.Encrypted}
}

// targetNeedsApproval records the request to add the checked target t when
// four-eyes approval is on, and tells whether the handler stops.
func (s *Server) targetNeedsApproval(w http.ResponseWriter, r *http.Request, t Target) bool {
	if !s.store.fourEyes(r.Context()) {
		return false
	}
	var exists bool
	if err := s.store.db.QueryRow(r.Context(), `SELECT EXISTS(SELECT 1 FROM storage_targets WHERE name=$1)`, t.Name).Scan(&exists); err != nil {
		s.serverError(w, err)
		return true
	}
	if exists {
		redirectErr(w, r, "/targets/new", errTargetExists)
		return true
	}
	p := requestOfTarget(t)
	sealed, err := s.store.sealPayload(t)
	if err != nil {
		s.serverError(w, err)
		return true
	}
	p.Sealed = sealed.Sealed
	return s.needsApproval(w, r, "/targets", "storage.create", 0, t.Name, p)
}

// executeTargetCreate adds the approved storage target.
func (s *Server) executeTargetCreate(ctx context.Context, a Approval) error {
	var p targetRequest
	if err := json.Unmarshal(a.Payload, &p); err != nil {
		return err
	}
	var t Target
	if err := s.store.openPayload(a.Payload, &t); err != nil {
		return err
	}
	// What is added is what the approver saw.
	p.Sealed = ""
	if requestOfTarget(t) != p {
		return errors.New("the request does not match the storage target it holds")
	}
	_, err := s.store.CreateTarget(ctx, t)
	return err
}

// StorageRequest is the target of a storage.create request for the page
// Approvals, without its secrets (nil for other requests).
func (a Approval) StorageRequest() *targetRequest {
	if a.Action != "storage.create" {
		return nil
	}
	var p targetRequest
	if json.Unmarshal(a.Payload, &p) != nil {
		return nil
	}
	p.Sealed = ""
	return &p
}
