package m365

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"sort"
	"strings"

	"github.com/max-zit/backupzit/internal/repo"
)

// SharePoint sites are backed up library by library: every document
// library of a site is a drive, read like a OneDrive. Personal sites
// (OneDrive) are left out; they belong to the accounts.

// Site is a SharePoint site.
type Site struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	DisplayName string `json:"displayName"`
	WebURL      string `json:"webUrl"`
}

// Drive is a document library of a site.
type Drive struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	DriveType string `json:"driveType"`
}

// personal reports a OneDrive (personal site).
func (s Site) personal() bool {
	return strings.Contains(strings.ToLower(s.WebURL), "-my.sharepoint.com/")
}

// Sites lists the SharePoint sites of the tenant, without personal sites.
func (c *Client) Sites(ctx context.Context) ([]Site, error) {
	all, err := listAll[Site](ctx, c, "/sites/getAllSites?$top=500&$select=id,name,displayName,webUrl")
	if err != nil {
		return nil, err
	}
	out := all[:0]
	for _, s := range all {
		if !s.personal() && s.WebURL != "" {
			out = append(out, s)
		}
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].WebURL) < strings.ToLower(out[j].WebURL) })
	return out, nil
}

// SiteByURL looks up a site by its address, e.g.
// https://contoso.sharepoint.com/sites/sales.
func (c *Client) SiteByURL(ctx context.Context, raw string) (Site, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return Site{}, fmt.Errorf("%q is not a site address", raw)
	}
	p := "/sites/" + url.PathEscape(u.Host)
	if rel := strings.TrimRight(u.Path, "/"); rel != "" {
		p += ":" + (&url.URL{Path: rel}).EscapedPath() + ":"
	}
	var s Site
	err = c.getJSON(ctx, p+"?$select=id,name,displayName,webUrl", &s)
	return s, err
}

// siteByID reads a site by its identifier, which stays when its address changes.
func (c *Client) siteByID(ctx context.Context, id string) (s Site, err error) {
	err = c.getJSON(ctx, "/sites/"+url.PathEscape(id)+"?$select=id,name,displayName,webUrl", &s)
	return s, err
}

// siteID is the identifier the previous backup noted for the site at addr.
func (p past) siteID(addr string) string {
	for f, u := range p.urls {
		if _, gone := p.gone[u]; !gone && listed([]string{addr}, u) {
			return p.ids[SharePointDir+"/"+f]
		}
	}
	return ""
}

func (c *Client) siteDrives(ctx context.Context, site string) ([]Drive, error) {
	return listAll[Drive](ctx, c, "/sites/"+url.PathEscape(site)+"/drives?$top=100&$select=id,name,driveType")
}

