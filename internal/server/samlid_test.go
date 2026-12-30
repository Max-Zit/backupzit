package server_test

import (
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/crewjam/saml"
)

// A SAML account belongs to the persistent NameID of the person when the
// provider sends one: a rename keeps the account, somebody new with an old name
// does not get it.
func TestSAMLPersistentNameID(t *testing.T) {
	e := setup(t)
	idp := newT1IdP(t, e)
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	if _, loc, _ := admin.do("POST", "/settings/sso", url.Values{"reauth_password": {"admin-pass-123"}, "protocol": {"saml"},
		"metadata_xml": {idp.metadataXML()}, "default_role": {"viewer"}, "username_claim": {"uid"}}); !strings.Contains(loc, "msg=") {
		t.Fatalf("save SAML: %s", loc)
	}
	idp.loadSP(admin)
	signIn := func(name, id string) (*client, bool) {
		t.Helper()
		s := &saml.Session{ID: "s1", NameID: name, UserName: name, CreateTime: time.Now(), ExpireTime: time.Now().Add(time.Hour)}
		if id != "" {
			s.NameID, s.NameIDFormat = id, string(saml.PersistentNameIDFormat)
		}
		c := newClient(t, e)
		doc, relay := idp.answer(c, s, nil)
		return c, idp.post(c, doc, relay) != ""
	}
	accounts := func() int { return e.count(t, `SELECT count(*) FROM users WHERE source='sso'`) }
	linked := func() string { return e.val(t, `SELECT directory_id FROM users WHERE username='alice'`) }

	// An account from before, known by its name, with a session that is open.
	old, ok := signIn("alice", "")
	if !ok || linked() != "saml:alice" {
		t.Fatalf("sign-in without a persistent NameID: %v, %s", ok, linked())
	}
	// Its confirmation with the persistent NameID links it.
	idp.start = "/account/confirm"
	doc, relay := idp.answer(old, &saml.Session{ID: "s2", NameID: "P-1", NameIDFormat: string(saml.PersistentNameIDFormat), UserName: "alice", CreateTime: time.Now(), ExpireTime: time.Now().Add(time.Hour)}, nil)
	if idp.post(old, doc, relay) == "" {
		t.Error("the open session of an account from before cannot be confirmed")
	}
	idp.start = ""
	if id := linked(); !strings.HasPrefix(id, "samlid:") || !strings.HasSuffix(id, ":P-1") || accounts() != 1 {
		t.Fatalf("not linked to the persistent NameID: %s, %d accounts", id, accounts())
	}
	if _, ok := signIn("alina", "P-1"); !ok || accounts() != 1 {
		t.Errorf("a rename made another account (%v, %d)", ok, accounts())
	}
	if _, ok := signIn("alice", "P-2"); ok {
		t.Error("a new person with the old name got the account")
	}
	if _, ok := signIn("alice", ""); ok {
		t.Error("the bare name got the account of a persistent NameID")
	}
	if _, ok := signIn("victim", "P-2"); !ok || accounts() != 2 {
		t.Errorf("another person: %v, %d accounts", ok, accounts())
	}
}
