package m365

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/max-zit/backupzit/internal/repo"
)

// Accounts and sites that are no longer in Microsoft 365 (0.84). Before, one
// that was deleted there was simply missing in the next backup, and the
// retention removed the last copy of its data some weeks later. Now its last
// state stays in every new backup (it takes no more space) until an
// administrator removes it (Options.Forget), also when the job no longer covers
// it: it was changed to a list, leaves it out or no longer backs up accounts or
// sites at all. An account that was renamed is recognized by its ID and is not
// gone.

// Gone is an account (address) or site (web address) whose last state is kept.
type Gone struct {
	Name string
	// Since is when a backup saw it last.
	Since time.Time
}

// parallelAccounts is how many accounts or sites are read at once. The limit
// of Exchange Online (four requests) is per mailbox.
const parallelAccounts = 4

func accountFolder(upn string) string { return cleanName(strings.ToLower(upn), 200) }

// past is what the previous backup holds.
type past struct {
	at      time.Time
	folders []string          // top folders of accounts, and SharePointDir/<site>
	ids     map[string]string // ID by folder
	byID    map[string]string
	urls    map[string]string // address by site folder (without SharePointDir)
	gone    map[string]time.Time
}

func (b *backup) pastOf(ptree *repo.Tree) past {
	p := past{ids: map[string]string{}, byID: map[string]string{}, urls: map[string]string{}, gone: map[string]time.Time{}}
	if ptree == nil || b.opts.Parent == nil {
		return p
	}
	p.at = b.opts.Parent.Time
	for _, n := range ptree.Nodes {
		if n.Type == repo.NodeDir && n.Name != SharePointDir {
			p.folders = append(p.folders, n.Name)
		}
	}
	for f, id := range b.opts.Parent.M365IDs {
		p.ids[f], p.byID[id] = id, f
	}
	for n, u := range b.opts.Parent.M365Sites {
		p.urls[n] = u
	}
	for n, t := range b.opts.Parent.M365Gone {
		p.gone[n] = t
	}
	return p
}

// folder is the folder of the previous backup that holds the account or site
// with this ID, whose folder is called name now ("": none).
func (p past) folder(id, name string) string {
	if f, ok := p.byID[id]; ok {
		return f
	}
	if p.ids[name] != "" {
		return "" // somebody else's: one deleted and created anew
	}
	if _, gone := p.gone[name]; gone {
		return "" // kept without its ID: it cannot be told that it is the same
	}
	return name // from a backup without IDs, or new
}

func (p past) since(name string) time.Time {
	if t, ok := p.gone[name]; ok {
		return t
	}
	return p.at
}

func (b *backup) noteID(folder, id string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.ids == nil {
		b.ids = map[string]string{}
	}
	if id != "" {
		b.ids[folder] = id
	}
}

func (b *backup) noteGone(name string, since time.Time) {
	if b.gone == nil {
		b.gone = map[string]time.Time{}
	}
	b.gone[name] = since
}

// goneAccounts adds the last state of the accounts to root that the previous
// backup holds and the tenant no longer has. tenant are all its accounts (all
// accounts mode), notFound the names of the job it does not know. A job without
// accounts only carries on those that were gone before.
func (b *backup) goneAccounts(ctx context.Context, root *repo.Tree, p past, accounts, tenant []User, notFound []string, all bool) error {
	present, taken := map[string]bool{}, map[string]bool{}
	back := map[string]bool{}
	for _, u := range append(append([]User(nil), accounts...), tenant...) {
		if f := accountFolder(u.UserPrincipalName); listed(b.opts.Forget, f) && !back[f] {
			back[f] = true
			b.back = append(b.back, f)
		}
		if f := p.folder(u.ID, accountFolder(u.UserPrincipalName)); f != "" {
			present[f] = true
		}
	}
	for _, u := range accounts {
		taken[accountFolder(u.UserPrincipalName)] = true
	}
	wanted := map[string]bool{}
	if !all {
		// The address of an account that was deleted can have been given to a
		// new one: the old one stays beside it.
		named := map[string]bool{}
		if b.opts.accounts() {
			for _, name := range b.opts.Users {
				named[accountFolder(name)] = true
			}
		}
		for _, f := range p.folders {
			if _, gone := p.gone[f]; named[f] || gone && named[formerOf(f)] {
				wanted[f] = true
			}
		}
		for _, name := range notFound {
			f, held := accountFolder(name), false
			for _, x := range p.folders {
				held = held || x == f
			}
			if !held {
				if !listed(b.opts.Forget, name) {
					b.addError(name, errors.New("no such account in the tenant"))
				}
				continue
			}
			wanted[f] = true
		}
	}
	lost, known := 0, 0
	for _, f := range p.folders {
		if present[f] {
			known++
			continue
		}
		covered := (all || wanted[f]) && !listed(b.opts.ExcludeUsers, f)
		_, before := p.gone[f]
		if listed(b.opts.Forget, f) || !covered && !before {
			continue
		}
		if covered && (!before || b.lately(p.since(f))) {
			lost++
		}
		if err := b.carryOn(ctx, root, b.opts.Parent.Tree, "", f, taken, p, f, false); err != nil {
			return err
		}
	}
	if manyLost(lost, known) {
		b.addError("accounts", fmt.Errorf("Microsoft 365 no longer lists %d accounts at once; their last state is kept. If nobody deleted them, check the permission User.Read.All of the app", lost))
	}
	return nil
}

// lately tells whether an account or site disappeared in the last two weeks:
// so long a listing that is suddenly much shorter is a warning on every run.
func (b *backup) lately(since time.Time) bool { return b.start.Sub(since) < 14*24*time.Hour }

