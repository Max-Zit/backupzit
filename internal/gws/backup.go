package gws

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os/user"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/max-zit/backupzit/internal/repo"
)

// Snapshots of Google Workspace hold one folder per account and one for the
// shared drives:
//
//	<account>/Gmail/<label>/.../<date> <subject> [<id>].eml
//	<account>/Drive/<folders>/<file>
//	<account>/Calendar/<calendar>/<start> <title> [<id>].ics
//	<account>/Contacts/<name> [<id>].vcf
//	Shared drives/<drive>/<folders>/<file>

// unit is an account or a shared drive: they are read several at once.
type unit struct {
	name string // of its folder
	run  func(ctx context.Context) (node repo.Node, ok, read bool, err error)

	node repo.Node
	ok   bool // node is to be saved
	read bool // something was read now, not only kept
}

// Backup reads the accounts and shared drives and saves a snapshot.
func Backup(ctx context.Context, r *repo.Repository, c *Client, opts Options) (*Result, error) {
	accounts := opts.Gmail || opts.Drive || opts.Calendar
	if !accounts && !opts.SharedDrives {
		return nil, errors.New("choose Gmail, Drive, calendars and contacts or shared drives")
	}
	if opts.Accounts <= 0 {
		opts.Accounts = 6
	}
	if opts.Workers <= 0 {
		opts.Workers = 4
	}
	if opts.MailBudget <= 0 {
		opts.MailBudget = 12 * time.Hour
	}
	b := &backup{r: r, c: c, opts: opts, start: time.Now()}
	b.mailEnd = b.start.Add(opts.MailBudget)
	if len(opts.Ignore) > 0 {
		b.ignore = make(map[string]bool, len(opts.Ignore))
		for _, p := range opts.Ignore {
			b.ignore[strings.ToLower(p)] = true
		}
	}
	before := r.Stats()
	if err := b.checkScopes(ctx); err != nil {
		return nil, err
	}
	var ptree *repo.Tree
	if opts.Parent != nil {
		// A previous backup whose tree is gone (a damaged pack that repair
		// took out of the index): everything is fetched again instead of
		// failing every later backup.
		if t, err := r.LoadTree(ctx, opts.Parent.Tree); err == nil {
			ptree = t
		}
	}

	var domain []User
	if accounts && len(opts.Users) == 0 || opts.SharedDrives {
		us, err := c.Users(ctx, opts.Admin)
		if err != nil {
			return nil, fmt.Errorf("list the accounts: %w", apiOff(err))
		}
		domain = us
	}
	res := &Result{}
	// The folder of the shared drives is no account's.
	used := map[string]bool{strings.ToLower(SharedDrivesDir): true}
	var users []*unit
	if accounts {
		var err error
		if users, err = b.accountUnits(ctx, domain, used, ptree); err != nil {
			return nil, err
		}
	}
	var drives []*unit
	var keptDrives *repo.Node
	if opts.SharedDrives {
		pt := b.subtree(ctx, ptree, SharedDrivesDir)
		var err error
		if drives, err = b.driveUnits(ctx, domain, pt); err != nil {
			if fatal(ctx, err) {
				return nil, err
			}
			b.addError(SharedDrivesDir, fmt.Errorf("list the shared drives: %w", err))
			n, ok, err := b.keep(ctx, SharedDrivesDir, pt)
			if err != nil {
				return nil, err
			}
			if ok {
				keptDrives = &n
			}
		}
	}
	if err := b.runUnits(ctx, append(append([]*unit(nil), users...), drives...)); err != nil {
		return nil, err
	}

	root, dt := &repo.Tree{}, &repo.Tree{}
	var paths []string
	read := false
	for _, u := range users {
		read = read || u.read
		if u.read {
			res.Accounts = append(res.Accounts, u.name)
		}
		if u.ok {
			root.Nodes = append(root.Nodes, u.node)
			paths = append(paths, "/"+u.name)
		}
	}
	for _, u := range drives {
		read = read || u.read
		if u.read {
			res.Drives = append(res.Drives, u.name)
		}
		if u.ok {
			dt.Nodes = append(dt.Nodes, u.node)
		}
	}
	sort.Strings(b.stats.Errors) // accounts run at once: a fixed order
	sort.Strings(b.itemErrs)
	res.Skipped = sortedCopy(b.notes)
	if !read {
		// Never a snapshot of nothing, or only of what the last one had.
		if len(b.stats.Errors) > 0 {
			return nil, fmt.Errorf("nothing could be read: %s", b.stats.Errors[0])
		}
		return nil, errors.New("nothing to back up: no active account or shared drive has the chosen data")
	}
	switch {
	case keptDrives != nil:
		root.Nodes = append(root.Nodes, *keptDrives)
		paths = append(paths, "/"+SharedDrivesDir)
	case len(dt.Nodes) > 0:
		n, err := b.dirNode(ctx, SharedDrivesDir, dt)
		if err != nil {
			return nil, err
		}
		root.Nodes = append(root.Nodes, n)
		paths = append(paths, "/"+SharedDrivesDir)
	}
	root.Sort()
	treeID, err := r.SaveTree(ctx, root)
	if err != nil {
		return nil, err
	}
	if err := r.Flush(ctx); err != nil {
		return nil, err
	}
	after := r.Stats()
	b.stats.BytesAdded = after.RawBytes - before.RawBytes
	b.stats.BytesStored = after.StoredBytes - before.StoredBytes
	b.stats.Duration = time.Since(b.start)
	sn := &repo.Snapshot{
		Time:           b.start.UTC(),
		Hostname:       opts.Hostname,
		Paths:          paths,
		Tags:           append(append([]string(nil), opts.Tags...), Tag),
		Tree:           treeID,
		Stats:          b.stats,
		ProgramVersion: opts.Version,
	}
	if cu, err := user.Current(); err == nil {
		sn.Username = cu.Username
	}
	if opts.Parent != nil {
		pid := opts.Parent.ID
		sn.Parent = &pid
	}
	if _, err := r.SaveSnapshot(ctx, sn); err != nil {
		return nil, fmt.Errorf("save snapshot: %w", err)
	}
	res.Snapshot = sn
	res.ItemErrors, res.Ignored, res.NotExported, res.MailLeft = b.itemErrs, b.ignored, b.notExported, b.mailLeft
	return res, nil
}

