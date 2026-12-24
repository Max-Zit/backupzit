package gws

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/max-zit/backupzit/internal/repo"
)

// Drive is listed flat, a thousand files a page, and the folders are put
// together from the parents of the entries: one request for each folder
// would take hours in a large drive.

// OtherDir holds what is in no folder the account can read.
const OtherDir = "Other files"

const (
	googleTypes  = "application/vnd.google-apps."
	folderType   = googleTypes + "folder"
	shortcutType = googleTypes + "shortcut"
)

// exports are the formats Google's own documents are downloaded in.
var exports = map[string]struct{ mime, ext string }{
	googleTypes + "document":     {"application/vnd.openxmlformats-officedocument.wordprocessingml.document", ".docx"},
	googleTypes + "spreadsheet":  {"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", ".xlsx"},
	googleTypes + "presentation": {"application/vnd.openxmlformats-officedocument.presentationml.presentation", ".pptx"},
	googleTypes + "drawing":      {"image/svg+xml", ".svg"},
	googleTypes + "script":       {"application/vnd.google-apps.script+json", ".json"},
}

// Limits of a drive: Google allows 100 nested folders; what is deeper than
// maxDriveDepth goes to OtherDir. Variables for tests.
var (
	maxDriveDepth = 150
	maxDriveFiles = 5000000
)

type driveFile struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	MIME     string   `json:"mimeType"`
	Size     string   `json:"size"`
	Modified string   `json:"modifiedTime"`
	Parents  []string `json:"parents"`
	Caps     struct {
		Download *bool `json:"canDownload"`
	} `json:"capabilities"`
}

const driveFields = "nextPageToken,incompleteSearch,files(id,name,mimeType,size,modifiedTime,parents,capabilities/canDownload)"

// driveFiles lists files; q says which.
func (s *Session) driveFiles(ctx context.Context, q url.Values) ([]driveFile, error) {
	q.Set("pageSize", "1000")
	q.Set("fields", driveFields)
	var out []driveFile
	seen := map[string]bool{} // pages may overlap when files change meanwhile
	err := rawPages(ctx, s, DriveURL+"/drive/v3/files?"+q.Encode(), 0, func(page map[string]json.RawMessage) error {
		if string(page["incompleteSearch"]) == "true" {
			// Taking it for the whole drive would drop files from the backup.
			return errors.New("Google did not search the whole drive")
		}
		var fs []driveFile
		if raw := page["files"]; len(raw) > 0 && json.Unmarshal(raw, &fs) != nil {
			return errors.New("Google sent a list that cannot be read")
		}
		for _, f := range fs {
			if f.ID != "" && !seen[f.ID] {
				seen[f.ID] = true
				out = append(out, f)
			}
		}
		if len(out) > maxDriveFiles {
			return fmt.Errorf("more than %d files in one drive; stopped", maxDriveFiles)
		}
		return nil
	})
	// The order of the list is no order to rely on.
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, err
}

// myDrive stores the files an account owns.
func (b *backup) myDrive(ctx context.Context, u User, at string, ptree *repo.Tree) (*repo.Tree, error) {
	s := b.c.As(u.Email, ScopeDrive)
	var root struct {
		ID string `json:"id"`
	}
	if err := s.getJSON(ctx, DriveURL+"/drive/v3/files/root?fields=id", &root); err != nil {
		return nil, err
	}
	files, err := s.driveFiles(ctx, url.Values{"corpora": {"user"}, "q": {"'me' in owners and trashed=false"}})
	if err != nil {
		return nil, err
	}
	return b.driveTree(ctx, s, files, root.ID, at, ptree)
}

// driveLayout is which entries stand in which folder (by its ID); "" holds
// those of OtherDir.
type driveLayout map[string][]int

