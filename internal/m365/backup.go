package m365

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os/user"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/max-zit/backupzit/internal/anomaly"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/restic/chunker"
)

// Snapshots of Microsoft 365 hold one folder per account and one for
// SharePoint:
//
//	<account>/Mail/<mail folder>/.../<date> <subject> [<id>].eml
//	<account>/OneDrive/<folders>/<file>
//	<account>/Calendar/<calendar>/<start> <subject> [<id>].ics
//	<account>/Contacts/<folder>/.../<name> [<id>].vcf
//	SharePoint/<site>/<library>/<folders>/<file>
//
// Messages are stored in MIME format, as Outlook and other mail programs
// open them. A message or file whose modification time (and for files the
// size) equals the one in the previous backup reuses its stored data
// without downloading it again.

// Folder names below an account and at the top.
const (
	MailDir       = "Mail"
	OneDriveDir   = "OneDrive"
	CalendarDir   = "Calendar"
	ContactsDir   = "Contacts"
	SharePointDir = "SharePoint"
	// Tag marks Microsoft 365 snapshots.
	Tag = "m365"
)

// Options of a backup.
type Options struct {
	// Users are user principal names or addresses; none means every
	// account of the tenant that has a mailbox or a OneDrive.
	Users    []string
	Mail     bool
	OneDrive bool
	// Calendar backs up the calendars and contacts of the accounts.
	Calendar bool
	// SharePoint backs up the document libraries of Sites (addresses;
	// none means every site of the tenant).
	SharePoint bool
	Sites      []string
	// ExcludeUsers and ExcludeSites are skipped when every account or site
	// is backed up (addresses; matched without case).
	ExcludeUsers []string
	ExcludeSites []string
	// NoOneDrive are accounts whose OneDrive is not backed up (addresses;
	// matched without case) while their other data is (#195).
	NoOneDrive []string
	// Ignore are paths of single items (as in Result.ItemErrors, compared
	// without case) that the job's admin chose to skip because they fail
	// on every run (#182): an ignored item that would have to be
	// downloaded is left out without an error; one unchanged since the
	// previous backup is kept from it as usual.
	Ignore []string
	// Forget are accounts and sites that are no longer in Microsoft 365 and
	// that an administrator removed from the backups (names as in
	// Result.Gone): their last state is not carried on.
	Forget []string
	// Parent is the previous backup of the same job (nil: full backup).
	Parent   *repo.Snapshot
	Hostname string
	Version  string
	Tags     []string
	// Workers download in parallel (default 4: Exchange Online allows four
	// concurrent requests per app and mailbox).
	Workers  int
	Progress func(s *repo.SnapshotStats)
	// Working, if set, is told the folder the backup turns to, such as
	// ana@example.com/Mail/Inbox (several goroutines call it).
	Working func(at string)
}

func (o Options) working(at string) {
	if o.Working != nil {
		o.Working(at)
	}
}

func (o Options) accounts() bool { return o.Mail || o.OneDrive || o.Calendar }

// Result of a backup.
type Result struct {
	Snapshot *repo.Snapshot
	// Accounts are the accounts backed up; Skipped those of the tenant
	// without a mailbox or OneDrive (all accounts mode).
	Accounts []string
	Skipped  []string
	// Locked are the OneDrives (account addresses) and SharePoint sites
	// (web addresses) locked in Microsoft 365: they could not be read, and
	// what the previous backup had of them is kept (all accounts or sites
	// mode; one the job names is an error).
	Locked []string
	// Sites are the SharePoint sites backed up.
	Sites []string
	// ItemErrors are the paths of the single messages, files, events and
	// contacts that could not be read, as their lines in the snapshot's
	// errors start ("<path>: <error>"); at most MaxItemErrors.
	ItemErrors []string
	// Gone are the accounts and sites that are no longer in Microsoft 365:
	// their last state stays in the backups. Back are those of
	// Options.Forget that are there again.
	Gone []Gone
	Back []string
	// Renamed are accounts and sites the job names by their old address
	// ("old → new"); they are backed up under the old one.
	Renamed []string
	// Ignored counts the items left out because of Options.Ignore.
	Ignored int
}

// MaxItemErrors bounds Result.ItemErrors; longer paths than MaxItemPath
// bytes are not listed (the console does not take them).
const (
	MaxItemErrors = 1000
	MaxItemPath   = 2048
)

type backup struct {
	r    *repo.Repository
	c    *Client
	opts Options

	mu    sync.Mutex
	stats repo.SnapshotStats
	start time.Time
	fresh repo.FreshBlobs // data blobs this run added
	moved repo.MovedFiles

	ignore   map[string]bool // Options.Ignore, lower case
	ignored  int
	itemErrs []string
	locked   []string
	siteURLs map[string]string // address of each site by its folder name
	prevErr  error             // the previous backup could not be read (prevUnread)
	ids      map[string]string // ID in Microsoft 365 by folder (Snapshot.M365IDs)
	gone     map[string]time.Time
	back     []string
}

