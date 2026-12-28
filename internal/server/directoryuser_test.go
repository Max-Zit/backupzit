package server_test

import (
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/server"
)

const (
	bobID  = "0123456789abcde(" // needs escaping in a filter
	bobID2 = "fedcba9876543210"
)

func ldapEnv(t *testing.T) (*env, *fakeLDAP) {
	e, f := setup(t), newFakeLDAP(t)
	if err := e.store.SetSetting(e.ctx, "ldap", f.settings()); err != nil {
		t.Fatal(err)
	}
	return e, f
}

func (e *env) val(t *testing.T, q string, args ...any) string {
	t.Helper()
	var s string
	if err := e.pool.QueryRow(e.ctx, q, args...).Scan(&s); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return s
}

func (e *env) oldLDAPUser(t *testing.T, name string, disabled, twoFactor bool) int64 {
	t.Helper()
	var id int64
	if err := e.pool.QueryRow(e.ctx, `INSERT INTO users(username, password_hash, role, source, disabled, totp_enabled) VALUES($1,'!ldap','admin','ldap',$2,$3) RETURNING id`,
		name, disabled, twoFactor).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// One person is one account, whatever spelling the directory accepts, so
// neither the second factor nor "disabled" can be passed by with another one.
func TestDirectorySpellingsAreOneAccount(t *testing.T) {
	e, f := ldapEnv(t)
	bob := f.add(bobID, "bob", "bob@lab.local", "bob-pw", fakeAdmins)
	for _, name := range []string{"bób", "BOB", "bob@lab.local", "bob", " Bób@lab.local "} {
		if !newClient(t, e).login(name, "bob-pw") {
			t.Fatalf("%q cannot sign in", name)
		}
	}
	if n := e.count(t, `SELECT count(*) FROM users WHERE source='ldap'`); n != 1 {
		t.Fatalf("%d accounts for one person", n)
	}
	if name := e.val(t, `SELECT username FROM users WHERE source='ldap'`); name != "bob" {
		t.Errorf("account named %q, want the name of the directory", name)
	}
	// Renamed in the directory: the same account.
	f.change(func() { bob.attrs["sAMAccountName"], bob.attrs["mail"] = "robert", "robert@lab.local" })
	if !newClient(t, e).login("robert", "bob-pw") || e.count(t, `SELECT count(*) FROM users WHERE source='ldap'`) != 1 {
		t.Error("a rename made another account")
	}
	// Disabled in the console: no spelling gets in.
	if _, err := e.pool.Exec(e.ctx, `UPDATE users SET disabled=true WHERE source='ldap'`); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"robert", "róbert", "robert@lab.local"} {
		if newClient(t, e).login(name, "bob-pw") {
			t.Errorf("%q gets past the disabled account", name)
		}
	}
	if newClient(t, e).login("robert", "wrong") {
		t.Error("wrong password accepted")
	}
}

// Accounts from before 0.84: the strictest one of a person goes on, the
// others are closed with their tokens and requests.
func TestDirectoryDuplicatesAreClosed(t *testing.T) {
	for _, c := range []struct {
		name              string
		firstOff, first2F bool
		secondOff, sec2F  bool
		keep              string
		typed             string
	}{
		{"second factor on the other", false, false, false, true, "bob@lab.local", "bob"},
		{"equal: the oldest", false, false, false, false, "bob", "bob@lab.local"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e, f := ldapEnv(t)
			f.add(bobID, "bob", "bob@lab.local", "bob-pw", fakeAdmins)
			e.oldLDAPUser(t, "bob", c.firstOff, c.first2F)
			e.oldLDAPUser(t, "bob@lab.local", c.secondOff, c.sec2F)
			gone := e.oldLDAPUser(t, "former", false, false)
			for _, n := range []string{"bob", "bob@lab.local"} {
				var id int64
				_ = e.pool.QueryRow(e.ctx, `SELECT id FROM users WHERE username=$1`, n).Scan(&id)
				if _, err := e.store.CreateAPIToken(e.ctx, server.User{ID: id, Username: n, Role: "admin", Source: "ldap"}, "t", "viewer", 30); err != nil {
					t.Fatal(err)
				}
			}
			cl := newClient(t, e)
			_, loc, _ := cl.do("POST", "/login", url.Values{"username": {c.typed}, "password": {"bob-pw"}})
			strict := c.firstOff || c.first2F || c.secondOff || c.sec2F
			if strict == (loc == "/") {
				t.Errorf("signed in: %q", loc)
			}
			if got := e.val(t, `SELECT username FROM users WHERE directory_id<>'' AND directory_id NOT LIKE 'closed:%'`); got != c.keep {
				t.Errorf("kept %s, want %s", got, c.keep)
			}
			if n := e.count(t, `SELECT count(*) FROM users WHERE source='ldap' AND username LIKE 'bob%' AND username<>$1 AND NOT disabled`, c.keep); n != 0 {
				t.Error("the other account is still enabled")
			}
			if n := e.count(t, `SELECT count(*) FROM api_tokens t JOIN users u ON u.id=t.user_id WHERE u.username=$1`, c.keep); n != 2 {
				t.Errorf("%d tokens belong to the kept account, want both", n)
			}
			if n := e.count(t, `SELECT count(*) FROM audit_log WHERE action='user.duplicate'`); n != 1 {
				t.Errorf("%d audit entries", n)
			}
			if n := e.count(t, `SELECT count(*) FROM users WHERE id=$1 AND NOT disabled AND directory_id=''`, gone); n != 1 {
				t.Error("somebody else's account was touched")
			}
		})
	}
}

