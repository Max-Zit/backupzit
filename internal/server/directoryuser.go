package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/crewjam/saml"
	"github.com/go-ldap/ldap/v3"
	"github.com/jackc/pgx/v5"
)

// Accounts of a directory belong to a person, not to the name that was typed
// (0.84). A directory may find the same person under several spellings (Active
// Directory ignores accents, a filter may accept the name or the e-mail
// address); each of them used to become an account of its own, without the
// two-factor sign-in and the "disabled" of the first one, and able to approve
// its requests. The account therefore keeps the identifier the directory
// itself gives the person.

var (
	// errDirectoryNameTaken: the name belongs to somebody else's account.
	errDirectoryNameTaken = errors.New("the console account with this name belongs to another person in the directory; an administrator must delete it first")
	errDirectoryIsLocal   = errors.New("a local account with this name exists")
	errSeveralPeople      = fmt.Errorf("several people have this name: %w", errBadLogin)
	// errDirectoryDuplicates: one of a person's accounts from before 0.84 is
	// disabled and another is not. Only an administrator knows whether the
	// person was shut out or a duplicate was closed.
	errDirectoryDuplicates = errors.New("this person has several accounts in the console and one of them is disabled; an administrator must delete the one that is not needed")
)

// directoryPerson is a person as the directory describes them.
type directoryPerson struct {
	ID      string // identifier that stays when the person is renamed
	Login   string // sign-in name the directory holds; "" = none
	Typed   string // the name typed (or sent by the provider)
	Display string
	Email   string
	Role    string
}

// directoryLookup asks the directory about accounts that are not linked yet.
type directoryLookup interface {
	// idOf returns the identifier of the person found under a name, "" when
	// there is none and severalPeople when there are more.
	idOf(name string) (string, error)
	// exists tells whether the person with this identifier is still there.
	exists(id string) (bool, error)
}

// ldapEntryID is the identifier of a directory entry: objectGUID (Active
// Directory), entryUUID (OpenLDAP and others, RFC 4530), nsUniqueId (389
// Directory Server), else the DN.
func ldapEntryID(e *ldap.Entry) string {
	if g := e.GetRawAttributeValue("objectGUID"); len(g) == 16 {
		return "guid:" + hex.EncodeToString(g)
	}
	if v := e.GetAttributeValue("entryUUID"); v != "" {
		return "uuid:" + strings.ToLower(v)
	}
	if v := e.GetAttributeValue("nsUniqueId"); v != "" {
		return "nsuid:" + strings.ToLower(v)
	}
	return "dn:" + strings.ToLower(e.DN)
}

var ldapPersonAttrs = []string{"dn", "displayName", "cn", "mail", "sAMAccountName", "uid", "objectGUID", "entryUUID", "nsUniqueId"}

// ldapPerson turns a found entry into a result.
func ldapPerson(e *ldap.Entry) *LDAPResult {
	name := e.GetAttributeValue("displayName")
	if name == "" {
		name = e.GetAttributeValue("cn")
	}
	login := e.GetAttributeValue("sAMAccountName")
	if login == "" {
		login = e.GetAttributeValue("uid")
	}
	return &LDAPResult{ID: ldapEntryID(e), Login: login, DN: e.DN, DisplayName: name, Email: e.GetAttributeValue("mail"), uids: e.GetAttributeValues("uid")}
}

