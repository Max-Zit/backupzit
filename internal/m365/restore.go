package m365

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/max-zit/backupzit/internal/repo"
)

// A restore puts parts of a backup back into the tenant, always into new
// places named "Restored by BackupZit <date time>": a mail folder, a folder
// in the OneDrive or library, calendars and a contact folder. Nothing that
// is there is changed (see restoreGate).

// RestorePrefix starts the name of every place a restore makes.
const RestorePrefix = "Restored by BackupZit"

// MaxRestoreErrors bounds RestoreResult.Errors; Failed counts them all.
const MaxRestoreErrors = 1000

// RestoreOptions say what goes where.
type RestoreOptions struct {
	// Client is the application ID of the restore app registration.
	Client string
	// Tenant is the backup's tenant (GUID or domain).
	Tenant string
	// Paths are the chosen folders and files, components joined with "/".
	Paths []string
	// Destination is another account (address) or SharePoint site (https
	// address) than the original; then Paths are of one account or site.
	Destination string
	// Sites are the addresses of the backup's sites by their folder name.
	Sites map[string]string
	// IDs are the IDs of the backup's accounts and sites by their folder
	// (Snapshot.M365IDs): an address may belong to somebody else by now.
	IDs map[string]string
	// Holders are the IDs of the accounts that have the addresses now ("":
	// none has it). An address that is missing was not looked up.
	Holders map[string]string
	// SignIn gets the code to show, SignedIn who signed in.
	SignIn   func(SignIn)
	SignedIn func(account string)
	Progress func(bytes, total, items uint64)
}

// RestoreResult tells what a restore did.
type RestoreResult struct {
	Account  string // who signed in
	TenantID string
	Total    uint64 // chosen items
	Items    uint64 // restored ones
	Folders  uint64
	Bytes    uint64
	// Places are the folders and calendars made, for people.
	Places []string
	// Errors are the items that were not restored ("<path>: <why>").
	Errors []string
	// ZonelessSeries counts recurring events of backups that did not record
	// their time zone.
	ZonelessSeries uint64
	// ByAddress are the accounts and sites that were restored to by their
	// address alone: nothing told whether it is still the same one.
	ByAddress []string
	Throttled int
	Waited    time.Duration
}

// restorePart is one mailbox folder tree, drive, library, calendar set or
// contact folder tree of the backup.
type restorePart struct {
	kind  string // MailDir, OneDriveDir, CalendarDir, ContactsDir, SharePointDir
	comps []string
	node  *repo.Node
	// to is the account or the site it goes to; id is its ID when it is the
	// one of the backup and the backup knows it.
	to, id string
	// original: no other account or site was chosen.
	original bool
	items    uint64
	// calendars with chosen events.
	calendars int
}

// RestorePlan is a checked choice; nothing was sent yet.
type RestorePlan struct {
	opts  RestoreOptions
	picks [][]string
	parts []*restorePart
	items uint64
	bytes uint64
	// unread gets the folders the backup cannot read; the others go on.
	unread func(comps []string, err error)
}

// stopPart ends one part (a full mailbox, no access); the others go on.
type stopPart struct{ err error }

func (e *stopPart) Error() string { return e.err.Error() }
func (e *stopPart) Unwrap() error { return e.err }

var (
	accountRE = regexp.MustCompile(`^[^\s@/\\"]+@[a-zA-Z0-9.-]+$`)
	siteRE    = regexp.MustCompile(`^https://[a-zA-Z0-9.-]+(/[^?#:]*)?$`)
)

