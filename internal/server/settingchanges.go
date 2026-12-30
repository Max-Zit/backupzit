package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// A request to change LDAP or single sign-on is sealed, as it holds secrets.
// The approver still has to see what it changes: a new administrator group
// decides who becomes an administrator. The differences are worked out from
// the sealed settings when they are shown, never stored readable (0.86).

// settingChange is one changed setting: Label is a text of the settings page,
// From and To are values as entered. Of a secret only the fact is told.
type settingChange struct {
	Label    string
	From, To string
	Secret   bool
	Words    bool // From and To are texts of the console, to be translated
}

// ldapRequest and ssoRequest are what is sealed: the settings and what they
// were when the request was made. A console from before reads the settings in
// them as always.
type ldapRequest struct {
	LDAPSettings
	Before string `json:"before,omitempty"`
}

type ssoRequest struct {
	SSOSettings
	Before string `json:"before,omitempty"`
	// Accounts is for saveSSO.
	Accounts string `json:"accounts,omitempty"`
}

// settingsPrint identifies settings; it is stored only sealed.
func settingsPrint(v any) string {
	b, _ := json.Marshal(v)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// errSettingsChanged: carrying out the request would undo a newer change the
// approver did not see.
var errSettingsChanged = errors.New("The settings were changed after this request, so it can no longer be carried out. Save the change again.")

// errRequestUnreadable: the sealed settings of a request cannot be opened, for
// example with another secrets key.
var errRequestUnreadable = errors.New("What this request changes cannot be read. Reject it and save the change again.")

type changeList []settingChange

func (l *changeList) add(label, from, to string) {
	if from != to {
		*l = append(*l, settingChange{Label: label, From: from, To: to})
	}
}

func (l *changeList) secret(label, from, to string) {
	if from != to {
		*l = append(*l, settingChange{Label: label, Secret: true})
	}
}

func (l *changeList) onOff(label string, from, to bool) {
	word := map[bool]string{false: "off", true: "on"}
	l.words(label, word[from], word[to])
}

func (l *changeList) words(label, from, to string) {
	if from != to {
		*l = append(*l, settingChange{Label: label, From: from, To: to, Words: true})
	}
}

// textPrint names a long text (a certificate, metadata) by its checksum.
func textPrint(v string) string {
	if v == "" {
		return ""
	}
	h := sha256.Sum256([]byte(v))
	return "SHA-256 " + hex.EncodeToString(h[:8]) + "…"
}

func metadataPrint(v string) string {
	if d, err := parseIdPMetadata([]byte(v)); v != "" && err == nil {
		return d.EntityID + ", " + textPrint(v)
	}
	return textPrint(v)
}

func ldapChanges(old, cur LDAPSettings) []settingChange {
	var l changeList
	l.onOff("Allow sign-in with directory accounts", old.Enabled, cur.Enabled)
	l.add("Server", old.URL, cur.URL)
	l.onOff("Use StartTLS (only for ldap:// URLs)", old.StartTLS, cur.StartTLS)
	l.add("Service account (bind DN)", old.BindDN, cur.BindDN)
	l.secret("Service account password", old.BindPassword, cur.BindPassword)
	l.add("Search base (base DN)", old.BaseDN, cur.BaseDN)
	l.add("User filter", old.UserFilter, cur.UserFilter)
	l.add("Administrator", old.AdminGroup, cur.AdminGroup)
	l.add("Backup operator", old.OperatorGroup, cur.OperatorGroup)
	l.add("Restore operator", old.RestoreGroup, cur.RestoreGroup)
	l.add("Viewer", old.ViewerGroup, cur.ViewerGroup)
	l.onOff("Include nested groups (Active Directory only)", old.NestedGroups, cur.NestedGroups)
	l.add("CA certificate (PEM)", textPrint(old.CACert), textPrint(cur.CACert))
	l.add("Or pin the server certificate fingerprint", old.Fingerprint, cur.Fingerprint)
	return l
}

func ssoChanges(old, cur SSOSettings) []settingChange {
	var l changeList
	protocol := map[string]string{"": "Off", "oidc": "OpenID Connect", "saml": "SAML 2.0"}
	l.words("Protocol", protocol[old.Protocol], protocol[cur.Protocol])
	l.add("Button text", old.Label, cur.Label)
	l.add("Issuer", old.Issuer, cur.Issuer)
	l.add("Client ID", old.ClientID, cur.ClientID)
	l.secret("Client secret", old.ClientSecret, cur.ClientSecret)
	l.add("Additional scopes", old.Scopes, cur.Scopes)
	l.add("Console address for SAML", old.SPBaseURL, cur.SPBaseURL)
	l.add("Metadata URL of the identity provider", old.MetadataURL, cur.MetadataURL)
	l.add("Metadata XML of the identity provider", metadataPrint(old.MetadataXML), metadataPrint(cur.MetadataXML))
	l.add("CA certificate (PEM)", textPrint(old.CACert), textPrint(cur.CACert))
	l.add("User name claim / attribute", old.UsernameClaim, cur.UsernameClaim)
	l.add("Groups claim / attribute", old.GroupsClaim, cur.GroupsClaim)
	l.add("Administrators", old.AdminGroup, cur.AdminGroup)
	l.add("Backup operators", old.OperatorGroup, cur.OperatorGroup)
	l.add("Restore operators", old.RestoreGroup, cur.RestoreGroup)
	l.add("Viewers", old.ViewerGroup, cur.ViewerGroup)
	role := func(k string) string {
		if k == "" {
			return "cannot sign in"
		}
		return roleTitle(k)
	}
	l.words("Users in none of these groups", role(old.DefaultRole), role(cur.DefaultRole))
	return l
}

// changesText is the audit log's form of the changes.
func changesText(l []settingChange) string {
	if len(l) == 0 {
		return "nothing changed"
	}
	var parts []string
	for _, c := range l {
		if c.Secret {
			parts = append(parts, c.Label+" changed")
			continue
		}
		parts = append(parts, fmt.Sprintf("%s: %s → %s", c.Label, strconv.Quote(clip(c.From, 500)), strconv.Quote(clip(c.To, 500))))
	}
	return strings.Join(parts, "; ")
}

// signInChange opens a request to change LDAP or single sign-on: what it
// changes against the settings of now, and how to save it. The error is
// errSettingsChanged when those are not the ones the request started from (a
// request from before 0.86 does not know them).
func (s *Server) signInChange(ctx context.Context, a Approval) (changes []settingChange, save func() error, err error) {
	switch a.Action {
	case "settings.ldap":
		var p ldapRequest
		var cur LDAPSettings
		if err := s.store.openPayload(a.Payload, &p); err != nil {
			return nil, nil, err
		}
		if err := s.store.GetSetting(ctx, settingLDAP, &cur); err != nil {
			return nil, nil, err
		}
		if p.Before != "" && p.Before != settingsPrint(cur) {
			return nil, nil, errSettingsChanged
		}
		return ldapChanges(cur, p.LDAPSettings), func() error { return s.store.SetSetting(ctx, settingLDAP, p.LDAPSettings) }, nil
	case "settings.sso":
		var p ssoRequest
		var cur SSOSettings
		if err := s.store.openPayload(a.Payload, &p); err != nil {
			return nil, nil, err
		}
		if err := s.store.GetSetting(ctx, settingSSO, &cur); err != nil {
			return nil, nil, err
		}
		if p.Before != "" && p.Before != settingsPrint(cur) {
			return nil, nil, errSettingsChanged
		}
		return ssoChanges(cur, p.SSOSettings), func() error { return s.store.saveSSO(ctx, p.SSOSettings, p.Accounts) }, nil
	}
	return nil, nil, nil
}