// Backup reads the accounts from Microsoft 365 and saves a snapshot.
func Backup(ctx context.Context, r *repo.Repository, c *Client, opts Options) (*Result, error) {
	if !opts.accounts() && !opts.SharePoint {
		return nil, errors.New("choose mail, OneDrive, calendars and contacts or SharePoint")
	}
	if opts.Workers <= 0 {
		opts.Workers = 4
	}
	b := &backup{r: r, c: c, opts: opts, start: time.Now()}
	if len(opts.Ignore) > 0 {
		b.ignore = make(map[string]bool, len(opts.Ignore))
		for _, p := range opts.Ignore {
			b.ignore[strings.ToLower(p)] = true
		}
	}
	before := r.Stats()
	res := &Result{}

	var ptree *repo.Tree
	if opts.Parent != nil {
		// A previous backup whose tree is gone (a damaged pack that repair
		// took out of the index): everything is fetched again instead of
		// failing every later backup.
		n := repo.Node{Name: "/", Type: repo.NodeDir, Subtree: &opts.Parent.Tree}
		ptree = b.subtree(ctx, &repo.Tree{Nodes: []repo.Node{n}}, "/")
	}
	past := b.pastOf(ptree)

	var accounts, tenant []User
	var notFound []string
	all := len(opts.Users) == 0
	switch {
	case !opts.accounts():
	case all:
		us, err := c.Users(ctx)
		if err != nil {
			return nil, fmt.Errorf("list the accounts: %w", err)
		}
		tenant = us
		for _, u := range us {
			if !listed(opts.ExcludeUsers, u.UserPrincipalName) && (u.Mail == "" || !listed(opts.ExcludeUsers, u.Mail)) {
				accounts = append(accounts, u)
			}
		}
	default:
		for _, name := range opts.Users {
			u, err := c.User(ctx, name)
			if id := past.ids[accountFolder(name)]; IsNotFound(err) && id != "" {
				// Renamed: it goes on under the name the job knows, which also
				// keeps its ID for the next backup.
				if u, err = c.User(ctx, id); err == nil {
					res.Renamed = append(res.Renamed, name+" → "+u.UserPrincipalName)
					u.UserPrincipalName = name
				}
			}
			if err != nil {
				if IsNotFound(err) {
					notFound = append(notFound, name)
					continue
				}
				return nil, fmt.Errorf("account %s: %w", name, err)
			}
			if !slices.ContainsFunc(accounts, func(x User) bool { return x.ID == u.ID }) { // named by both addresses
				accounts = append(accounts, u)
			}
		}
	}
	sort.Slice(accounts, func(i, j int) bool {
		return strings.ToLower(accounts[i].UserPrincipalName) < strings.ToLower(accounts[j].UserPrincipalName)
	})

	root := &repo.Tree{}
	// The accounts that are gone first: a renamed one is found by its ID.
	if err := b.goneAccounts(ctx, root, past, accounts, tenant, notFound, all && opts.accounts()); err != nil {
		return nil, err
	}
	type stored struct {
		node  repo.Node
		found bool
	}
	done := make([]stored, len(accounts))
	if err := each(ctx, len(accounts), parallelAccounts, func(ctx context.Context, i int) error {
		if err := b.unreadable(); err != nil {
			return err
		}
		u := accounts[i]
		n, found, err := b.account(ctx, u, b.subtree(ctx, ptree, past.folder(u.ID, accountFolder(u.UserPrincipalName))), !all)
		done[i] = stored{n, found}
		return err
	}); err != nil {
		return nil, err
	}
	for i, u := range accounts {
		if !done[i].found {
			if !b.isLocked(u.UserPrincipalName) { // told as locked, not as "without OneDrive"
				res.Skipped = append(res.Skipped, u.UserPrincipalName)
			}
			continue
		}
		done[i].node.Name = accountFolder(u.UserPrincipalName)
		root.Nodes = append(root.Nodes, done[i].node)
		res.Accounts = append(res.Accounts, u.UserPrincipalName)
		b.noteID(done[i].node.Name, u.ID)
	}
	if opts.accounts() && len(accounts) == 0 {
		b.addError("accounts", errors.New("no account of this job was found in Microsoft 365: nothing new is backed up, only the last state is kept"))
	}
	var n repo.Node
	var sites []string
	var err error
	if opts.SharePoint {
		n, sites, err = b.sharePoint(ctx, ptree, past, res)
	} else {
		n, sites, err = b.keptSites(ctx, ptree, past)
	}
	if err != nil {
		return nil, err
	}
	if len(sites) > 0 {
		root.Nodes = append(root.Nodes, n)
		res.Sites = sites
	}
	if len(root.Nodes) == 0 {
		if len(b.stats.Errors) > 0 {
			return nil, errors.New(b.stats.Errors[0])
		}
		if len(b.locked) > 0 {
			return nil, fmt.Errorf("nothing to back up: locked in Microsoft 365: %s", strings.Join(b.locked, ", "))
		}
		return nil, errors.New("none of the accounts has a mailbox or a OneDrive (check the licenses and the permissions Mail.Read and Files.Read.All)")
	}
	if err := b.unreadable(); err != nil {
		return nil, err
	}
	sort.Strings(b.stats.Errors) // several accounts at once: always the same order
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
	if opts.Parent != nil && anomaly.ManyFiles(b.stats) {
		// Unreadable: none counts as moved, the check looks at all of them.
		if n, err := b.moved.In(ctx, r, opts.Parent.Tree); err == nil {
			b.stats.FilesMoved = n
		}
	}
	paths := make([]string, 0, len(res.Accounts)+1)
	for _, a := range res.Accounts {
		paths = append(paths, "/"+strings.ToLower(a))
	}
	if len(res.Sites) > 0 {
		paths = append(paths, "/"+SharePointDir)
	}
	sn := &repo.Snapshot{
		Time:           b.start.UTC(),
		Hostname:       opts.Hostname,
		Paths:          paths,
		Tags:           append(append([]string(nil), opts.Tags...), Tag),
		Tree:           treeID,
		Stats:          b.stats,
		ProgramVersion: opts.Version,
		M365Sites:      b.siteURLs,
		M365IDs:        b.ids,
		M365Gone:       b.gone,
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
	sort.Strings(b.itemErrs)
	sort.Strings(b.locked)
	res.ItemErrors, res.Ignored, res.Locked = b.itemErrs, b.ignored, b.locked
	res.Back = b.back
	for name, since := range b.gone {
		res.Gone = append(res.Gone, Gone{Name: name, Since: since})
	}
	sort.Slice(res.Gone, func(i, j int) bool { return res.Gone[i].Name < res.Gone[j].Name })
	return res, nil
}

// account backs up the mailbox, OneDrive, calendars and contacts of one
// account. found is false when it has none of them (no license); explicit
// reports that as an error, for accounts the job names.
func (b *backup) account(ctx context.Context, u User, ptree *repo.Tree, explicit bool) (repo.Node, bool, error) {
	t := &repo.Tree{}
	found := false
	if b.opts.Mail {
		n, ok, err := b.mailbox(ctx, u, b.subtree(ctx, ptree, MailDir))
		if err != nil {
			return repo.Node{}, false, err
		}
		if ok {
			t.Nodes = append(t.Nodes, n)
			found = true
		} else if explicit {
			b.addError(u.UserPrincipalName, errors.New("the account has no Exchange Online mailbox"))
		}
	}
	if b.opts.OneDrive && !listed(b.opts.NoOneDrive, u.UserPrincipalName) && (u.Mail == "" || !listed(b.opts.NoOneDrive, u.Mail)) {
		n, ok, err := b.drive(ctx, u, b.subtree(ctx, ptree, OneDriveDir), explicit)
		if err != nil {
			return repo.Node{}, false, err
		}
		if ok {
			t.Nodes = append(t.Nodes, n)
			found = true
		} else if explicit && !b.opts.Mail && !b.isLocked(u.UserPrincipalName) {
			b.addError(u.UserPrincipalName, errors.New("the account has no OneDrive"))
		}
	}
	if b.opts.Calendar {
		n, ok, err := b.calendars(ctx, u, b.subtree(ctx, ptree, CalendarDir))
		if err != nil {
			return repo.Node{}, false, err
		}
		if ok {
			t.Nodes = append(t.Nodes, n)
			found = true
		} else if explicit && !b.opts.Mail {
			b.addError(u.UserPrincipalName, errors.New("the account has no Exchange Online mailbox"))
		}
		n, ok, err = b.contactBook(ctx, u, b.subtree(ctx, ptree, ContactsDir))
		if err != nil {
			return repo.Node{}, false, err
		}
		if ok {
			t.Nodes = append(t.Nodes, n)
			found = true
		}
	}
	if !found {
		return repo.Node{}, false, nil
	}
	n, err := b.dirNode(ctx, "", t)
	return n, true, err
}

func (b *backup) mailbox(ctx context.Context, u User, ptree *repo.Tree) (repo.Node, bool, error) {
	folders, err := b.c.mailFolders(ctx, u.ID, "")
	if err != nil {
		if IsNotFound(err) {
			return b.goneService(ctx, u, MailDir, ptree)
		}
		if isDenied(err) {
			return repo.Node{}, false, fmt.Errorf("read the mailbox of %s: %w (grant the application permission Mail.Read with admin consent)", u.UserPrincipalName, err)
		}
		return b.keep(ctx, u.UserPrincipalName+"/"+MailDir, MailDir, ptree, err)
	}
	t, err := b.mailFolderList(ctx, u, b.listMailbox(ctx, u.ID, folders), u.UserPrincipalName+"/"+MailDir, folders, ptree)
	if err != nil {
		return repo.Node{}, false, err
	}
	n, err := b.dirNode(ctx, MailDir, t)
	return n, true, err
}

// mailFolderList stores sibling folders (and what they hold) as a tree.
func (b *backup) mailFolderList(ctx context.Context, u User, l map[string]*folderListing, at string, folders []MailFolder, ptree *repo.Tree) (*repo.Tree, error) {
	sort.Slice(folders, func(i, j int) bool { return folders[i].DisplayName < folders[j].DisplayName })
	t := &repo.Tree{}
	used := map[string]bool{}
	for _, f := range folders {
		name := uniqueName(used, cleanName(f.DisplayName, 120))
		n, err := b.mailFolder(ctx, u, l, at+"/"+name, f, b.subtree(ctx, ptree, name))
		if err != nil {
			return nil, err
		}
		n.Name = name
		t.Nodes = append(t.Nodes, n)
	}
	return t, nil
}

func (b *backup) mailFolder(ctx context.Context, u User, l map[string]*folderListing, at string, f MailFolder, ptree *repo.Tree) (repo.Node, error) {
	b.opts.working(at)
	t := &repo.Tree{}
	list := l[f.ID]
	if list == nil {
		list = &folderListing{}
		if f.ChildCount > 0 {
			list.children, list.childrenErr = b.c.mailFolders(ctx, u.ID, f.ID)
		}
	}
	delete(l, f.ID) // one mailbox is stored by one goroutine; the memory goes with it
	if f.ChildCount > 0 {
		children, err := list.children, list.childrenErr
		if err != nil {
			if ctx.Err() != nil {
				return repo.Node{}, ctx.Err()
			}
			b.addError(at, err)
			if err := b.keepMissing(ctx, t, ptree, repo.NodeDir); err != nil {
				return repo.Node{}, err
			}
		} else {
			ct, err := b.mailFolderList(ctx, u, l, at, children, ptree)
			if err != nil {
				return repo.Node{}, err
			}
			t.Nodes = append(t.Nodes, ct.Nodes...)
		}
	}
	if !list.hasMsgs {
		list.msgs, list.msgsErr = b.c.folderMessages(ctx, u.ID, f)
	}
	msgs, complete := list.msgs, true
	if err := list.msgsErr; err != nil {
		if ctx.Err() != nil {
			return repo.Node{}, ctx.Err()
		}
		b.addError(at, err)
		complete = false
	}
	items := make([]item, len(msgs))
	used := map[string]bool{}
	for _, n := range t.Nodes {
		used[n.Name] = true
	}
	for i, m := range msgs {
		items[i] = item{
			name:  uniqueName(used, messageName(m)),
			mtime: m.LastModified,
			open:  func(ctx context.Context) (io.ReadCloser, error) { return b.c.MIME(ctx, u.ID, m.ID) },
		}
	}
	nodes, err := b.files(ctx, at, items, ptree)
	if err != nil {
		return repo.Node{}, err
	}
	t.Nodes = append(t.Nodes, nodes...)
	if !complete {
		if err := b.keepMissing(ctx, t, ptree, repo.NodeFile); err != nil {
			return repo.Node{}, err
		}
	}
	return b.dirNode(ctx, "", t)
}

// keep records why the folder name cannot be read and returns the state the
// previous backup has of it (ok false: there is none). Without that a list
// that fails, on one run or on all, would drop the folder from the new
// backups, and retention would delete the last ones that hold it.
func (b *backup) keep(ctx context.Context, at, name string, ptree *repo.Tree, why error) (repo.Node, bool, error) {
	if ctx.Err() != nil {
		return repo.Node{}, false, ctx.Err()
	}
	b.addError(at, why)
	if ptree == nil {
		return repo.Node{}, false, nil
	}
	n, err := b.dirNode(ctx, name, ptree)
	if err != nil {
		return n, false, err
	}
	return n, true, b.countKept(ctx, ptree)
}

// keepMissing adds the entries of a type that the previous backup has of a
// folder and t has not, for a folder that could be listed only in part.
func (b *backup) keepMissing(ctx context.Context, t, ptree *repo.Tree, typ string) error {
	if ptree == nil {
		return nil
	}
	have := make(map[string]bool, len(t.Nodes))
	for i := range t.Nodes {
		have[strings.ToLower(t.Nodes[i].Name)] = true
	}
	kept := &repo.Tree{}
	for _, n := range ptree.Nodes {
		if n.Type == typ && !have[strings.ToLower(n.Name)] {
			kept.Nodes = append(kept.Nodes, n)
		}
	}
	t.Nodes = append(t.Nodes, kept.Nodes...)
	return b.countKept(ctx, kept)
}

// errDriveLocked: the root of a drive could not be listed because it is
// locked.
var errDriveLocked = errors.New("locked in Microsoft 365")

// goneService is for a mailbox, calendar, address book or OneDrive that
// Microsoft 365 does not have (ok false: nothing to back up). When the previous
// backup holds it, the account lost its license: its state is kept and the
// account named, or retention would delete the last copy without a word.
func (b *backup) goneService(ctx context.Context, u User, name string, ptree *repo.Tree) (repo.Node, bool, error) {
	if ptree == nil || len(ptree.Nodes) == 0 {
		return repo.Node{}, false, nil
	}
	return b.lockedDrive(ctx, u.UserPrincipalName, u.UserPrincipalName+"/"+name, name, ptree, false)
}

// lockedDrive notes a locked OneDrive or library and returns the state of
// the previous backup to keep (ok false: there is none). what is the account
// or site; explicit makes it an error, because the job names it.
func (b *backup) lockedDrive(ctx context.Context, what, at, name string, ptree *repo.Tree, explicit bool) (repo.Node, bool, error) {
	if explicit {
		b.addError(at, errors.New("locked in Microsoft 365 and not backed up (no license, or locked by an administrator); what the previous backup had is kept"))
	}
	b.mu.Lock()
	if !listed(b.locked, what) {
		b.locked = append(b.locked, what)
	}
	b.mu.Unlock()
	if ptree == nil {
		return repo.Node{}, false, nil
	}
	// Without this, retention would delete the last copy with the older
	// backups just because the account lost its license.
	n, err := b.dirNode(ctx, name, ptree)
	if err != nil {
		return n, false, err
	}
	// Counted as unchanged: the backup would else seem to have lost these
	// files, as after a mass deletion.
	return n, true, b.countKept(ctx, ptree)
}

// countKept counts the files of a tree that is taken over as it is.
func (b *backup) countKept(ctx context.Context, t *repo.Tree) error {
	var files, bytes uint64
	for i := range t.Nodes {
		n := &t.Nodes[i]
		if n.Type == repo.NodeFile {
			files++
			bytes += n.Size
		}
		if n.Type == repo.NodeDir && n.Subtree != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
			// One that cannot be read is told by the data check, as for
			// every backup that holds it.
			if st, err := b.r.LoadTree(ctx, *n.Subtree); err == nil {
				if err := b.countKept(ctx, st); err != nil {
					return err
				}
			}
		}
	}
	b.count(func(s *repo.SnapshotStats) { s.Files += files; s.FilesSkipped += files; s.Bytes += bytes })
	return nil
}

