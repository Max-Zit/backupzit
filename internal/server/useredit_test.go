package server_test

import (
	"fmt"
	"net/url"
	"strings"
	"testing"
)

// Shutting another administrator out, lowering their role and changing an
// e-mail address need the password, as deleting the account does.
func TestUserChangesAreConfirmed(t *testing.T) {
	e := setup(t)
	bob := addUser(t, e, "bob", "admin")
	if _, err := e.pool.Exec(e.ctx, `UPDATE users SET email='bob@example.com', display_name='Bob' WHERE id=$1`, bob); err != nil {
		t.Fatal(err)
	}
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	state := func() string {
		return e.val(t, `SELECT role || ' ' || email || ' ' || disabled || ' ' || display_name FROM users WHERE id=$1`, bob)
	}
	post := func(form url.Values) string {
		t.Helper()
		_, loc, _ := admin.do("POST", fmt.Sprintf("/users/%d", bob), form)
		return unflash(loc)
	}
	if _, _, page := admin.do("GET", fmt.Sprintf("/users/%d", bob), nil); !strings.Contains(page, "needed to change the role, the email address") {
		t.Error("the page does not ask for the password")
	}
	before := state()
	for _, c := range []struct {
		what string
		form url.Values
		want string
	}{
		{"another address", url.Values{"display_name": {"Bob"}, "role": {"admin"}, "email": {"thief@example.com"}}, "admin thief@example.com false Bob"},
		{"a lower role", url.Values{"display_name": {"Bob"}, "role": {"viewer"}, "email": {"bob@example.com"}}, "viewer bob@example.com false Bob"},
		{"disabled", url.Values{"display_name": {"Bob"}, "role": {"admin"}, "email": {"bob@example.com"}, "disabled": {"on"}}, "admin bob@example.com true Bob"},
	} {
		if msg := post(c.form); !strings.Contains(msg, "Enter your password") || state() != before {
			t.Errorf("%s without the password: %s, now %s", c.what, msg, state())
		}
		c.form.Set("reauth_password", "admin-pass-123")
		if msg := post(c.form); !strings.Contains(msg, "User saved") || state() != c.want {
			t.Errorf("%s with the password: %s, now %s", c.what, msg, state())
		}
		if _, err := e.pool.Exec(e.ctx, `UPDATE users SET role='admin', email='bob@example.com', disabled=false WHERE id=$1`, bob); err != nil {
			t.Fatal(err)
		}
	}
	// A new name alone asks for nothing.
	if msg := post(url.Values{"display_name": {"Robert"}, "role": {"admin"}, "email": {" bob@example.com "}}); !strings.Contains(msg, "User saved") {
		t.Errorf("new name: %s", msg)
	}
	if d := e.val(t, `SELECT string_agg(detail, ' ') FROM audit_log WHERE action='user.update'`); !strings.Contains(d, `email "bob@example.com"→"thief@example.com"`) {
		t.Errorf("audit log: %s", d)
	}
}