func manyLost(lost, known int) bool { return lost >= 3 && lost > known }

// formerOf is the name a kept folder had before carryOn renamed it.
func formerOf(f string) string {
	if i := strings.LastIndex(f, " (former"); i > 0 && strings.HasSuffix(f, ")") {
		return f[:i]
	}
	return f
}

// carryOn puts the folder f of a tree of the previous backup into t. prefix is
// the folder of t in the snapshot, name what the console calls it.
func (b *backup) carryOn(ctx context.Context, t *repo.Tree, from repo.ID, prefix, f string, taken map[string]bool, p past, name string, sameAddress bool) error {
	src := b.subtree(ctx, &repo.Tree{Nodes: []repo.Node{{Name: "/", Type: repo.NodeDir, Subtree: &from}}}, "/")
	if src == nil {
		return ctx.Err() // told by prevUnread
	}
	n := src.Find(f)
	st := b.subtree(ctx, src, f)
	if n == nil || st == nil {
		return ctx.Err()
	}
	node := *n
	since := p.since(name)
	if taken[f] { // one of the same name was created since
		node.Name = f + " (former)"
		// A name an administrator removed would be left out the next time.
		for i := 2; taken[node.Name] || t.Has(node.Name) || listed(b.opts.Forget, name+strings.TrimPrefix(node.Name, f)); i++ {
			node.Name = fmt.Sprintf("%s (former %d)", f, i)
		}
		// Its own name from now on, for a site too when the new one has the
		// address: the two must never be taken for each other.
		if name == f || sameAddress {
			name += strings.TrimPrefix(node.Name, f)
		}
	}
	taken[node.Name] = true
	t.Nodes = append(t.Nodes, node)
	b.count(func(s *repo.SnapshotStats) { s.Dirs++ })
	b.noteID(prefix+node.Name, p.ids[prefix+f])
	if prefix != "" {
		b.siteURLs[node.Name] = name
	}
	b.noteGone(name, since)
	return b.countKept(ctx, st)
}

// siteFolder is the folder of the previous backup that holds site s, which is
// called name now.
func (p past) siteFolder(s Site, name string) string {
	if f, ok := p.byID[s.ID]; ok {
		return strings.TrimPrefix(f, SharePointDir+"/")
	}
	for f, u := range p.urls { // from a backup without IDs
		if _, gone := p.gone[u]; gone {
			continue // cannot be told that it is the same
		}
		if listed([]string{u}, s.WebURL) && p.ids[SharePointDir+"/"+f] == "" {
			return f
		}
	}
	if p.ids[SharePointDir+"/"+name] != "" || p.urls[name] != "" {
		return ""
	}
	return name
}

// keptSites is the SharePoint folder of a job that no longer backs up sites: the
// sites that were gone before. sites is empty when there are none.
func (b *backup) keptSites(ctx context.Context, top *repo.Tree, p past) (n repo.Node, sites []string, err error) {
	ptree := b.subtree(ctx, top, SharePointDir)
	if ptree == nil {
		return n, nil, ctx.Err()
	}
	b.siteURLs = map[string]string{}
	t := &repo.Tree{}
	none := map[string]bool{}
	sites, err = b.goneSites(ctx, t, ptree, top.Find(SharePointDir).Subtree, p, none, map[string]bool{}, none, nil, false)
	if err != nil || len(sites) == 0 {
		return n, nil, err
	}
	n, err = b.dirNode(ctx, SharePointDir, t)
	return n, sites, err
}

// goneSites is goneAccounts for the sites; ptree is the SharePoint folder of
// the previous backup.
func (b *backup) goneSites(ctx context.Context, t, ptree *repo.Tree, ptreeID *repo.ID, p past, present, taken, reused map[string]bool, notFound []string, all bool) (kept []string, err error) {
	if ptree != nil && ptreeID != nil {
		var names []string
		for _, n := range ptree.Nodes {
			if n.Type == repo.NodeDir {
				names = append(names, n.Name)
			}
		}
		sort.Strings(names)
		lost, known := 0, 0
		defer func() {
			if manyLost(lost, known) {
				b.addError(SharePointDir, fmt.Errorf("Microsoft 365 no longer lists %d sites at once; their last state is kept. If nobody deleted them, check the permission Sites.Read.All of the app", lost))
			}
		}()
		for _, f := range names {
			addr := p.urls[f]
			if addr == "" {
				addr = f
			}
			forget := listed(b.opts.Forget, addr)
			_, before := p.gone[addr]
			if present[f] {
				known++
				continue
			}
			// Beside a site the job names, whose address it had before.
			former := before && listed(b.opts.Sites, formerOf(addr)) && formerOf(addr) != addr
			covered := (all || listed(notFound, addr) || reused[f] || former) && !listed(b.opts.ExcludeSites, addr)
			if forget || !covered && !before {
				continue
			}
			if covered && (!before || b.lately(p.since(addr))) {
				lost++
			}
			had := len(t.Nodes)
			if err := b.carryOn(ctx, t, *ptreeID, SharePointDir+"/", f, taken, p, addr, reused[f]); err != nil {
				return nil, err
			}
			if len(t.Nodes) > had {
				kept = append(kept, b.siteURLs[t.Nodes[had].Name])
			}
		}
	}
	for _, raw := range notFound {
		if !listed(kept, raw) && !listed(b.opts.Forget, raw) {
			b.addError(raw, errors.New("no such SharePoint site"))
		}
	}
	return kept, nil
}