// lookupID finds the person with an identifier. The user filter still
// applies, with any name: it may leave out locked accounts.
func (l LDAPSettings) lookupID(conn *ldap.Conn, id string) (*LDAPResult, error) {
	kind, v, _ := strings.Cut(id, ":")
	base, scope, match := l.BaseDN, ldap.ScopeWholeSubtree, ""
	switch kind {
	case "guid":
		raw, err := hex.DecodeString(v)
		if err != nil || len(raw) != 16 {
			return nil, errBadLogin
		}
		var b strings.Builder
		for _, c := range raw {
			fmt.Fprintf(&b, `\%02x`, c)
		}
		match = "(objectGUID=" + b.String() + ")"
	case "uuid":
		match = "(entryUUID=" + ldap.EscapeFilter(v) + ")"
	case "nsuid":
		match = "(nsUniqueId=" + ldap.EscapeFilter(v) + ")"
	case "dn":
		base, scope, match = v, ldap.ScopeBaseObject, "(objectClass=*)"
	default:
		return nil, errBadLogin
	}
	filter := "(&" + match + strings.ReplaceAll(l.UserFilter, "{username}", "*") + ")"
	sr, err := conn.Search(ldap.NewSearchRequest(base, scope, ldap.NeverDerefAliases, 2, 15, false, filter, ldapPersonAttrs, nil))
	if ldap.IsErrorWithCode(err, ldap.LDAPResultNoSuchObject) {
		return nil, errBadLogin
	}
	if ldap.IsErrorWithCode(err, ldap.LDAPResultSizeLimitExceeded) {
		return nil, errBadLogin // more than one, too
	}
	if err != nil {
		return nil, fmt.Errorf("search user: %w", err)
	}
	if len(sr.Entries) != 1 {
		return nil, errBadLogin
	}
	return ldapPerson(sr.Entries[0]), nil
}

// ldapDirectory is a directoryLookup over one connection.
type ldapDirectory struct {
	l    LDAPSettings
	conn *ldap.Conn
}

// severalPeople is the answer for a name that fits more than one: no
// identifier is like it.
const severalPeople = "several"

func (d ldapDirectory) idOf(name string) (string, error) {
	res, err := d.l.lookup(d.conn, name)
	if errors.Is(err, errSeveralPeople) {
		return severalPeople, nil
	}
	if errors.Is(err, errBadLogin) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return res.ID, nil
}

func (d ldapDirectory) exists(id string) (bool, error) {
	_, err := d.l.lookupID(d.conn, id)
	if errors.Is(err, errBadLogin) {
		return false, nil
	}
	return err == nil, err
}

// askedDirectory is a directoryLookup that remembers whose the names are: they
// are asked before the transaction, which holds locks others wait for.
type askedDirectory struct {
	directoryLookup
	ids map[string]string
}

func (d askedDirectory) idOf(name string) (string, error) {
	if id, ok := d.ids[name]; ok {
		return id, nil
	}
	return d.directoryLookup.idOf(name)
}