func (b *backup) drive(ctx context.Context, u User, ptree *repo.Tree, explicit bool) (repo.Node, bool, error) {
	at := u.UserPrincipalName + "/" + OneDriveDir
	d, err := b.c.Drive(ctx, u.ID)
	if IsLocked(err) {
		return b.lockedDrive(ctx, u.UserPrincipalName, at, OneDriveDir, ptree, explicit)
	}
	if err != nil {
		if IsNotFound(err) {
			return b.goneService(ctx, u, OneDriveDir, ptree)
		}
		if isDenied(err) {
			return repo.Node{}, false, fmt.Errorf("read the OneDrive of %s: %w (grant the application permission Files.Read.All with admin consent)", u.UserPrincipalName, err)
		}
		return b.keep(ctx, at, OneDriveDir, ptree, err)
	}
	t, err := b.wholeDrive(ctx, d, at, ptree)
	if errors.Is(err, errDriveLocked) {
		return b.lockedDrive(ctx, u.UserPrincipalName, at, OneDriveDir, ptree, explicit)
	}
	if err != nil {
		return repo.Node{}, false, err
	}
	n, err := b.dirNode(ctx, OneDriveDir, t)
	return n, true, err
}

// wholeDrive stores a drive.
func (b *backup) wholeDrive(ctx context.Context, drive, at string, ptree *repo.Tree) (*repo.Tree, error) {
	l, err := b.c.listDrive(ctx, drive)
	defer func() { b.c.release(l) }()
	if IsLocked(err) {
		return nil, errDriveLocked
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return b.driveFolder(ctx, l, drive, DriveItem{ID: "root"}, at, ptree)
}

// driveFolder stores a folder of a drive, from the listing of the whole drive
// where that can be relied on.
func (b *backup) driveFolder(ctx context.Context, l *driveListing, drive string, folder DriveItem, at string, ptree *repo.Tree) (*repo.Tree, error) {
	id := folder.ID
	children, ok := l.of(folder)
	var err error
	if !ok {
		children, err = b.c.children(ctx, drive, id)
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if id == "root" && IsLocked(err) {
			return nil, errDriveLocked
		}
		b.addError(at, err)
		if ptree == nil {
			return &repo.Tree{}, nil
		}
		return ptree, b.countKept(ctx, ptree)
	}
	sort.Slice(children, func(i, j int) bool { return children[i].Name < children[j].Name })
	t := &repo.Tree{}
	used := map[string]bool{}
	var files []item
	for _, c := range children {
		name := uniqueName(used, cleanName(c.Name, 250))
		if c.Folder != nil || c.Package != nil {
			sub, err := b.driveFolder(ctx, l, drive, c, at+"/"+name, b.subtree(ctx, ptree, name))
			if err != nil {
				return nil, err
			}
			n, err := b.dirNode(ctx, name, sub)
			if err != nil {
				return nil, err
			}
			n.ModTime = c.LastModified.UTC()
			t.Nodes = append(t.Nodes, n)
			continue
		}
		if c.File == nil {
			continue
		}
		files = append(files, item{
			name: name, mtime: c.LastModified, size: c.Size, sized: true,
			open: func(ctx context.Context) (io.ReadCloser, error) { return b.c.Content(ctx, drive, c.ID) },
		})
	}
	nodes, err := b.files(ctx, at, files, ptree)
	if err != nil {
		return nil, err
	}
	t.Nodes = append(t.Nodes, nodes...)
	return t, nil
}

// item is a message or file to store.
type item struct {
	name  string
	mtime time.Time
	size  int64
	sized bool // size is known before reading
	open  func(context.Context) (io.ReadCloser, error)
}

// files stores the items of one folder, downloading those that changed
// since the previous backup in parallel.
func (b *backup) files(ctx context.Context, at string, items []item, ptree *repo.Tree) ([]repo.Node, error) {
	b.opts.working(at)
	nodes := make([]repo.Node, len(items))
	ok := make([]bool, len(items))
	var todo []int
	for i, it := range items {
		n := repo.Node{Name: it.name, Type: repo.NodeFile, Mode: 0o644, ModTime: it.mtime.UTC()}
		if ptree != nil {
			if p := ptree.Find(it.name); p != nil && p.Type == repo.NodeFile && p.ModTime.Equal(n.ModTime) &&
				(!it.sized || p.Size == uint64(it.size)) && b.allKnown(p.Content) { // #nosec G115 -- file sizes and counts are not negative
				n.Content, n.Size = p.Content, p.Size
				nodes[i], ok[i] = n, true
				b.count(func(s *repo.SnapshotStats) { s.Files++; s.FilesSkipped++; s.Bytes += n.Size })
				continue
			}
		}
		nodes[i] = n
		if b.ignore[strings.ToLower(at+"/"+it.name)] {
			b.mu.Lock()
			b.ignored++
			b.mu.Unlock()
			// An ignored item is not downloaded; one the previous backup
			// holds keeps that version, so it does not drop out of the
			// newer snapshots (0.77 T2).
			if ptree != nil {
				if p := ptree.Find(it.name); p != nil && p.Type == repo.NodeFile && b.allKnown(p.Content) {
					n.Content, n.Size, n.ModTime = p.Content, p.Size, p.ModTime
					nodes[i], ok[i] = n, true
					b.count(func(s *repo.SnapshotStats) { s.Files++; s.FilesSkipped++; s.Bytes += n.Size })
				}
			}
			continue
		}
		todo = append(todo, i)
	}
	if len(todo) > 0 {
		// Chunks are compressed and encrypted on several goroutines and
		// reach the packs in the order they were saved (as the file
		// archiver does): the downloads below no longer queue up on the
		// repository lock while one item is compressed. The writer is
		// closed before the caller saves the folder's tree: nothing may
		// reference blobs that are not in a pack yet.
		bw, err := repo.NewBlobWriter(ctx, b.r, 0)
		if err != nil {
			return nil, err
		}
		bw.Fresh = &b.fresh
		defer func() { _ = bw.Close() }()
		work := make(chan int)
		var wg sync.WaitGroup
		var fatal error
		var fatalOnce sync.Once
		wctx, cancel := context.WithCancel(ctx)
		defer cancel()
		for w := 0; w < min(b.opts.Workers, len(todo)); w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				buf := make([]byte, chunker.MaxSize)
				for i := range work {
					it := items[i]
					content, size, err := b.store(wctx, bw, it, buf)
					if err != nil {
						var re *repoError
						if errors.As(err, &re) || wctx.Err() != nil {
							fatalOnce.Do(func() {
								fatal = err
								if re != nil {
									fatal = re.err
								}
								cancel()
							})
							continue
						}
						b.addItemError(at+"/"+it.name, err)
						// The version the previous backup holds stays in
						// this snapshot, as for an ignored item: otherwise
						// each failed run drops it, and ignoring the item
						// later (#182) would find nothing to keep.
						if ptree != nil {
							if p := ptree.Find(it.name); p != nil && p.Type == repo.NodeFile && b.allKnown(p.Content) {
								nodes[i].Content, nodes[i].Size, nodes[i].ModTime = p.Content, p.Size, p.ModTime
								ok[i] = true
								b.count(func(s *repo.SnapshotStats) { s.Files++; s.FilesSkipped++; s.Bytes += p.Size })
							}
						}
						continue
					}
					nodes[i].Content, nodes[i].Size = content, size
					ok[i] = true
					isNew := ptree == nil || ptree.Find(it.name) == nil
					if isNew {
						b.moved.Add(&b.fresh, content)
					}
					b.count(func(s *repo.SnapshotStats) {
						s.Files++
						s.Bytes += size
						s.BytesRead += size
						if isNew {
							s.FilesNew++
						} else {
							s.FilesChanged++
						}
					})
				}
			}()
		}
	feed:
		for _, i := range todo {
			select {
			case work <- i:
			case <-wctx.Done():
				break feed
			}
		}
		close(work)
		wg.Wait()
		if fatal != nil {
			return nil, fatal
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := bw.Close(); err != nil {
			return nil, err // a pack upload error ends the backup
		}
	}
	out := nodes[:0]
	for i, n := range nodes {
		if ok[i] {
			out = append(out, n)
		}
	}
	return out, nil
}