// sharePoint backs up the document libraries of the job's sites (every
// site of the tenant when none are named). It returns the SharePoint
// folder and the addresses of the sites backed up. top is the previous backup.
func (b *backup) sharePoint(ctx context.Context, top *repo.Tree, past past, res *Result) (repo.Node, []string, error) {
	ptree := b.subtree(ctx, top, SharePointDir)
	var sites []Site
	type unreadSite struct {
		addr string
		err  error
	}
	var unread []unreadSite
	var tenant []Site
	var notFound []string
	if len(b.opts.Sites) == 0 {
		all, err := b.c.Sites(ctx)
		if err != nil {
			if isDenied(err) {
				return repo.Node{}, nil, fmt.Errorf("list the SharePoint sites: %w (grant the application permission Sites.Read.All with admin consent)", err)
			}
			return repo.Node{}, nil, fmt.Errorf("list the SharePoint sites: %w", err)
		}
		tenant = all
		for _, s := range all {
			if !listed(b.opts.ExcludeSites, s.WebURL) {
				sites = append(sites, s)
			}
		}
	} else {
		for _, raw := range b.opts.Sites {
			s, err := b.c.SiteByURL(ctx, raw)
			if id := past.siteID(raw); IsNotFound(err) && id != "" { // its address was changed
				if s, err = b.c.siteByID(ctx, id); err == nil {
					res.Renamed = append(res.Renamed, raw+" → "+s.WebURL)
					s.WebURL = raw
				}
			}
			switch {
			case err == nil:
				if !slices.ContainsFunc(sites, func(x Site) bool { return x.ID == s.ID }) { // named by both addresses
					sites = append(sites, s)
				}
			case isDenied(err):
				return repo.Node{}, nil, fmt.Errorf("read the SharePoint site %s: %w (grant the application permission Sites.Read.All with admin consent)", raw, err)
			case IsNotFound(err):
				notFound = append(notFound, raw)
			case ctx.Err() != nil:
				return repo.Node{}, nil, ctx.Err()
			default:
				unread = append(unread, unreadSite{raw, err})
			}
		}
	}
	t := &repo.Tree{}
	used := map[string]bool{}
	b.siteURLs = map[string]string{}
	var done []string
	for _, x := range unread {
		// Its folder is known by the address the previous backup noted.
		name := ""
		if b.opts.Parent != nil {
			for n, addr := range b.opts.Parent.M365Sites {
				if listed([]string{addr}, x.addr) {
					name = n
				}
			}
		}
		if name == "" {
			b.addError(x.addr, x.err)
			continue
		}
		n, ok, err := b.keep(ctx, x.addr, name, b.subtree(ctx, ptree, name), x.err)
		if err != nil {
			return repo.Node{}, nil, err
		}
		if ok {
			used[strings.ToLower(name)] = true
			t.Nodes = append(t.Nodes, n)
			done = append(done, x.addr)
			b.siteURLs[name] = x.addr
			b.noteID(SharePointDir+"/"+name, past.ids[SharePointDir+"/"+name])
		}
	}
	all := len(b.opts.Sites) == 0
	// The names first, in order: they must not depend on which site is read
	// faster.
	type place struct{ name, prev string }
	places := make([]place, len(sites))
	present := map[string]bool{}
	for i, s := range sites {
		name := uniqueName(used, siteName(s))
		places[i] = place{name, past.siteFolder(s, name)}
	}
	// A site that is there again, also one the job names, ends its removal. An
	// address given to a new site: the old one stays beside it.
	reused := map[string]bool{}
	for _, s := range append(append([]Site(nil), sites...), tenant...) {
		if listed(b.opts.Forget, s.WebURL) && !listed(b.back, s.WebURL) {
			b.back = append(b.back, s.WebURL)
		}
		for f, u := range past.urls {
			if id := past.ids[SharePointDir+"/"+f]; listed([]string{u}, s.WebURL) && id != s.ID {
				reused[f] = true
			}
		}
	}
	for _, s := range tenant {
		present[past.siteFolder(s, siteName(s))] = true
	}
	taken := map[string]bool{}
	for _, x := range places {
		present[x.prev], taken[x.name] = true, true
	}
	for _, n := range t.Nodes { // read above from the previous backup
		present[n.Name], taken[n.Name] = true, true
	}
	var prevID *repo.ID
	if top != nil {
		if n := top.Find(SharePointDir); n != nil {
			prevID = n.Subtree
		}
	}
	kept, err := b.goneSites(ctx, t, ptree, prevID, past, present, taken, reused, notFound, all)
	if err != nil {
		return repo.Node{}, nil, err
	}
	done = append(done, kept...)
	nodes := make([]*repo.Node, len(sites))
	if err := each(ctx, len(sites), parallelAccounts, func(ctx context.Context, i int) error {
		if err := b.unreadable(); err != nil {
			return err
		}
		n, ok, err := b.site(ctx, sites[i], places[i].name, b.subtree(ctx, ptree, places[i].prev), !all)
		if ok {
			nodes[i] = &n
		}
		return err
	}); err != nil {
		return repo.Node{}, nil, err
	}
	for i, n := range nodes {
		if n == nil {
			continue
		}
		t.Nodes = append(t.Nodes, *n)
		done = append(done, sites[i].WebURL)
		b.siteURLs[places[i].name] = sites[i].WebURL
		b.noteID(SharePointDir+"/"+places[i].name, sites[i].ID)
	}
	n, err := b.dirNode(ctx, SharePointDir, t)
	return n, done, err
}

// site stores the document libraries of a site; ptree is what the previous
// backup has of it. ok is false when there is nothing to store.
func (b *backup) site(ctx context.Context, s Site, name string, ptree *repo.Tree, explicit bool) (repo.Node, bool, error) {
	at := SharePointDir + "/" + name
	drives, err := b.c.siteDrives(ctx, s.ID)
	if IsLocked(err) {
		return b.lockedDrive(ctx, s.WebURL, at, name, ptree, explicit)
	}
	if err != nil {
		if ctx.Err() != nil {
			return repo.Node{}, false, ctx.Err()
		}
		return b.keep(ctx, at, name, ptree, err)
	}
	if len(drives) == 0 && ptree != nil && len(ptree.Nodes) > 0 {
		return b.keep(ctx, at, name, ptree, errors.New("Microsoft 365 lists no document libraries of this site any more; their last state is kept"))
	}
	if len(drives) == 0 {
		return repo.Node{}, false, nil // e.g. the search center: no document libraries
	}
	sort.Slice(drives, func(i, j int) bool { return drives[i].Name < drives[j].Name })
	st := &repo.Tree{}
	used := map[string]bool{}
	for _, d := range drives {
		dn := uniqueName(used, cleanName(d.Name, 120))
		sub, err := b.wholeDrive(ctx, d.ID, at+"/"+dn, b.subtree(ctx, ptree, dn))
		if errors.Is(err, errDriveLocked) { // locks are per site
			return b.lockedDrive(ctx, s.WebURL, at, name, ptree, explicit)
		}
		if err != nil {
			return repo.Node{}, false, err
		}
		n, err := b.dirNode(ctx, dn, sub)
		if err != nil {
			return repo.Node{}, false, err
		}
		st.Nodes = append(st.Nodes, n)
	}
	n, err := b.dirNode(ctx, name, st)
	return n, err == nil, err
}

// siteName names a site's folder: its title, or its address path.
func siteName(s Site) string {
	if n := strings.TrimSpace(s.DisplayName); n != "" {
		return cleanName(n, 120)
	}
	if u, err := url.Parse(s.WebURL); err == nil {
		if p := strings.Trim(u.Path, "/"); p != "" {
			return cleanName(strings.ReplaceAll(p, "/", "-"), 120)
		}
		return cleanName(u.Host, 120)
	}
	return cleanName(s.Name, 120)
}