// One disabled, one not: only an administrator knows which counts. Nobody
// gets in with either, and nothing is changed.
func TestDirectoryDisabledDuplicateIsNotDecided(t *testing.T) {
	e, f := ldapEnv(t)
	f.add(bobID, "bob", "bob@lab.local", "bob-pw", fakeAdmins)
	first := e.oldLDAPUser(t, "bob", false, false)
	second := e.oldLDAPUser(t, "bob@lab.local", true, false)
	for _, name := range []string{"bob", "bob@lab.local"} {
		_, loc, body := newClient(t, e).do("POST", "/login", url.Values{"username": {name}, "password": {"bob-pw"}})
		if loc != "" || !strings.Contains(body, "several accounts") {
			t.Errorf("%s: %q", name, loc)
		}
	}
	if n := e.count(t, `SELECT count(*) FROM users WHERE id=$1 AND NOT disabled OR id=$2 AND disabled`, first, second); n != 2 {
		t.Error("an account was changed")
	}
	if err := e.store.DeleteUser(e.ctx, second); err != nil {
		t.Fatal(err)
	}
	if !newClient(t, e).login("bob", "bob-pw") {
		t.Error("no sign-in after the duplicate was deleted")
	}
	// A name that fits several people is nobody's: jo@lab.local is not given
	// the old account "jo".
	f.add("\x04"+strings.Repeat("\x07", 15), "jo", "jo@lab.local", "jo-pw", fakeViewers)
	f.add("\x05"+strings.Repeat("\x07", 15), "jo", "jo2@lab.local", "jo2-pw", fakeAdmins)
	jo := e.oldLDAPUser(t, "jo", false, false)
	if !newClient(t, e).login("jo@lab.local", "jo-pw") {
		t.Error("jo cannot sign in")
	}
	if n := e.count(t, `SELECT count(*) FROM users WHERE id=$1 AND directory_id=''`, jo); n != 1 {
		t.Error("the account of an unclear owner was given away")
	}
}

// The directory says whose an old account is, not the bare name; a person whose
// directory name is taken here gets an account under the name they typed.
func TestDirectoryNameIsAsked(t *testing.T) {
	e, f := ldapEnv(t)
	ann := f.add(bobID, "asmith", "jsmith", "ann-pw", fakeViewers) // signs in as "jsmith"
	f.add(bobID2, "jsmith2", "jane.smith", "jane-pw", fakeAdmins)
	old := e.oldLDAPUser(t, "jsmith", false, false)
	_ = ann
	if !newClient(t, e).login("jane.smith", "jane-pw") {
		t.Fatal("jane cannot sign in")
	}
	if !newClient(t, e).login("jsmith", "ann-pw") {
		t.Fatal("ann cannot sign in")
	}
	if n := e.count(t, `SELECT count(*) FROM users WHERE id=$1 AND directory_id<>'' AND role='viewer'`, old); n != 1 {
		t.Error("the old account did not go to its owner")
	}
	// A local account has the directory's name of somebody else.
	if _, err := e.store.CreateUser(e.ctx, server.User{Username: "mili", Role: "viewer"}, "local-password-1"); err != nil {
		t.Fatal(err)
	}
	f.add("\x03"+strings.Repeat("\x07", 15), "mili", "mili@lab.local", "dir-pw", fakeViewers)
	if !newClient(t, e).login("mili@lab.local", "dir-pw") {
		t.Error("no account beside the local one of the same name")
	}
}