// repoError marks failures of the repository, which end the backup.
type repoError struct{ err error }

func (e *repoError) Error() string { return e.err.Error() }

// store downloads one item into the repository, once more if the download
// stopped making progress (#190) or was cut off. What the first try stored is found again
// by its content, so nothing is kept twice.
func (b *backup) store(ctx context.Context, bw *repo.BlobWriter, it item, buf []byte) ([]repo.ID, uint64, error) {
	ids, size, err := b.storeOnce(ctx, bw, it, buf)
	if (errors.Is(err, errNoProgress) || errors.Is(err, errCutOff)) && ctx.Err() == nil {
		ids, size, err = b.storeOnce(ctx, bw, it, buf)
	}
	return ids, size, err
}

func (b *backup) storeOnce(ctx context.Context, bw *repo.BlobWriter, it item, buf []byte) ([]repo.ID, uint64, error) {
	// The download has its own context: a stalled one is cancelled alone
	// (#190), the run goes on with the next item.
	dctx, cancel := context.WithCancel(ctx)
	defer cancel()
	rc, err := it.open(dctx)
	if err != nil {
		return nil, 0, err
	}
	g := guardDownload(dctx, cancel, rc)
	defer g.Close()
	chk := chunker.New(g, b.r.ChunkerPolynomial())
	var ids []repo.ID
	var size uint64
	for {
		c, err := chk.Next(buf)
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, 0, err
		}
		size += uint64(c.Length)
		id, _, err := bw.Save(ctx, repo.DataBlob, c.Data)
		if err != nil {
			return nil, 0, &repoError{err}
		}
		ids = append(ids, id)
	}
	return ids, size, nil
}