// layout puts the entries of a flat list into folders. Every entry is placed
// once, whatever the parents say: unknown parents, circles and folders
// nested too deep end in OtherDir.
func layout(files []driveFile, root string) driveLayout {
	folder := make(map[string]bool)
	for _, f := range files {
		if f.MIME == folderType {
			folder[f.ID] = true
		}
	}
	kids := map[string][]int{}
	var other []int
	for i, f := range files {
		parent := ""
		for _, p := range f.Parents {
			if p != "" && (p == root || folder[p]) {
				parent = p
				break
			}
		}
		if parent == "" {
			other = append(other, i)
		} else {
			kids[parent] = append(kids[parent], i)
		}
	}
	out := driveLayout{}
	placed := make([]bool, len(files))
	type place struct {
		id    string
		depth int
	}
	// walk places what is below a folder and returns the folders that are
	// too deep for it.
	walk := func(id string, depth int) (cut []int) {
		queue := []place{{id, depth}}
		for len(queue) > 0 {
			at := queue[0]
			queue = queue[1:]
			for _, i := range kids[at.id] {
				if placed[i] || files[i].ID == root {
					continue
				}
				if files[i].MIME == folderType {
					if at.depth+1 >= maxDriveDepth {
						cut = append(cut, i)
						continue
					}
					queue = append(queue, place{files[i].ID, at.depth + 1})
				}
				placed[i] = true
				out[at.id] = append(out[at.id], i)
			}
		}
		return cut
	}
	addOther := func(l []int) {
		for len(l) > 0 {
			i := l[0]
			l = l[1:]
			if placed[i] || files[i].ID == root {
				continue
			}
			placed[i] = true
			out[""] = append(out[""], i)
			if files[i].MIME == folderType {
				l = append(l, walk(files[i].ID, 1)...)
			}
		}
	}
	cut := walk(root, 0)
	addOther(append(other, cut...))
	for i := range files { // circles
		if !placed[i] {
			addOther([]int{i})
		}
	}
	return out
}

// driveTree stores the files of a drive in their folders.
func (b *backup) driveTree(ctx context.Context, s *Session, files []driveFile, root, at string, ptree *repo.Tree) (*repo.Tree, error) {
	if root == "" {
		return nil, errors.New("Google did not name the drive's root folder")
	}
	d := &driveRun{b: b, s: s, files: files, lay: layout(files, root)}
	t, err := d.folder(ctx, root, at, ptree, OtherDir)
	if err != nil {
		return nil, err
	}
	if len(d.lay[""]) > 0 {
		ot, err := d.folder(ctx, "", at+"/"+OtherDir, b.subtree(ctx, ptree, OtherDir))
		if err != nil {
			return nil, err
		}
		n, err := b.dirNode(ctx, OtherDir, ot)
		if err != nil {
			return nil, err
		}
		t.Nodes = append(t.Nodes, n)
	}
	b.mu.Lock()
	b.notExported += d.notExported
	b.mu.Unlock()
	return t, nil
}

type driveRun struct {
	b           *backup
	s           *Session
	files       []driveFile
	lay         driveLayout
	notExported int
}

// folder stores one folder of a drive and what is below it.
func (d *driveRun) folder(ctx context.Context, id, at string, ptree *repo.Tree, reserved ...string) (*repo.Tree, error) {
	var es []named
	var idx []int
	for _, i := range d.lay[id] {
		f := &d.files[i]
		e := named{id: f.ID, name: driveName(f.Name, ""), file: f.MIME != folderType}
		if f.MIME != folderType && strings.HasPrefix(f.MIME, googleTypes) {
			x, ok := exports[f.MIME]
			if !ok {
				if f.MIME != shortcutType {
					d.notExported++ // a form, site, map...: it has no file
				}
				continue
			}
			e.name = driveName(f.Name, x.ext)
		}
		es, idx = append(es, e), append(idx, i)
	}
	names := stableNames(es, reserved...)
	t := &repo.Tree{}
	var items []item
	for k, i := range idx {
		f := &d.files[i]
		if f.MIME != folderType {
			items = append(items, d.item(f, names[k]))
			continue
		}
		sub, err := d.folder(ctx, f.ID, at+"/"+names[k], d.b.subtree(ctx, ptree, names[k]))
		if err != nil {
			return nil, err
		}
		n, err := d.b.dirNode(ctx, names[k], sub)
		if err != nil {
			return nil, err
		}
		n.ModTime = stamp(parseTime(f.Modified))
		t.Nodes = append(t.Nodes, n)
	}
	nodes, err := d.b.files(ctx, at, items, ptree)
	if err != nil {
		return nil, err
	}
	t.Nodes = append(t.Nodes, nodes...)
	return t, nil
}

