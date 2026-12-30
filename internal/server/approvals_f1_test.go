package server_test

import (
	"fmt"
	"net/url"
	"strings"
	"testing"
)

// 0.78 F1 (A2, A3): an old "more rights" request does not re-enable a user
// who was disabled meanwhile, and the requests of a user who is disabled or
// deleted can no longer be approved.
func TestFourEyesStaleUserRequests(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	const pw = "correct-horse-9"
	for _, u := range [][2]string{{"admin2", "admin"}, {"admin3", "admin"}, {"bob", "viewer"}, {"op1", "operator"}} {
		if _, loc, _ := admin.do("POST", "/users", url.Values{"reauth_password": {"admin-pass-123"}, "username": {u[0]}, "role": {u[1]}, "password": {pw}, "password2": {pw}}); !strings.Contains(loc, "msg=") {
			t.Fatalf("create %s: %s", u[0], loc)
		}
	}
	if _, loc, _ := admin.do("POST", "/settings/four-eyes", url.Values{"four_eyes": {"on"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("turn on: %s", loc)
	}
	userID := func(name string) int64 {
		users, _ := e.store.ListUsers(ctx)
		for _, u := range users {
			if u.Username == name {
				return u.ID
			}
		}
		return 0
	}
	pending := func() int64 {
		var id int64
		e.pool.QueryRow(ctx, `SELECT id FROM approvals WHERE status='pending' ORDER BY id DESC LIMIT 1`).Scan(&id)
		return id
	}
	status := func(id int64) string {
		var s string
		e.pool.QueryRow(ctx, `SELECT status FROM approvals WHERE id=$1`, id).Scan(&s)
		return s
	}
	admin2 := newClient(t, e)
	admin2.login("admin2", pw)

	// A2: bob → Backup operator waits; bob is disabled meanwhile; the
	// approval must not enable him again.
	bob := userID("bob")
	_, loc, _ := admin.do("POST", fmt.Sprintf("/users/%d", bob), url.Values{"role": {"operator"}, "reauth_password": {"admin-pass-123"}})
	if !strings.Contains(loc, "msg=Waiting") {
		t.Fatalf("role change not held: %s", loc)
	}
	roleReq := pending()
	if _, loc, _ := admin.do("POST", fmt.Sprintf("/users/%d", bob), url.Values{"role": {"viewer"}, "disabled": {"on"}, "reauth_password": {"admin-pass-123"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("disable bob: %s", loc)
	}
	// X9: the fixed text alone, so that the page translates it.
	if _, loc, _ := admin2.do("POST", fmt.Sprintf("/approvals/%d/approve", roleReq), url.Values{}); !strings.Contains(loc, "err="+url.QueryEscape("the user was changed after the request; request the change again")+"&") {
		t.Fatalf("stale role request approved: %s", loc)
	}
	if u, _ := e.store.GetUser(ctx, bob); !u.Disabled || u.Role != "viewer" {
		t.Fatalf("bob re-enabled by an old request: disabled %v role %s", u.Disabled, u.Role)
	}

	// A3: admin3 asks to turn four-eyes off and is disabled: the request
	// is cancelled.
	admin3 := newClient(t, e)
	admin3.login("admin3", pw)
	if _, loc, _ := admin3.do("POST", "/settings/four-eyes", url.Values{}); !strings.Contains(loc, "msg=Waiting") {
		t.Fatalf("four-eyes off not held: %s", loc)
	}
	offReq := pending()
	if _, loc, _ := admin.do("POST", fmt.Sprintf("/users/%d", userID("admin3")), url.Values{"role": {"admin"}, "disabled": {"on"}, "reauth_password": {"admin-pass-123"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("disable admin3: %s", loc)
	}
	if s := status(offReq); s != "cancelled" {
		t.Fatalf("request of a disabled user is %s", s)
	}
	if _, loc, _ := admin2.do("POST", fmt.Sprintf("/approvals/%d/approve", offReq), url.Values{}); !strings.Contains(loc, "err=") {
		t.Fatalf("request of a disabled user approved: %s", loc)
	}
	if _, _, body := admin2.do("GET", "/approvals", nil); !strings.Contains(body, "The requester was disabled or deleted.") {
		t.Error("the approvals page does not say why the request was cancelled")
	}

	// Deleting a user cancels the user's requests too.
	if _, err := e.pool.Exec(ctx, `INSERT INTO approvals(action, object_id, object_name, requested_by) VALUES('agent.delete', 77, 'pc', 'OP1')`); err != nil {
		t.Fatal(err)
	}
	delReq := pending()
	if err := e.store.DeleteUser(ctx, userID("op1")); err != nil {
		t.Fatal(err)
	}
	if s := status(delReq); s != "cancelled" {
		t.Fatalf("request of a deleted user is %s", s)
	}
	// A request whose requester is gone is refused even if it is still
	// pending (e.g. a request recorded before the update).
	if _, err := e.pool.Exec(ctx, `INSERT INTO approvals(action, object_id, object_name, requested_by) VALUES('agent.delete', 78, 'pc2', 'ghost')`); err != nil {
		t.Fatal(err)
	}
	ghostReq := pending()
	if _, loc, _ := admin2.do("POST", fmt.Sprintf("/approvals/%d/approve", ghostReq), url.Values{}); !strings.Contains(loc, "err=") || status(ghostReq) != "pending" {
		t.Fatalf("request of an unknown user approved: %s (%s)", loc, status(ghostReq))
	}
}