func (b *backup) allKnown(ids []repo.ID) bool {
	idx := b.r.Index()
	for _, id := range ids {
		if !idx.Reusable(repo.BlobHandle{Type: repo.DataBlob, ID: id}) {
			return false
		}
	}
	return true
}

func (b *backup) count(fn func(*repo.SnapshotStats)) {
	b.mu.Lock()
	fn(&b.stats)
	s := b.stats
	b.mu.Unlock()
	if b.opts.Progress != nil {
		b.opts.Progress(&s)
	}
}

func (b *backup) addError(at string, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.stats.Errors = append(b.stats.Errors, fmt.Sprintf("%s: %v", at, err))
}

// addItemError records the error of a single item and its path, which
// the console offers to ignore on later runs.
func (b *backup) addItemError(path string, err error) {
	b.addError(path, err)
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.itemErrs) < MaxItemErrors && len(path) <= MaxItemPath {
		b.itemErrs = append(b.itemErrs, path)
	}
}

// dirNode saves a folder's tree.
func (b *backup) dirNode(ctx context.Context, name string, t *repo.Tree) (repo.Node, error) {
	t.Sort()
	id, err := b.r.SaveTree(ctx, t)
	if err != nil {
		return repo.Node{}, err
	}
	b.count(func(s *repo.SnapshotStats) { s.Dirs++ })
	return repo.Node{Name: name, Type: repo.NodeDir, Mode: uint32(fs.ModeDir | 0o755), ModTime: b.start.UTC(), Subtree: &id}, nil
}