// askDirectory asks about all accounts that are not linked yet.
func (s *Store) askDirectory(ctx context.Context, source string, dir directoryLookup) (directoryLookup, error) {
	rows, err := s.db.Query(ctx, `SELECT username FROM users WHERE source=$1 AND directory_id=''`, source)
	if err != nil {
		return nil, err
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	d := askedDirectory{dir, map[string]string{}}
	for _, n := range names {
		if d.ids[n], err = dir.idOf(n); err != nil {
			return nil, err // rather no sign-in than one past a disabled account
		}
	}
	return d, nil
}

const directoryUsersLock = 7316584

// closedAccount begins the identifier of an account that was closed because its
// owner has another one. It is linked to nobody until somebody enables it.
const closedAccount = "closed:"

// linkedAccount is an account of a source while it is being linked.
type linkedAccount struct {
	ID        int64
	Username  string
	Disabled  bool
	TwoFactor bool
	Directory string
}

// directoryUser returns the account of a person who proved who they are to
// the directory, and creates it at the first sign-in. closed names the other
// accounts of the same person that were found and disabled.
func (s *Store) directoryUser(ctx context.Context, source string, p directoryPerson, dir directoryLookup) (u User, closed []string, err error) {
	if p.ID == "" {
		return User{}, nil, errors.New("the directory gave no identifier for the user")
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return User{}, nil, err
	}
	defer tx.Rollback(ctx)
	if err := lockConnections(ctx, tx); err != nil {
		return User{}, nil, err
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, directoryUsersLock); err != nil {
		return User{}, nil, err
	}
	var id int64
	err = tx.QueryRow(ctx, `SELECT id FROM users WHERE source=$1 AND directory_id=$2`, source, p.ID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		id, closed, err = linkDirectoryUser(ctx, tx, source, p, dir)
	}
	if err != nil {
		return User{}, nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE users SET display_name=$2, role=$4,
		email_changed_at=CASE WHEN email<>'' AND lower(trim(email))<>lower(trim($3)) THEN now() ELSE email_changed_at END, email=$3 WHERE id=$1`, id, p.Display, p.Email, p.Role); err != nil {
		return User{}, nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return User{}, nil, err
	}
	if u, err = s.userWithPassword(ctx, id); err != nil {
		return u, closed, err
	}
	if !roleCan(u.Role, PermUsers) {
		err = s.endConnectionsOf(ctx, u.ID) // the directory took the administrator role away
	}
	return u, closed, err
}

// linkDirectoryUser finds the account of a person whose identifier the
// console does not know yet, or creates one.
func linkDirectoryUser(ctx context.Context, tx pgx.Tx, source string, p directoryPerson, dir directoryLookup) (int64, []string, error) {
	rows, err := tx.Query(ctx, `SELECT id, username, disabled, totp_enabled, directory_id FROM users WHERE source=$1 ORDER BY id`, source)
	if err != nil {
		return 0, nil, err
	}
	all, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (a linkedAccount, err error) {
		err = r.Scan(&a.ID, &a.Username, &a.Disabled, &a.TwoFactor, &a.Directory)
		return a, err
	})
	if err != nil {
		return 0, nil, err
	}
	named := func(a linkedAccount) bool {
		return strings.EqualFold(a.Username, p.Typed) || p.Login != "" && strings.EqualFold(a.Username, p.Login)
	}
	// Accounts from before 0.84 under any spelling the directory accepts.
	var mine []linkedAccount
	closedBefore := false
	for _, a := range all {
		if strings.HasPrefix(a.Directory, closedAccount) {
			closedBefore = closedBefore || named(a)
			continue
		}
		if a.Directory != "" {
			continue
		}
		same := named(a)
		if dir != nil {
			id, err := dir.idOf(a.Username)
			if err != nil {
				return 0, nil, err
			}
			// The directory decides whose name it is; the bare name counts
			// only when nobody is found under it.
			same = id == p.ID || same && id == ""
		}
		if same {
			mine = append(mine, a)
		}
	}
	taken := false
	if len(mine) == 0 {
		for _, a := range all {
			if a.Directory == "" || strings.HasPrefix(a.Directory, closedAccount) || !named(a) {
				continue
			}
			// The name is linked to another identifier: a person who is still
			// there keeps it; one who is gone was created anew (or the console
			// uses another directory now), and the account goes on with its
			// second factor and its state.
			gone := !sameDirectory(a.Directory, p.ID)
			if !gone && dir != nil {
				there, err := dir.exists(a.Directory)
				if err != nil {
					return 0, nil, err
				}
				gone = !there
			}
			if !gone {
				taken = true
				continue
			}
			mine = append(mine, a)
		}
	}
	if len(mine) == 0 {
		// Under the directory's name, or when an account has that already,
		// under the one that was typed.
		for _, name := range []string{strings.ToLower(p.Login), strings.ToLower(p.Typed)} {
			if name == "" {
				continue
			}
			var id int64
			err := tx.QueryRow(ctx, `INSERT INTO users(username, password_hash, role, source, directory_id) VALUES($1,'!' || $2,$3,$2,$4)
				ON CONFLICT (lower(username)) DO NOTHING RETURNING id`, name, source, p.Role, p.ID).Scan(&id)
			if !errors.Is(err, pgx.ErrNoRows) {
				return id, nil, err
			}
		}
		if taken {
			return 0, nil, errDirectoryNameTaken
		}
		if closedBefore {
			return 0, nil, errDirectoryDuplicates
		}
		return 0, nil, errDirectoryIsLocal
	}
	// Of several accounts of one person the one with a second factor goes on,
	// else the oldest.
	keep := mine[0]
	for _, a := range mine[1:] {
		if a.Disabled != keep.Disabled {
			return 0, nil, errDirectoryDuplicates
		}
		if a.TwoFactor && !keep.TwoFactor {
			keep = a
		}
	}
	var closed []string
	for _, a := range mine {
		if a.ID == keep.ID {
			continue
		}
		closed = append(closed, a.Username)
		for _, q := range []string{
			`UPDATE users SET disabled=true, directory_id='` + closedAccount + `' || id WHERE id=$1`,
			`DELETE FROM sessions WHERE user_id=$1`,
		} {
			if _, err := tx.Exec(ctx, q, a.ID); err != nil {
				return 0, nil, err
			}
		}
		// The same person: scripts and FullZit go on working.
		if _, err := tx.Exec(ctx, `UPDATE api_tokens SET user_id=$2 WHERE user_id=$1`, a.ID, keep.ID); err != nil {
			return 0, nil, err
		}
		if _, err := tx.Exec(ctx, `UPDATE approvals SET status='cancelled', decided_at=now(), note=$2, `+approvalWithoutSecrets+`
			WHERE status='pending' AND lower(requested_by)=lower($1)`, a.Username, noteRequesterGone); err != nil {
			return 0, nil, err
		}
	}
	_, err = tx.Exec(ctx, `UPDATE users SET directory_id=$2 WHERE id=$1`, keep.ID, p.ID)
	return keep.ID, closed, err
}

// sameDirectory tells whether the identifier a of an account and b of a person
// can come from one directory: a single sign-on identifier begins with its
// provider. An account that a SAML provider identified by more than the name
// does not go back to the bare name, which a new person may have by now.
func sameDirectory(a, b string) bool {
	ka, va, _ := strings.Cut(a, ":")
	kb, vb, _ := strings.Cut(b, ":")
	if ka == kb && (ka == "oidc" || ka == "samlid") {
		pa, _, _ := strings.Cut(va, ":")
		pb, _, _ := strings.Cut(vb, ":")
		return pa == pb
	}
	return ka == kb || ka == "samlid" && kb == "saml"
}

// oidcPersonID is the identifier of a user of an OpenID Connect provider.
// Providers may give every client its own subjects, so the client counts.
func oidcPersonID(issuer, client, subject string) string {
	h := sha256.Sum256([]byte(issuer + "\n" + client))
	return "oidc:" + hex.EncodeToString(h[:8]) + ":" + subject
}

// samlPersonID is the identifier of a user of a SAML provider: the persistent
// NameID, which stays when the user is renamed and is never given to somebody
// else (SAML 2.0 Core, 8.3.7), when the provider sends one (0.86). Otherwise
// the response names the user by the configured attribute only, and byName is
// all there is; accounts from before 0.86 have that one.
func samlPersonID(accounts string, id *saml.NameID, name string) (personID, byName string) {
	byName = "saml:" + strings.ToLower(name)
	if id == nil || id.Format != string(saml.PersistentNameIDFormat) {
		return byName, byName
	}
	v := strings.TrimSpace(id.Value)
	if v == "" || len(v) > 256 { // the longest one the standard allows
		return byName, byName
	}
	return accounts + v, byName
}

// samlAccounts begins the identifiers of a provider's persistent NameIDs. They
// may differ for every service provider, so the console's own name counts.
func samlAccounts(sp *saml.ServiceProvider) string {
	h := sha256.Sum256([]byte(sp.IDPMetadata.EntityID + "\n" + sp.EntityID))
	return "samlid:" + hex.EncodeToString(h[:8]) + ":"
}

// saveSSO saves the settings of single sign-on. With SAML, accounts (see
// samlAccounts) begins the identifiers that hold from now on: accounts linked
// to another provider, or to another name of the console, link again by the
// user name at the next sign-in, also when the new provider sends no
// persistent NameID. Those of an unchanged provider stay linked.
func (s *Store) saveSSO(ctx context.Context, c SSOSettings, accounts string) error {
	var old SSOSettings
	if err := s.GetSetting(ctx, settingSSO, &old); err != nil {
		return err
	}
	// Before the settings: should one of the two fail, tokens wait for a
	// sign-in that was not needed, not the other way round.
	if old.provider() != c.provider() {
		if err := s.noteSSOProvider(ctx); err != nil {
			return err
		}
	}
	if err := s.SetSetting(ctx, settingSSO, c); err != nil {
		return err
	}
	if old.Protocol != "" && old.provider() != c.provider() {
		if err := s.endDirectorySessions(ctx, "sso"); err != nil {
			return err
		}
	}
	if c.Protocol != "saml" || accounts == "" {
		return nil
	}
	_, err := s.db.Exec(ctx, `UPDATE users SET directory_id='' WHERE source='sso' AND starts_with(directory_id, 'samlid:') AND NOT starts_with(directory_id, $1)`, accounts)
	return err
}

// provider names who vouches for the people that sign in ("" when off).
func (c SSOSettings) provider() string {
	switch c.Protocol {
	case "oidc":
		return "oidc " + strings.TrimRight(c.Issuer, "/")
	case "saml":
		return "saml " + c.MetadataURL + " " + c.MetadataXML
	}
	return ""
}

// saveLDAP saves the settings of the directory.
func (s *Store) saveLDAP(ctx context.Context, l LDAPSettings) error {
	var old LDAPSettings
	if err := s.GetSetting(ctx, settingLDAP, &old); err != nil {
		return err
	}
	if err := s.SetSetting(ctx, settingLDAP, l); err != nil {
		return err
	}
	if old.Enabled && !l.Enabled {
		return s.endDirectorySessions(ctx, "ldap")
	}
	return nil
}

// endDirectorySessions signs out everybody whose account comes from a
// directory or identity provider that was turned off or exchanged: it is
// often turned off because it can no longer be trusted, and their sessions
// would go on for days.
func (s *Store) endDirectorySessions(ctx context.Context, source string) error {
	_, err := s.db.Exec(ctx, `DELETE FROM sessions WHERE user_id IN (SELECT id FROM users WHERE source=$1)`, source)
	return err
}

// ldapUser finds or creates the account of a person who signed in with LDAP.
func (s *Server) ldapUser(ctx context.Context, l LDAPSettings, typed string, res *LDAPResult) (User, error) {
	p := directoryPerson{ID: res.ID, Login: res.Login, Typed: typed, Display: res.DisplayName, Email: res.Email, Role: res.Role}
	var known bool
	if err := s.store.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM users WHERE source='ldap' AND directory_id=$1)`, res.ID).Scan(&known); err != nil {
		return User{}, err
	}
	var dir directoryLookup
	if !known {
		conn, err := l.connect(ctx)
		if err != nil {
			return User{}, err
		}
		defer conn.Close()
		if dir, err = s.store.askDirectory(ctx, "ldap", ldapDirectory{l, conn}); err != nil {
			return User{}, err
		}
	}
	u, closed, err := s.store.directoryUser(ctx, "ldap", p, dir)
	if errors.Is(err, errDirectoryDuplicates) {
		if _, aerr := s.store.AppendAudit(ctx, typed, "login.duplicate", errDirectoryDuplicates.Error(), ""); aerr != nil {
			s.log.Error("audit log", "err", aerr)
		}
	}
	if err != nil {
		return u, err
	}
	s.noteClosedAccounts(ctx, u, closed)
	s.ldapTokens.note(u.ID, res.Role)
	return u, nil
}

// noteClosedAccounts records the further accounts of a person.
func (s *Server) noteClosedAccounts(ctx context.Context, u User, closed []string) {
	for _, name := range closed {
		s.log.Warn("directory: several accounts of one person", "kept", u.Username, "disabled", name)
		if _, err := s.store.AppendAudit(ctx, u.Username, "user.duplicate", fmt.Sprintf("%s is the same person in the directory as %s: disabled, its API tokens belong to that account now", name, u.Username), ""); err != nil {
			s.log.Error("audit log", "err", err)
		}
	}
}