// checkScopes signs in once with every scope the backup needs: one that is
// missing fails for every account, and is told before hours of work.
func (b *backup) checkScopes(ctx context.Context) error {
	scopes := []string{ScopeUsers}
	if b.opts.Gmail {
		scopes = append(scopes, ScopeGmail)
	}
	if b.opts.Drive || b.opts.SharedDrives {
		scopes = append(scopes, ScopeDrive)
	}
	if b.opts.Calendar {
		scopes = append(scopes, ScopeCalendar, ScopeContacts)
	}
	for _, sc := range scopes {
		err := b.c.As(b.opts.Admin, sc).Check(ctx)
		if IsNotDelegated(err) {
			return fmt.Errorf("the scope %s is not delegated to the service account: add it to the client ID %s in the Google Admin console > Security > Access and data control > API controls > Domain-wide delegation (a change can take a while to apply): %w", sc, b.c.key.ClientID, err)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// apiOff turns the answer of an API that is not enabled in the project of
// the service account into a setupError; other errors stay as they are.
func apiOff(err error) error {
	var e *Error
	if errors.As(err, &e) && e.Status == http.StatusForbidden && (e.Reason == "accessNotConfigured" || e.Reason == "SERVICE_DISABLED") {
		return &setupError{fmt.Errorf("an API is not enabled in the Google Cloud project of the service account (Google Cloud console > APIs & Services > Library): %w", err)}
	}
	return err
}

// serviceOff reports that an account does not have the service at all (no
// license, or turned off by the administrator).
func serviceOff(err error) bool {
	var e *Error
	if !errors.As(err, &e) || e.Status != http.StatusBadRequest && e.Status != http.StatusForbidden {
		return false
	}
	switch e.Reason {
	case "failedPrecondition", "FAILED_PRECONDITION", "serviceNotEnabled", "notACalendarUser":
		return true
	}
	return strings.Contains(strings.ToLower(e.Message), "service not enabled")
}

func (b *backup) note(s string) {
	b.mu.Lock()
	b.notes = append(b.notes, s)
	b.mu.Unlock()
}

// accountUnits are the accounts to read, in the order of their addresses.
func (b *backup) accountUnits(ctx context.Context, domain []User, used map[string]bool, ptree *repo.Tree) ([]*unit, error) {
	all := len(b.opts.Users) == 0
	var out []*unit
	seen := map[string]bool{}
	folder := func(email string) string { return cleanName(strings.ToLower(email), 200) }
	// kept is an account that cannot be read; only its previous folder stays.
	kept := func(name string) {
		out = append(out, &unit{name: name, run: func(ctx context.Context) (repo.Node, bool, bool, error) {
			n, ok, err := b.keep(ctx, name, b.subtree(ctx, ptree, name))
			return n, ok, false, err
		}})
	}
	add := func(u User) {
		if u.Email == "" || seen[strings.ToLower(u.Email)] {
			return // named twice, or by an alias as well
		}
		seen[strings.ToLower(u.Email)] = true
		name := uniqueName(used, folder(u.Email))
		if u.Suspended || u.Archived {
			state := "suspended"
			if !u.Suspended {
				state = "archived"
			}
			if !all {
				b.addError(name, fmt.Errorf("the account is %s in Google Workspace and cannot be read; what the previous backup had is kept", state))
			} else if ptree != nil && ptree.Find(name) != nil {
				b.note(name + " (" + state + "; what the previous backup had is kept)")
			} else {
				b.note(name + " (" + state + ")")
			}
			kept(name)
			return
		}
		out = append(out, &unit{name: name, run: func(ctx context.Context) (repo.Node, bool, bool, error) {
			return b.account(ctx, u, name, b.subtree(ctx, ptree, name), !all)
		}})
	}
	if all {
		for _, u := range domain {
			if !listed(b.opts.ExcludeUsers, u.Email) {
				add(u)
			}
		}
	}
	for _, email := range b.opts.Users {
		email = strings.TrimSpace(email)
		u, err := b.c.User(ctx, b.opts.Admin, email)
		if err == nil {
			add(u)
			continue
		}
		if err = apiOff(err); fatal(ctx, err) {
			return nil, err
		}
		if IsNotFound(err) {
			err = errors.New("no such account in the domain")
		}
		b.addError(email, err)
		if name := folder(email); !seen[strings.ToLower(email)] {
			seen[strings.ToLower(email)] = true
			kept(uniqueName(used, name))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out, nil
}

// driveUnits are the shared drives to read, in the order of their names.
func (b *backup) driveUnits(ctx context.Context, domain []User, ptree *repo.Tree) ([]*unit, error) {
	ds, err := b.c.SharedDrives(ctx, b.opts.Admin)
	if err != nil {
		return nil, apiOff(err)
	}
	active := map[string]bool{}
	for _, u := range domain {
		if !u.Suspended && !u.Archived {
			active[strings.ToLower(u.Email)] = true
		}
	}
	usable := func(email string) bool { return active[strings.ToLower(email)] }

	// Names are made from all drives, so that they do not depend on which
	// of them the job chooses.
	sort.Slice(ds, func(i, j int) bool { return ds[i].ID < ds[j].ID })
	es := make([]named, len(ds))
	known := map[string]bool{}
	for i, d := range ds {
		es[i] = named{id: d.ID, name: cleanName(d.Name, 120)}
		known[d.ID] = true
	}
	names := stableNames(es)
	var out []*unit
	for i, d := range ds {
		if len(b.opts.SharedDriveIDs) > 0 && !listed(b.opts.SharedDriveIDs, d.ID) ||
			len(b.opts.SharedDriveIDs) == 0 && listed(b.opts.ExcludeDriveIDs, d.ID) {
			continue
		}
		name := names[i]
		out = append(out, &unit{name: name, run: func(ctx context.Context) (repo.Node, bool, bool, error) {
			at := SharedDrivesDir + "/" + name
			pt := b.subtree(ctx, ptree, name)
			t, err := b.sharedDrive(ctx, d, usable, at, pt)
			if err != nil {
				if fatal(ctx, err) {
					return repo.Node{}, false, false, err
				}
				b.addError(at, err)
				n, ok, err := b.keep(ctx, name, pt)
				return n, ok, false, err
			}
			n, err := b.dirNode(ctx, name, t)
			return n, true, true, err
		}})
	}
	for _, id := range b.opts.SharedDriveIDs {
		if !known[strings.TrimSpace(id)] {
			b.addError(SharedDrivesDir+"/"+id, errors.New("no such shared drive in the domain"))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out, nil
}

// runUnits reads several accounts and drives at once; the first error that
// is not only one account's ends all of them.
func (b *backup) runUnits(ctx context.Context, us []*unit) error {
	uctx, cancel := context.WithCancel(ctx)
	defer cancel()
	work := make(chan *unit)
	var wg sync.WaitGroup
	var first error
	var once sync.Once
	for range min(b.opts.Accounts, len(us)) {
		wg.Go(func() {
			for u := range work {
				var err error
				if u.node, u.ok, u.read, err = u.run(uctx); err != nil {
					once.Do(func() { first = err; cancel() })
				}
			}
		})
	}
feed:
	for _, u := range us {
		select {
		case work <- u:
		case <-uctx.Done():
			break feed
		}
	}
	close(work)
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return err
	}
	return first
}

// account backs up the chosen data of one account. ok is false when there
// is nothing of it, read when something was read now. A part that fails
// keeps what the previous backup had; explicit reports services the account
// does not have, for accounts the job names.
func (b *backup) account(ctx context.Context, u User, name string, ptree *repo.Tree, explicit bool) (_ repo.Node, ok, read bool, _ error) {
	t := &repo.Tree{}
	failed := false
	for _, p := range []struct {
		dir string
		on  bool
		run func(ctx context.Context, u User, at string, ptree *repo.Tree) (*repo.Tree, error)
	}{
		{GmailDir, b.opts.Gmail, b.gmail},
		{DriveDir, b.opts.Drive && !listed(b.opts.NoDrive, u.Email), b.myDrive},
		{CalendarDir, b.opts.Calendar, b.calendars},
		{ContactsDir, b.opts.Calendar, b.contacts},
	} {
		if !p.on {
			continue
		}
		at := name + "/" + p.dir
		pt := b.subtree(ctx, ptree, p.dir)
		pn, err := p.run(ctx, u, at, pt)
		if err == nil {
			n, err := b.dirNode(ctx, p.dir, pn)
			if err != nil {
				return repo.Node{}, false, false, err
			}
			t.Nodes = append(t.Nodes, n)
			read = true
			continue
		}
		if err = apiOff(err); fatal(ctx, err) {
			return repo.Node{}, false, false, err
		}
		off := serviceOff(err)
		switch {
		case off && explicit:
			failed = true
			b.addError(at, fmt.Errorf("the account does not have this service: %w", err))
		case off:
			if pt != nil {
				b.note(at + " (turned off in Google Workspace; what the previous backup had is kept)")
			}
		default:
			failed = true
			b.addError(at, err)
		}
		n, had, err := b.keep(ctx, p.dir, pt)
		if err != nil {
			return repo.Node{}, false, false, err
		}
		if had {
			t.Nodes = append(t.Nodes, n)
		}
	}
	if len(t.Nodes) == 0 {
		if !failed {
			b.note(name)
		}
		return repo.Node{}, false, false, nil
	}
	n, err := b.dirNode(ctx, name, t)
	return n, true, read, err
}