// subtree is the folder name in a tree of the previous backup, or nil.
func (b *backup) subtree(ctx context.Context, t *repo.Tree, name string) *repo.Tree {
	if t == nil {
		return nil
	}
	n := t.Find(name)
	if n == nil || n.Type != repo.NodeDir || n.Subtree == nil {
		return nil
	}
	if b.unreadable() != nil {
		return nil // the backup ends anyway
	}
	st, err := b.r.LoadTree(ctx, *n.Subtree)
	if err != nil && !repo.TreeLost(err) {
		err = repo.Tries(ctx, 0, func() (err error) { st, err = b.r.LoadTree(ctx, *n.Subtree); return err })
	}
	if err == nil {
		return st
	}
	if ctx.Err() == nil {
		b.prevUnread(name, err)
	}
	return nil
}

// prevUnread notes that a folder of the previous backup cannot be read. Its
// items are fetched again, but what only that backup still holds (an account
// that is locked or lost its license, an item that failed) would be dropped
// without a word and go with the retention: when the storage failed, the
// backup ends instead and the next one tries again; when the data is lost
// there for good, the backup says so.
func (b *backup) prevUnread(name string, err error) {
	if repo.TreeLost(err) {
		b.addError(name, fmt.Errorf("the previous backup of this folder is damaged on the storage, so everything was read again and what Microsoft 365 no longer has is missing here: %w", err))
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.prevErr == nil {
		b.prevErr = fmt.Errorf("the previous backup could not be read (%s): %w; nothing was stored, so that items only it holds are not lost", name, err)
	}
}

// unreadable is why the previous backup cannot be read (prevUnread).
func (b *backup) unreadable() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.prevErr
}