// A name that belongs to somebody who is still in the directory is not given
// to another person; one who was created anew goes on with the account.
func TestDirectoryNameOfAnotherPerson(t *testing.T) {
	e, f := ldapEnv(t)
	bob := f.add(bobID, "bob", "bob@lab.local", "bob-pw", fakeAdmins)
	if !newClient(t, e).login("bob", "bob-pw") {
		t.Fatal("bob cannot sign in")
	}
	f.change(func() { bob.attrs["sAMAccountName"] = "bob.old"; bob.dn = "cn=bob.old,dc=lab" })
	f.add(bobID2, "bob", "bob2@lab.local", "new-pw", fakeViewers)
	_, _, body := newClient(t, e).do("POST", "/login", url.Values{"username": {"bob"}, "password": {"new-pw"}})
	if !strings.Contains(body, "belongs to another person") {
		t.Errorf("another person got the account of bob: %.300s", body)
	}
	f.remove(bob)
	if _, err := e.pool.Exec(e.ctx, `UPDATE users SET totp_enabled=true WHERE source='ldap'`); err != nil {
		t.Fatal(err)
	}
	if _, loc, _ := newClient(t, e).do("POST", "/login", url.Values{"username": {"bob"}, "password": {"new-pw"}}); !strings.HasPrefix(loc, "/login/2fa") {
		t.Errorf("the account created anew lost its second factor: %s", loc)
	}
	// A local account is never taken over.
	f.add("aaaaaaaaaaaaaaaa", "admin", "boss@lab.local", "boss-pw", fakeAdmins)
	if !newClient(t, e).login("boss@lab.local", "boss-pw") {
		t.Error("no account beside the local one")
	}
	if n := e.count(t, `SELECT count(*) FROM users WHERE username='admin' AND source='local' AND directory_id=''`); n != 1 {
		t.Error("a directory user got the local account admin")
	}
}

// The directory's answer counts in open sessions and confirmations too.
func TestDirectoryRoleInOpenSession(t *testing.T) {
	e, f := ldapEnv(t)
	bob := f.add(bobID, "bob", "bob@lab.local", "bob-pw", fakeAdmins)
	cl := newClient(t, e)
	if !cl.login("bob@lab.local", "bob-pw") {
		t.Fatal("sign-in")
	}
	create := func(name, pw string) string {
		_, loc, _ := cl.do("POST", "/users", url.Values{"reauth_password": {pw}, "username": {name}, "role": {"viewer"}, "password": {"correct-horse-9"}, "password2": {"correct-horse-9"}})
		return loc
	}
	if loc := create("v1", "bob-pw"); !strings.Contains(loc, "msg=") {
		t.Fatalf("confirm with the directory password: %s", loc)
	}
	if loc := create("v2", "wrong"); !strings.Contains(loc, "err=") {
		t.Fatal("wrong password confirmed")
	}
	f.change(func() { f.down = true })
	e.srv.ForgetLDAPTokenChecks()
	if code, _, _ := cl.do("GET", "/users", nil); code != 200 {
		t.Errorf("a directory that is down signed the user out: %d", code)
	}
	f.change(func() { f.down = false; f.groups[fakeAdmins] = nil; f.groups[fakeViewers] = []string{bob.dn} })
	e.srv.ForgetLDAPTokenChecks()
	if code, _, _ := cl.do("GET", "/users", nil); code != 403 {
		t.Errorf("no administrator any more, users page: %d", code)
	}
	if code, _, _ := cl.do("GET", "/", nil); code != 200 {
		t.Errorf("viewer, dashboard: %d", code)
	}
	f.remove(bob)
	e.srv.ForgetLDAPTokenChecks()
	if _, loc, _ := cl.do("GET", "/", nil); !strings.HasPrefix(loc, "/login") {
		t.Errorf("removed from the directory, still in: %s", loc)
	}
}