// driveName is the file name of an entry; ext is added unless it is there
// (exported documents). A long name keeps its extension.
func driveName(name, ext string) string {
	name = cleanName(name, 1000)
	if ext != "" && strings.EqualFold(name[max(0, len(name)-len(ext)):], ext) {
		ext = ""
	}
	if len([]rune(name)) > 200 {
		base, e := splitExt(name)
		name = cleanName(base, 200-len(e)) + e
	}
	return name + ext
}

// item is a file of a drive as it is stored.
func (d *driveRun) item(f *driveFile, name string) item {
	it := item{name: name, mtime: parseTime(f.Modified)}
	x, export := exports[f.MIME]
	if n, err := strconv.ParseInt(f.Size, 10, 64); !export && err == nil && n >= 0 {
		it.size, it.sized = n, true
	}
	file := DriveURL + "/drive/v3/files/" + url.PathEscape(f.ID)
	it.open = func(ctx context.Context) (io.ReadCloser, error) {
		if f.Caps.Download != nil && !*f.Caps.Download {
			return nil, errors.New("its owner or an administrator does not allow downloading it")
		}
		if !export {
			rc, err := d.s.open(ctx, file+"?alt=media&supportsAllDrives=true")
			var e *Error
			if errors.As(err, &e) && e.Reason == "cannotDownloadAbusiveFile" {
				return nil, errors.New("Google marks it as malware or spam and does not give it out")
			}
			return rc, err
		}
		rc, err := d.s.open(ctx, file+"/export?mimeType="+url.QueryEscape(x.mime))
		var e *Error
		if !errors.As(err, &e) || e.Reason != "exportSizeLimitExceeded" {
			return rc, err
		}
		// Over 10 MB only the link for browsers gives the document.
		var l struct {
			Links map[string]string `json:"exportLinks"`
		}
		if err := d.s.getJSON(ctx, file+"?supportsAllDrives=true&fields=exportLinks", &l); err != nil {
			return nil, err
		}
		if l.Links[x.mime] == "" {
			return nil, e
		}
		return d.s.openExportLink(ctx, l.Links[x.mime])
	}
	return it
}

// The hosts of an export link: the token goes only to the first, and what it
// redirects to is followed without it. Variables for tests.
var (
	exportHost = func(u *url.URL) bool {
		return u.Scheme == "https" && u.Host == "docs.google.com" && u.User == nil
	}
	exportRedirect = func(u *url.URL) bool {
		return u.Scheme == "https" && u.User == nil && u.Port() == "" &&
			(strings.HasSuffix(u.Host, ".google.com") || strings.HasSuffix(u.Host, ".googleusercontent.com"))
	}
)

