package server_test

import (
	"crypto/tls"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	ber "github.com/go-asn1-ber/asn1-ber"
	"github.com/go-ldap/ldap/v3"

	"github.com/max-zit/backupzit/internal/server"
)

// fakeLDAP is a small directory with the behaviour of Active Directory that
// matters here: it compares names without accents and without case.
type fakeLDAP struct {
	mu      sync.Mutex
	entries []*fakeEntry
	groups  map[string][]string // group DN -> member DNs
	down    bool
	url, fp string
}

type fakeEntry struct {
	dn, password string
	attrs        map[string]string
}

const (
	fakeService = "cn=svc,dc=lab"
	fakeAdmins  = "cn=admins,dc=lab"
	fakeViewers = "cn=viewers,dc=lab"
)

func newFakeLDAP(t *testing.T) *fakeLDAP {
	t.Helper()
	cert, err := server.LoadOrCreateCert(filepath.Join(t.TempDir(), "ldap"), []string{"127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	f := &fakeLDAP{url: "ldaps://" + ln.Addr().String(), fp: server.CertFingerprint(cert), groups: map[string][]string{fakeAdmins: nil, fakeViewers: nil}}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serve(c)
		}
	}()
	return f
}

func (f *fakeLDAP) settings() server.LDAPSettings {
	return server.LDAPSettings{Enabled: true, URL: f.url, Fingerprint: f.fp, BindDN: fakeService, BindPassword: "svc", BaseDN: "dc=lab",
		UserFilter: "(&(objectClass=user)(|(sAMAccountName={username})(mail={username})))", AdminGroup: fakeAdmins, ViewerGroup: fakeViewers}
}

// add creates a person; guid is 16 characters.
func (f *fakeLDAP) add(guid, login, mail, password, group string) *fakeEntry {
	f.mu.Lock()
	defer f.mu.Unlock()
	e := &fakeEntry{dn: "cn=" + login + ",dc=lab", password: password,
		attrs: map[string]string{"objectClass": "user", "sAMAccountName": login, "mail": mail, "objectGUID": guid, "cn": login}}
	f.entries = append(f.entries, e)
	f.groups[group] = append(f.groups[group], e.dn)
	return e
}

func (f *fakeLDAP) change(fn func()) { f.mu.Lock(); defer f.mu.Unlock(); fn() }

func (f *fakeLDAP) remove(e *fakeEntry) {
	f.change(func() {
		for i, x := range f.entries {
			if x == e {
				f.entries = append(f.entries[:i:i], f.entries[i+1:]...)
				return
			}
		}
	})
}

func fold(s string) string {
	return strings.NewReplacer("ó", "o", "ò", "o", "á", "a").Replace(strings.ToLower(s))
}

func (e *fakeEntry) matches(p *ber.Packet) bool {
	str := func(i int) string { return ber.DecodeString(p.Children[i].Data.Bytes()) }
	get := func(name string) (string, bool) {
		for k, v := range e.attrs {
			if strings.EqualFold(k, name) {
				return v, true
			}
		}
		return "", false
	}
	switch p.Tag {
	case ldap.FilterAnd:
		for _, c := range p.Children {
			if !e.matches(c) {
				return false
			}
		}
		return true
	case ldap.FilterOr:
		for _, c := range p.Children {
			if e.matches(c) {
				return true
			}
		}
		return false
	case ldap.FilterEqualityMatch:
		v, ok := get(str(0))
		return ok && fold(v) == fold(str(1))
	case ldap.FilterPresent:
		name := ber.DecodeString(p.Data.Bytes())
		_, ok := get(name)
		return ok || strings.EqualFold(name, "objectClass")
	}
	return false
}

func (f *fakeLDAP) serve(c net.Conn) {
	defer c.Close()
	for {
		p, err := ber.ReadPacket(c)
		if err != nil || len(p.Children) < 2 {
			return
		}
		f.mu.Lock()
		if f.down {
			f.mu.Unlock()
			return
		}
		id, op := p.Children[0].Value.(int64), p.Children[1]
		reply := func(tag ber.Tag, code int64) *ber.Packet {
			r := ber.Encode(ber.ClassApplication, ber.TypeConstructed, tag, nil, "")
			r.AppendChild(ber.NewInteger(ber.ClassUniversal, ber.TypePrimitive, ber.TagEnumerated, code, ""))
			r.AppendChild(ber.NewString(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, "", ""))
			r.AppendChild(ber.NewString(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, "", ""))
			return r
		}
		var out []*ber.Packet
		switch op.Tag {
		case ldap.ApplicationBindRequest:
			dn, pw := op.Children[1].Value.(string), ber.DecodeString(op.Children[2].Data.Bytes())
			code := int64(ldap.LDAPResultInvalidCredentials)
			if dn == fakeService && pw == "svc" {
				code = 0
			}
			for _, e := range f.entries {
				if e.dn == dn && e.password == pw {
					code = 0
				}
			}
			out = append(out, reply(ldap.ApplicationBindResponse, code))
		case ldap.ApplicationSearchRequest:
			base, filter := op.Children[0].Value.(string), op.Children[6]
			var found []*fakeEntry
			if members, ok := f.groups[base]; ok {
				for _, m := range members {
					if (&fakeEntry{attrs: map[string]string{"member": m}}).matches(filter) {
						found = append(found, &fakeEntry{dn: base})
						break
					}
				}
			} else {
				for _, e := range f.entries {
					if e.matches(filter) {
						found = append(found, e)
					}
				}
			}
			for _, e := range found {
				r := ber.Encode(ber.ClassApplication, ber.TypeConstructed, ldap.ApplicationSearchResultEntry, nil, "")
				r.AppendChild(ber.NewString(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, e.dn, ""))
				attrs := ber.NewSequence("")
				for k, v := range e.attrs {
					a := ber.NewSequence("")
					a.AppendChild(ber.NewString(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, k, ""))
					set := ber.Encode(ber.ClassUniversal, ber.TypeConstructed, ber.TagSet, nil, "")
					set.AppendChild(ber.NewString(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, v, ""))
					a.AppendChild(set)
					attrs.AppendChild(a)
				}
				r.AppendChild(attrs)
				out = append(out, r)
			}
			out = append(out, reply(ldap.ApplicationSearchResultDone, 0))
		default:
			f.mu.Unlock()
			return
		}
		f.mu.Unlock()
		for _, r := range out {
			m := ber.NewSequence("")
			m.AppendChild(ber.NewInteger(ber.ClassUniversal, ber.TypePrimitive, ber.TagInteger, id, ""))
			m.AppendChild(r)
			if _, err := c.Write(m.Bytes()); err != nil {
				return
			}
		}
	}
}