// A new password ends the sign-in that waits for the second factor, the
// sessions and the tokens, and the approver of more rights sees who set it.
func TestPasswordSetByAdministrator(t *testing.T) {
	e := setup(t)
	admin, second := newClient(t, e), newClient(t, e)
	admin.login("admin", "admin-pass-123")
	id, err := e.store.CreateUser(e.ctx, server.User{Username: "vera", Role: "viewer"}, "vera-password-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.CreateUser(e.ctx, server.User{Username: "admin2", Role: "admin"}, "second-pass-12"); err != nil {
		t.Fatal(err)
	}
	second.login("admin2", "second-pass-12")
	if _, err := e.pool.Exec(e.ctx, `UPDATE users SET totp_enabled=true WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	vera := newClient(t, e)
	if _, loc, _ := vera.do("POST", "/login", url.Values{"username": {"vera"}, "password": {"vera-password-1"}}); !strings.HasPrefix(loc, "/login/2fa") {
		t.Fatalf("second factor not asked: %s", loc)
	}
	if code, _, _ := vera.do("GET", "/login/2fa", nil); code != 200 {
		t.Fatalf("second factor page: %d", code)
	}
	reset := url.Values{"password": {"set-by-admin-1"}, "password2": {"set-by-admin-1"}, "reauth_password": {"admin-pass-123"}}
	if _, loc, _ := admin.do("POST", fmt.Sprintf("/users/%d/password", id), reset); !strings.Contains(loc, "msg=") {
		t.Fatalf("reset: %s", loc)
	}
	if code, _, _ := vera.do("GET", "/login/2fa", nil); code == 200 {
		t.Error("the sign-in with the old password goes on after the reset")
	}

	if err := e.store.SetSetting(e.ctx, "four_eyes", true); err != nil {
		t.Fatal(err)
	}
	promote := func() string {
		_, loc, _ := admin.do("POST", fmt.Sprintf("/users/%d", id), url.Values{"role": {"operator"}, "reauth_password": {"admin-pass-123"}})
		return loc
	}
	if loc := promote(); !strings.Contains(loc, "Waiting") {
		t.Fatalf("promotion: %s", loc)
	}
	if _, _, body := second.do("GET", "/approvals", nil); !strings.Contains(body, "The password of this account was set by admin") {
		t.Error("the approver is not told who set the password")
	}
	// Set again after the request: what the approver saw no longer holds.
	if _, loc, _ := admin.do("POST", fmt.Sprintf("/users/%d/password", id), reset); !strings.Contains(loc, "msg=") {
		t.Fatalf("second reset: %s", loc)
	}
	aid := e.val(t, `SELECT id::text FROM approvals WHERE status='pending'`)
	second.do("POST", "/approvals/"+aid+"/approve", url.Values{})
	if r := e.val(t, `SELECT role FROM users WHERE id=$1`, id); r != "viewer" {
		t.Errorf("promoted although the password was set after the request: %s", r)
	}
	// Changed by the account itself: that may have been the administrator.
	if err := e.store.SetUserPassword(e.ctx, id, "chosen-by-vera-1"); err != nil {
		t.Fatal(err)
	}
	if loc := promote(); !strings.Contains(loc, "Waiting") {
		t.Fatalf("promotion: %s", loc)
	}
	if _, _, body := second.do("GET", "/approvals", nil); !strings.Contains(body, "The password of this account was set by admin") || !strings.Contains(body, "changed from the account itself") {
		t.Error("the approver is not told about both changes")
	}
}

// Deleting a user, resetting a second factor and SSH need a confirmation.
func TestSensitiveChangesAreConfirmed(t *testing.T) {
	e := setup(t)
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	id, err := e.store.CreateUser(e.ctx, server.User{Username: "vera", Role: "viewer"}, "vera-password-1")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{fmt.Sprintf("/users/%d/delete", id), fmt.Sprintf("/users/%d/2fa-reset", id), "/settings/ssh"} {
		_, loc, _ := admin.do("POST", p, url.Values{"unconfirmed": {"1"}, "port": {"22"}})
		if !strings.Contains(loc, "Enter+your+password+to+confirm") {
			t.Errorf("%s without a confirmation: %s", p, loc)
		}
	}
	if e.count(t, `SELECT count(*) FROM users WHERE id=$1`, id) != 1 {
		t.Error("deleted")
	}
}

// Setting the password on the command line revokes the API tokens too.
func TestCommandLinePasswordRevokesTokens(t *testing.T) {
	e := setup(t)
	u, err := e.store.GetUser(e.ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.CreateAPIToken(e.ctx, u, "t", "admin", 30); err != nil {
		t.Fatal(err)
	}
	if err := e.store.SetPassword(e.ctx, "admin", "another-pass-1"); err != nil {
		t.Fatal(err)
	}
	if n := e.count(t, `SELECT count(*) FROM api_tokens`); n != 0 {
		t.Errorf("%d tokens left", n)
	}
}