// PlanRestore finds the chosen items in the snapshot and where they go, so
// that mistakes show before anybody signs in.
func PlanRestore(ctx context.Context, r *repo.Repository, sn *repo.Snapshot, o RestoreOptions) (*RestorePlan, error) {
	p := &RestorePlan{opts: o}
	for _, s := range o.Paths {
		if c := strings.FieldsFunc(s, func(r rune) bool { return r == '/' }); len(c) > 0 {
			p.picks = append(p.picks, c)
		}
	}
	if len(p.picks) == 0 {
		return nil, errors.New("choose what to restore")
	}
	root, err := r.LoadTree(ctx, sn.Tree)
	if err != nil {
		return nil, err
	}
	for _, c := range p.picks {
		if err := pickExists(ctx, r, root, c); err != nil {
			return nil, err
		}
	}
	var lost error
	p.unread = func(comps []string, err error) { lost = fmt.Errorf("%s: %w", strings.Join(comps, "/"), err) }
	owners := map[string]bool{}
	for i := range root.Nodes {
		top := &root.Nodes[i]
		if !p.touches([]string{top.Name}) || top.Subtree == nil {
			continue
		}
		t, err := r.LoadTree(ctx, *top.Subtree)
		if err != nil {
			return nil, err
		}
		for j := range t.Nodes {
			n := &t.Nodes[j]
			comps := []string{top.Name, n.Name}
			if !p.touches(comps) || n.Type != repo.NodeDir || n.Subtree == nil {
				continue
			}
			if top.Name != SharePointDir {
				owners[top.Name] = true
				p.parts = append(p.parts, &restorePart{kind: n.Name, comps: comps, node: n, to: top.Name, id: o.IDs[top.Name], original: true})
				continue
			}
			owners[SharePointDir+"/"+n.Name] = true
			libs, err := r.LoadTree(ctx, *n.Subtree)
			if err != nil {
				return nil, err
			}
			for k := range libs.Nodes {
				l := &libs.Nodes[k]
				lc := []string{top.Name, n.Name, l.Name}
				if p.touches(lc) && l.Type == repo.NodeDir && l.Subtree != nil {
					p.parts = append(p.parts, &restorePart{kind: SharePointDir, comps: lc, node: l, to: o.Sites[n.Name], id: o.IDs[SharePointDir+"/"+n.Name], original: true})
				}
			}
		}
	}
	if o.Destination != "" {
		if len(owners) != 1 {
			return nil, errors.New("to restore to another account or site, choose items of one account or one site only")
		}
		for _, x := range p.parts {
			x.to, x.id, x.original = o.Destination, "", false
		}
	}
	for _, x := range p.parts {
		switch {
		case x.kind == SharePointDir && x.to == "":
			return nil, fmt.Errorf("the backup does not hold the address of the SharePoint site %s (backups before 0.80 do not): enter it as the other account or site", x.comps[1])
		case x.kind == SharePointDir && !siteRE.MatchString(x.to):
			return nil, fmt.Errorf("%.200q is not a SharePoint site address (https://contoso.sharepoint.com/sites/sales)", x.to)
		case x.kind != SharePointDir && !accountRE.MatchString(x.to):
			return nil, fmt.Errorf("%.200q is not an account address (user@contoso.com)", x.to)
		}
		cals := map[string]bool{}
		err := p.walk(ctx, r, x, func(comps []string, files []*repo.Node) error {
			for i := range files {
				x.items++
				p.bytes += files[i].Size
			}
			if x.kind == CalendarDir && len(files) > 0 && len(comps) > 2 {
				cals[comps[2]] = true
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		x.calendars = len(cals)
		p.items += x.items
	}
	if len(p.parts) == 0 {
		return nil, errors.New("there is nothing to restore in the chosen folders")
	}
	if p.items == 0 && lost != nil {
		return nil, fmt.Errorf("the backup cannot be read: %w", lost)
	}
	return p, nil
}

// Items is the number of chosen messages, files, events and contacts.
func (p *RestorePlan) Items() uint64 { return p.items }

func pickExists(ctx context.Context, r *repo.Repository, t *repo.Tree, c []string) error {
	for i, name := range c {
		n := t.Find(name)
		if n == nil || i < len(c)-1 && (n.Type != repo.NodeDir || n.Subtree == nil) {
			return fmt.Errorf("%s is not in the backup", strings.Join(c, "/"))
		}
		if i < len(c)-1 {
			var err error
			if t, err = r.LoadTree(ctx, *n.Subtree); err != nil {
				return err
			}
		}
	}
	return nil
}

// chosen reports whether the item at comps is chosen, itself or with a
// folder above it.
func (p *RestorePlan) chosen(comps []string) bool {
	return slices.ContainsFunc(p.picks, func(c []string) bool { return len(c) <= len(comps) && slices.Equal(c, comps[:len(c)]) })
}

// touches: chosen, or something below it is.
func (p *RestorePlan) touches(comps []string) bool {
	return p.chosen(comps) || slices.ContainsFunc(p.picks, func(c []string) bool { return len(c) > len(comps) && slices.Equal(c[:len(comps)], comps) })
}

// walk calls fn for every folder of a part that is chosen or holds chosen
// files, the folder above first. One folder's list is in memory at a time
// (and those above it).
func (p *RestorePlan) walk(ctx context.Context, r *repo.Repository, x *restorePart, fn func(comps []string, files []*repo.Node) error) error {
	var dir func(comps []string, n *repo.Node) error
	dir = func(comps []string, n *repo.Node) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		t, err := r.LoadTree(ctx, *n.Subtree)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			p.unread(comps, err)
			return nil
		}
		all := p.chosen(comps)
		var files []*repo.Node
		for i := range t.Nodes {
			c := &t.Nodes[i]
			if c.Type == repo.NodeFile && (all || p.chosen(append(slices.Clip(comps), c.Name))) {
				files = append(files, c)
			}
		}
		if all || len(files) > 0 {
			if err := fn(comps, files); err != nil {
				return err
			}
		}
		for i := range t.Nodes {
			c := &t.Nodes[i]
			cc := append(slices.Clip(comps), c.Name)
			if c.Type == repo.NodeDir && c.Subtree != nil && (all || p.touches(cc)) {
				if err := dir(cc, c); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return dir(x.comps, x.node)
}

// user names the account of a part in calls of Microsoft Graph: by its ID when
// that is known, so that nothing goes to somebody who got the address since.
func (p *restorePart) user() string {
	if p.id != "" {
		return "/users/" + url.PathEscape(p.id)
	}
	return "/users/" + url.PathEscape(p.to)
}

// checkHolder refuses mail for an address that no longer belongs to the account
// of the backup: IMAP knows addresses only.
func (x *restore) checkHolder(part *restorePart) error {
	if part.id == "" {
		return nil
	}
	switch now, asked := x.plan.opts.Holders[part.comps[0]]; {
	case !asked:
		x.byAddress(part)
	case now == "":
		return &stopPart{fmt.Errorf("no account has the address %s any more (renamed or deleted); enter the address to restore to as the other account", part.to)}
	case now != part.id:
		return &stopPart{fmt.Errorf("the address %s belongs to another account now than when the backup was made; nothing was restored there. If the mail is to go to that account, enter the address as the other account", part.to)}
	}
	return nil
}

func (x *restore) byAddress(part *restorePart) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if !slices.Contains(x.res.ByAddress, part.to) {
		x.res.ByAddress = append(x.res.ByAddress, part.to)
	}
}

type restore struct {
	r    *repo.Repository
	s    *session
	gate *restoreGate
	plan *RestorePlan
	name string // of the new places

	items, bytes, folders, zoneless atomic.Uint64
	badReads                        atomic.Int32

	mu   sync.Mutex
	res  *RestoreResult
	more int // errors beyond MaxRestoreErrors
}

// RestoreSession is a restore somebody signed in for.
type RestoreSession struct{ x *restore }

// SignInRestore asks for the sign-in and waits for it. Close drops the
// tokens.
func (p *RestorePlan) SignInRestore(ctx context.Context) (*RestoreSession, error) {
	s, gate := newSession(p.opts.Tenant, p.opts.Client)
	scopes := p.scopes()
	err := s.signIn(ctx, scopes[0], p.opts.SignIn)
	for i := 1; err == nil && i < len(scopes); i++ {
		// Missing permissions show now, not after hours of restoring.
		_, err = s.token(ctx, scopes[i], "")
	}
	if err != nil {
		if ctx.Err() == nil {
			err = errors.New(s.scrub(err.Error()))
		}
		s.wipe()
		return nil, err
	}
	if p.opts.SignedIn != nil {
		p.opts.SignedIn(s.account)
	}
	return &RestoreSession{&restore{s: s, gate: gate, plan: p, res: &RestoreResult{Account: s.account, TenantID: s.tenantID, Total: p.items}}}, nil
}

// Close drops the tokens from memory.
func (rs *RestoreSession) Close() { rs.x.s.wipe() }

// graphScopes are the permissions the parts need of Graph ("" for none).
func (p *RestorePlan) graphScopes() string {
	want := map[string]bool{}
	for _, x := range p.parts {
		want[x.kind] = true
	}
	var out []string
	add := func(names ...string) {
		for _, n := range names {
			out = append(out, graphScope+n)
		}
	}
	if want[OneDriveDir] || want[SharePointDir] {
		add("Files.ReadWrite.All")
	}
	// The .Shared ones are for the folders of other accounts.
	if want[CalendarDir] {
		add("Calendars.ReadWrite", "Calendars.ReadWrite.Shared")
	}
	if want[ContactsDir] {
		add("Contacts.ReadWrite", "Contacts.ReadWrite.Shared")
	}
	return strings.Join(out, " ")
}

func (p *RestorePlan) scopes() []string {
	var out []string
	if g := p.graphScopes(); g != "" {
		out = append(out, g)
	}
	if slices.ContainsFunc(p.parts, func(x *restorePart) bool { return x.kind == MailDir }) {
		out = append(out, imapScope)
	}
	return out
}

// Run restores the plan from r. An error means that it ended early; the
// result tells what was restored until then.
func (rs *RestoreSession) Run(ctx context.Context, r *repo.Repository) (*RestoreResult, error) {
	x := rs.x
	x.r = r
	x.name = RestorePrefix + " " + time.Now().Format("2006-01-02 1504")
	x.plan.unread = func(comps []string, err error) {
		x.fail(strings.Join(comps, "/"), fmt.Errorf("the folder cannot be read from the backup: %w", err))
	}
	x.progress()
	var fatal error
	for _, part := range x.plan.parts {
		at := strings.Join(part.comps, "/")
		if part.original && part.id == "" {
			x.byAddress(part)
		}
		var err error
		switch part.kind {
		case MailDir:
			err = x.mail(ctx, part)
		case OneDriveDir, SharePointDir:
			err = x.drive(ctx, part)
		case CalendarDir:
			err = x.calendars(ctx, part)
		case ContactsDir:
			err = x.contacts(ctx, part)
		default:
			err = &stopPart{errors.New("BackupZit does not know how to restore this folder")}
		}
		var sp *stopPart
		if errors.As(err, &sp) && ctx.Err() == nil {
			x.fail(at, sp.err)
			continue
		}
		if err != nil {
			if fatal = err; ctx.Err() != nil {
				fatal = ctx.Err()
			} else {
				fatal = errors.New(x.s.scrub(fmt.Sprintf("%s: %v", at, err)))
			}
			break
		}
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	res := x.res
	res.Items, res.Bytes, res.Folders, res.ZonelessSeries = x.items.Load(), x.bytes.Load(), x.folders.Load(), x.zoneless.Load()
	if x.more > 0 {
		res.Errors = append(res.Errors, fmt.Sprintf("... and %d more", x.more))
	}
	x.s.mu.Lock()
	res.Throttled, res.Waited = x.s.throttled, x.s.waited
	x.s.mu.Unlock()
	return res, fatal
}

func (x *restore) progress() {
	if p := x.plan.opts.Progress; p != nil {
		p(x.bytes.Load(), max(x.plan.bytes, x.bytes.Load()), x.items.Load())
	}
}

// fail records an item (or part) that was not restored.
func (x *restore) fail(at string, err error) {
	text := x.s.scrub(fmt.Sprintf("%s: %v", at, err))
	x.mu.Lock()
	defer x.mu.Unlock()
	if len(x.res.Errors) >= MaxRestoreErrors {
		x.more++
		return
	}
	x.res.Errors = append(x.res.Errors, text)
}

func (x *restore) place(format string, a ...any) {
	x.mu.Lock()
	x.res.Places = append(x.res.Places, fmt.Sprintf(format, a...))
	x.mu.Unlock()
}

// sent counts restored bytes, for the progress (negative: they go again).
func (x *restore) sent(n int64) {
	x.bytes.Add(uint64(n)) // #nosec G115 -- wraps around to subtract
	x.progress()
}

// maxBadReads is how many items in a row may be unreadable in the backup
// before the storage counts as gone.
const maxBadReads = 20

// each runs fn for the files of a folder on up to n goroutines. An error of
// one item is recorded and the others go on; one that ends the part or the
// run stops them. fn counts the bytes.
func (x *restore) each(run context.Context, n int, comps []string, files []*repo.Node, fn func(ctx context.Context, worker int, f *repo.Node) error) error {
	ctx, cancel := context.WithCancel(run)
	defer cancel()
	at := strings.Join(comps, "/")
	var stop error
	var once sync.Once
	var next atomic.Int64
	var wg sync.WaitGroup
	for w := range min(n, len(files)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				i := int(next.Add(1)) - 1
				if i >= len(files) || ctx.Err() != nil {
					return
				}
				err := fn(ctx, w, files[i])
				var se *sourceError
				bad := errors.As(err, &se)
				if !bad {
					x.badReads.Store(0)
				} else if x.badReads.Add(1) >= maxBadReads {
					once.Do(func() { stop = fmt.Errorf("the backup cannot be read any more: %w", err); cancel() })
					return
				}
				if err == nil {
					x.items.Add(1)
					x.progress()
					continue
				}
				var sp *stopPart
				if ctx.Err() != nil || errors.As(err, &sp) || errors.Is(err, errSignInLost) || errors.Is(err, errGate) {
					once.Do(func() { stop = err; cancel() })
					return
				}
				x.fail(at+"/"+files[i].Name, err)
			}
		}()
	}
	wg.Wait()
	if stop == nil {
		return run.Err()
	}
	return stop
}

// content reads a file of the backup piece by piece.
type content struct {
	ctx context.Context
	r   *repo.Repository
	ids []repo.ID
	buf []byte
}

func (x *restore) open(ctx context.Context, f *repo.Node) *content {
	return &content{ctx: ctx, r: x.r, ids: f.Content}
}

func (c *content) Read(p []byte) (int, error) {
	for len(c.buf) == 0 {
		if len(c.ids) == 0 {
			return 0, io.EOF
		}
		b, err := c.r.LoadBlob(c.ctx, repo.DataBlob, c.ids[0])
		if err != nil {
			if c.ctx.Err() != nil {
				return 0, c.ctx.Err()
			}
			return 0, &sourceError{err}
		}
		c.ids, c.buf = c.ids[1:], b
	}
	n := copy(p, c.buf)
	c.buf = c.buf[n:]
	return n, nil
}

// small reads a calendar entry or contact.
func (x *restore) small(ctx context.Context, f *repo.Node) ([]byte, error) {
	const most = 32 << 20
	if f.Size > most {
		return nil, errors.New("larger than 32 MiB")
	}
	var b bytes.Buffer
	if _, err := io.Copy(&b, io.LimitReader(x.open(ctx, f), most)); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// ---- mail

// Exchange Online takes messages up to 150 MB; a message near it is refused
// by the server itself, with its own reason.
const maxMessage = 150 << 20

// mailWorkers is how many connections add messages to one mailbox.
const mailWorkers = 4

type mailer struct {
	x *restore
	// ctx is the run's: a connection outlives the folder it was made for.
	ctx   context.Context
	user  string
	conns [mailWorkers]*imapConn
}

func (x *restore) mail(ctx context.Context, part *restorePart) error {
	if err := x.checkHolder(part); err != nil {
		return err
	}
	m := &mailer{x: x, ctx: ctx, user: part.to}
	defer func() {
		for _, c := range m.conns {
			if c != nil {
				c.logout()
			}
		}
	}()
	// The first connection makes the folders.
	root, delim := x.name, ""
	err := m.with(ctx, 0, func(c *imapConn) (bool, error) {
		delim = c.delim
		for i := 2; ; i++ {
			there, err := c.exists(root)
			if err != nil || !there {
				return false, err
			}
			root = fmt.Sprintf("%s (%d)", x.name, i)
		}
	})
	if err != nil {
		var sp *stopPart
		if errors.As(err, &sp) {
			err = sp.err
		}
		return partErr(err, "the restore account cannot open the mailbox "+part.to+" (it needs Full Access to it, and IMAP must be on for the mailbox)")
	}
	made := map[string]bool{}
	folder := func(comps []string) (string, error) {
		name := root
		for i := 0; ; i++ {
			if !made[name] {
				if err := m.with(ctx, 0, func(c *imapConn) (bool, error) { return false, c.create(name) }); err != nil {
					var ie *imapError
					if !errors.As(err, &ie) || !ie.has("exists") { // made by a try whose answer was lost
						return "", err
					}
				}
				made[name] = true
				x.folders.Add(1)
				if i == 0 {
					x.place("mail folder %q in the mailbox %s", root, part.to)
				}
			}
			if i == len(comps) {
				return name, nil
			}
			name += delim + strings.ReplaceAll(comps[i], delim, "_")
		}
	}
	return x.plan.walk(ctx, x.r, part, func(comps []string, files []*repo.Node) error {
		name, err := folder(comps[2:])
		if err != nil {
			var ie *imapError
			if len(made) > 0 && errors.As(err, &ie) && !ie.full() {
				x.fail(strings.Join(comps, "/"), fmt.Errorf("the folder could not be made, its %d messages were not restored: %w", len(files), err))
				return nil
			}
			return partErr(err, "the mail folder for the restore could not be made")
		}
		return x.each(ctx, mailWorkers, comps, files, func(ctx context.Context, w int, f *repo.Node) error { return m.add(ctx, w, name, f) })
	})
}

// partErr makes the failure of a mailbox, drive or calendar end this part
// only, unless the whole run is over.
func partErr(err error, what string) error {
	var sp *stopPart
	if err == nil || errors.Is(err, errSignInLost) || errors.Is(err, errGate) || errors.Is(err, context.Canceled) || errors.As(err, &sp) {
		return err
	}
	return &stopPart{fmt.Errorf("%s: %w", what, err)}
}

// maxLost is how often one message may cost the connection before it is
// left out: another try can put it into the mailbox twice, when only the
// answer was lost.
const maxLost = 3

// lostError is a call that ended the connection maxLost times.
type lostError struct{ err error }

func (e *lostError) Error() string {
	return fmt.Sprintf("tried %d times, each time %v", maxLost, e.err)
}
func (e *lostError) Unwrap() error { return e.err }

// with runs fn on the worker's connection, connecting first if needed and
// again, with a fresh token, after the connection broke; fn reports whether
// it did. An answer of the server to wait is followed.
func (m *mailer) with(ctx context.Context, w int, fn func(*imapConn) (broken bool, err error)) error {
	refused, lost := "", 0
	for try := 0; ; try++ {
		err := func() error {
			if m.conns[w] == nil {
				tok, err := m.x.s.token(ctx, imapScope, refused)
				if err != nil {
					return err
				}
				c, err := dialIMAP(m.ctx, m.user, tok)
				if err != nil {
					var ie *imapError
					if errors.As(err, &ie) && !ie.busy() {
						if refused != "" {
							return &stopPart{err}
						}
						refused = tok // ended early, or no access: once more
					}
					return err
				}
				m.conns[w] = c
			}
			broken, err := fn(m.conns[w])
			var ie *imapError
			if err != nil && (broken || !errors.As(err, &ie)) {
				m.conns[w].close()
				m.conns[w] = nil
				var se *sourceError
				if lost++; lost == maxLost && !errors.As(err, &se) {
					return &lostError{err}
				}
			}
			return err
		}()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var ie *imapError
		var se *sourceError
		var sp *stopPart
		var le *lostError
		answered := errors.As(err, &ie) && !ie.busy() && m.conns[w] != nil
		if answered || try >= maxTries || errors.As(err, &se) || errors.As(err, &sp) || errors.As(err, &le) || errors.Is(err, errSignInLost) || errors.Is(err, errGate) {
			return err
		}
		wait := retryWait(try, "")
		if ie != nil && ie.busy() {
			m.x.s.slowed(wait)
		}
		if err := sleep(ctx, wait); err != nil {
			return err
		}
	}
}

// add puts one message into a folder.
func (m *mailer) add(ctx context.Context, w int, folder string, f *repo.Node) error {
	if f.Size == 0 {
		return errors.New("the message is empty in the backup")
	}
	if f.Size > maxMessage {
		return fmt.Errorf("the message is larger (%d MiB) than Exchange Online takes", f.Size>>20)
	}
	err := m.with(ctx, w, func(c *imapConn) (bool, error) {
		if c.limit > 0 && int64(f.Size) > c.limit { // #nosec G115 -- at most maxMessage
			return false, &imapError{"NO", fmt.Sprintf("the message has %d bytes, the mailbox takes %d", f.Size, c.limit)}
		}
		src := m.x.open(ctx, f)
		head := make([]byte, 32<<10)
		n, err := io.ReadFull(src, head)
		if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
			return false, &sourceError{err}
		}
		head = head[:n]
		return c.append(folder, messageDate(f, head), int64(f.Size), io.MultiReader(bytes.NewReader(head), src)) // #nosec G115 -- at most maxMessage
	})
	var ie *imapError
	switch {
	case errors.As(err, &ie) && ie.full():
		return &stopPart{fmt.Errorf("the mailbox is full: %w", err)}
	case err != nil && ie == nil && ctx.Err() == nil:
		var se *sourceError
		var le *lostError
		if !errors.As(err, &se) && !errors.As(err, &le) {
			return partErr(err, "the connection to the mailbox "+m.user+" failed")
		}
	}
	if err == nil {
		m.x.sent(int64(f.Size)) // #nosec G115 -- at most maxMessage
	}
	return err
}

// messageDate is when a message arrived: the backup names its file by that
// minute, and the header has the seconds. Its modification time is only the
// last choice: reading or flagging the message changed it.
func messageDate(f *repo.Node, head []byte) time.Time {
	var named time.Time
	if len(f.Name) > 15 {
		named, _ = time.Parse("2006-01-02 1504", f.Name[:15])
	}
	received, date := headerDates(head)
	for _, t := range []time.Time{received, date} {
		if !t.IsZero() && (named.IsZero() || t.UTC().Truncate(time.Minute).Equal(named)) {
			return t.UTC()
		}
	}
	if !named.IsZero() && named.Year() > 1970 {
		return named
	}
	return f.ModTime.UTC()
}

// ---- OneDrive and SharePoint libraries

// siteDrivesPath addresses a site's libraries by the site's ID, or by its
// address when id is empty.
func siteDrivesPath(site, id string) (string, error) {
	if id != "" {
		return "/sites/" + url.PathEscape(id) + "/drives?$select=id,name", nil
	}
	u, err := url.Parse(site)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("%.200q is not a site address", site)
	}
	p := "/sites/" + url.PathEscape(u.Host)
	if rel := strings.TrimRight(u.Path, "/"); rel != "" {
		p += ":" + (&url.URL{Path: rel}).EscapedPath() + ":"
	}
	return p + "/drives?$select=id,name", nil
}