func (b *backup) isLocked(what string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return listed(b.locked, what)
}

// each runs f for 0..n-1, several at once; the first error ends the others.
func each(ctx context.Context, n, workers int, f func(ctx context.Context, i int) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var wg sync.WaitGroup
	next := make(chan int)
	for range min(workers, n) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range next {
				if err := f(ctx, i); err != nil {
					cancel(err)
				}
			}
		}()
	}
feed:
	for i := range n {
		select {
		case next <- i:
		case <-ctx.Done():
			break feed
		}
	}
	close(next)
	wg.Wait()
	return context.Cause(ctx)
}

func isDenied(err error) bool {
	var e *Error
	return errors.As(err, &e) && (e.Status == 401 || e.Status == 403)
}

// messageName names a message file: when it arrived, its subject and a
// short hash of its ID, which keeps the name unique and the same in every
// backup while the message stays in its folder.
func messageName(m Message) string {
	t := m.Received
	if t.IsZero() {
		t = m.Created
	}
	subj := cleanName(m.Subject, 80)
	if strings.TrimSpace(m.Subject) == "" {
		subj = "(no subject)"
	}
	return fmt.Sprintf("%s %s [%s].eml", t.UTC().Format("2006-01-02 1504"), subj, idHash(m.ID))
}

// idHash is a short hash of a Graph ID, which keeps names unique.
func idHash(id string) string {
	h := sha256.Sum256([]byte(id))
	return hex.EncodeToString(h[:])[:10]
}

