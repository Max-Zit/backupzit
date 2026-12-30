package server

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// A request is read by a console from before 0.86 (after a rolled-back
// update), and one it made by this one.
func TestSignInRequestFormat(t *testing.T) {
	l := LDAPSettings{Enabled: true, URL: "ldaps://dc1", BindPassword: "p", AdminGroup: "cn=Admins"}
	b, _ := json.Marshal(ldapRequest{LDAPSettings: l, Before: "x"})
	var old LDAPSettings
	if err := json.Unmarshal(b, &old); err != nil || !reflect.DeepEqual(old, l) {
		t.Errorf("LDAP request read by an older console: %+v %v", old, err)
	}
	c := SSOSettings{Protocol: "oidc", Issuer: "https://idp", ClientSecret: "s", AdminGroup: "Admins"}
	b, _ = json.Marshal(c)
	var req ssoRequest
	if err := json.Unmarshal(b, &req); err != nil || req.Before != "" || !reflect.DeepEqual(req.SSOSettings, c) {
		t.Errorf("request of an older console: %+v %v", req, err)
	}
}

// Every setting that is saved shows when it changes, and no secret does.
func TestSignInChangesAreComplete(t *testing.T) {
	hidden := map[string]bool{"SPKey": true, "SPCert": true} // made by the console, not entered
	check := func(typ reflect.Type, changes func(field int) []settingChange) {
		for i := range typ.NumField() {
			f := typ.Field(i)
			l := changes(i)
			if hidden[f.Name] {
				continue
			}
			if len(l) != 1 {
				t.Errorf("%s.%s: %d changes shown", typ.Name(), f.Name, len(l))
				continue
			}
			if secret := strings.Contains(f.Name, "Password") || strings.Contains(f.Name, "Secret"); secret != l[0].Secret || secret && l[0].To != "" {
				t.Errorf("%s.%s: shown as %+v", typ.Name(), f.Name, l[0])
			}
		}
	}
	set := func(v reflect.Value) {
		if v.Kind() == reflect.Bool {
			v.SetBool(true)
		} else {
			v.SetString("new-value")
		}
	}
	check(reflect.TypeOf(LDAPSettings{}), func(i int) []settingChange {
		var l LDAPSettings
		set(reflect.ValueOf(&l).Elem().Field(i))
		return ldapChanges(LDAPSettings{}, l)
	})
	check(reflect.TypeOf(SSOSettings{}), func(i int) []settingChange {
		var c SSOSettings
		set(reflect.ValueOf(&c).Elem().Field(i))
		return ssoChanges(SSOSettings{}, c)
	})
}