// openExportLink downloads a document by its export link. The link comes
// from an answer, so it is held to Google's hosts; it can carry a secret of
// its own and stands in no error.
func (s *Session) openExportLink(ctx context.Context, link string) (io.ReadCloser, error) {
	first, err := url.Parse(link)
	if err != nil || !exportHost(first) {
		return nil, errors.New("refused to send the sign-in to an export link that is not Google's")
	}
	hc := &http.Client{Transport: s.c.http.Transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for try := 0; ; try++ {
		rc, wait, err := s.followExport(ctx, hc, first)
		var e *Error
		if err == nil || ctx.Err() != nil || try >= maxTries || !errors.As(err, &e) ||
			e.Status != http.StatusTooManyRequests && e.Status < 500 && !rateReason(e.Reason) {
			return rc, err
		}
		if err := sleep(ctx, retryWait(try, wait)); err != nil {
			return nil, err
		}
	}
}

func (s *Session) followExport(ctx context.Context, hc *http.Client, first *url.URL) (_ io.ReadCloser, retryAfter string, _ error) {
	tok, err := s.accessToken(ctx)
	if err != nil {
		return nil, "", err
	}
	u := first
	for hop := 0; hop < 6; hop++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return nil, "", errors.New("the export link cannot be read")
		}
		req.Header.Set("Accept-Encoding", "identity")
		if hop == 0 {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		resp, err := hc.Do(req)
		if err != nil {
			var ue *url.Error
			if errors.As(err, &ue) {
				err = ue.Err // without the address
			}
			return nil, "", fmt.Errorf("download by the export link: %w", err)
		}
		switch {
		case resp.StatusCode == http.StatusOK:
			// A sign-in or error page instead of the document.
			if mt, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type")); mt == "text/html" {
				_ = resp.Body.Close()
				return nil, "", errors.New("Google sent a web page instead of the document")
			}
			if enc := resp.Header.Get("Content-Encoding"); enc != "" && !strings.EqualFold(enc, "identity") {
				_ = resp.Body.Close()
				return nil, "", fmt.Errorf("the content Google sent has the unknown encoding %.40q", enc)
			}
			return resp.Body, "", nil
		case resp.StatusCode >= 300 && resp.StatusCode < 400:
			_ = resp.Body.Close()
			next, err := resp.Location()
			if err != nil || !exportRedirect(next) {
				return nil, "", errors.New("the export link leads to an address that is not Google's; not followed")
			}
			u = next
		default:
			e := readError(resp)
			_ = resp.Body.Close()
			return nil, resp.Header.Get("Retry-After"), e
		}
	}
	return nil, "", errors.New("the export link redirects too often")
}

// member is who may open a shared drive.
type member struct {
	Type    string `json:"type"`
	Role    string `json:"role"`
	Email   string `json:"emailAddress"`
	Deleted bool   `json:"deleted"`
}

// Roles in the order in which their holders are asked: managers see every
// folder, and a drive may forbid downloads to its readers.
var memberRank = map[string]int{"organizer": 1, "fileOrganizer": 2, "writer": 3, "commenter": 4, "reader": 5}

// maxMembers is how many members are tried.
const maxMembers = 5

// readers are the accounts to read a shared drive as, best first: the files
// can only be read by a member, not by an administrator as such.
func (b *backup) readers(ctx context.Context, id string, usable func(email string) bool) []string {
	q := url.Values{"useDomainAdminAccess": {"true"}, "supportsAllDrives": {"true"}, "pageSize": {"100"},
		"fields": {"nextPageToken,permissions(type,role,emailAddress,deleted)"}}
	var ms []member
	// Without the members the administrator may still be one.
	_ = pages(ctx, b.c.As(b.opts.Admin, ScopeDrive), DriveURL+"/drive/v3/files/"+url.PathEscape(id)+"/permissions?"+q.Encode(), "permissions", 0, func(p []member) error {
		for _, m := range p {
			if m.Type == "user" && !m.Deleted && memberRank[m.Role] > 0 && usable(m.Email) {
				ms = append(ms, m)
			}
		}
		return nil
	})
	sort.Slice(ms, func(i, j int) bool {
		if a, b := memberRank[ms[i].Role], memberRank[ms[j].Role]; a != b {
			return a < b
		}
		return ms[i].Email < ms[j].Email
	})
	var out []string
	for _, m := range ms[:min(len(ms), maxMembers)] {
		out = append(out, m.Email)
	}
	if !listed(out, b.opts.Admin) {
		out = append(out, b.opts.Admin)
	}
	return out
}

// sharedDrive stores the files of a shared drive.
func (b *backup) sharedDrive(ctx context.Context, d SharedDrive, usable func(string) bool, at string, ptree *repo.Tree) (*repo.Tree, error) {
	var last error
	for _, who := range b.readers(ctx, d.ID, usable) {
		s := b.c.As(who, ScopeDrive)
		files, err := s.driveFiles(ctx, url.Values{"corpora": {"drive"}, "driveId": {d.ID}, "q": {"trashed=false"},
			"includeItemsFromAllDrives": {"true"}, "supportsAllDrives": {"true"}})
		if err == nil {
			return b.driveTree(ctx, s, files, d.ID, at, ptree)
		}
		if err = apiOff(err); fatal(ctx, err) {
			return nil, err
		}
		last = err
	}
	return nil, fmt.Errorf("no account of the domain could read it (add one as a member of the shared drive): %w", last)
}