// cleanName makes a name valid as a file name on Windows and Linux and
// at most max characters long.
func cleanName(s string, max int) string {
	var sb strings.Builder
	for _, r := range s {
		switch {
		case r < 32 || r == 0x7f || r == utf8.RuneError:
			sb.WriteRune(' ')
		case strings.ContainsRune(`<>:"/\|?*`, r):
			sb.WriteRune('_')
		default:
			sb.WriteRune(r)
		}
	}
	out := strings.Join(strings.Fields(sb.String()), " ")
	if utf8.RuneCountInString(out) > max {
		out = string([]rune(out)[:max])
	}
	out = strings.TrimRight(out, ". ")
	switch strings.ToUpper(out) {
	case "", ".", "..":
		return "_"
	case "CON", "PRN", "AUX", "NUL", "COM1", "COM2", "COM3", "COM4", "LPT1", "LPT2", "LPT3":
		return out + "_"
	}
	return out
}

// uniqueName adds " (2)", " (3)"... to a name already used in a folder.
func uniqueName(used map[string]bool, name string) string {
	key := strings.ToLower(name)
	if !used[key] {
		used[key] = true
		return name
	}
	ext := ""
	if i := strings.LastIndex(name, "."); i > 0 {
		name, ext = name[:i], name[i:]
	}
	for k := 2; ; k++ {
		c := fmt.Sprintf("%s (%d)%s", name, k, ext)
		if !used[strings.ToLower(c)] {
			used[strings.ToLower(c)] = true
			return c
		}
	}
}

// listed reports whether an address or site URL is in a list (without
// case and trailing slashes).
func listed(list []string, s string) bool {
	norm := func(x string) string { return strings.TrimRight(strings.ToLower(strings.TrimSpace(x)), "/") }
	s = norm(s)
	for _, x := range list {
		if norm(x) == s {
			return true
		}
	}
	return false
}
