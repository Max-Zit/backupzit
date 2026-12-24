package gws

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/max-zit/backupzit/internal/repo"
)

// A restore puts parts of a backup back into the domain, always into new
// places named "Restored by BackupZit <date time>": labels in Gmail, a
// folder in My Drive, calendars. Nothing that is there is changed (see
// restoreGate).

// RestorePrefix starts the name of every label and folder a restore makes.
const RestorePrefix = "Restored by BackupZit"

// MaxRestoreErrors bounds RestoreResult.Errors.
const MaxRestoreErrors = 1000

// Folders of an account in a snapshot, and the one of the shared drives.
const (
	rstGmail    = "Gmail"
	rstDrive    = "Drive"
	rstCalendar = "Calendar"
	rstContacts = "Contacts"
	rstShared   = "Shared drives"
)

// RestoreOptions say what goes where.
type RestoreOptions struct {
	// Paths are the chosen folders and files, components joined with "/".
	Paths []string
	// Destination is the account that gets everything ("": each path goes
	// to its own account). Shared drives need one.
	Destination string
	// Now names the new places; the zero time is the current one.
	Now time.Time
	// Progress gets the bytes restored and the bytes chosen.
	Progress func(done, total uint64)
}

// RestoreResult tells what a restore did.
type RestoreResult struct {
	// Places are the labels, folders and calendars made, for people.
	Places []string
	// Total is how many messages, files and events were chosen, Done how
	// many were restored. A message with several labels counts once.
	Total, Done uint64
	Bytes       uint64
	// Errors are the items that were not restored ("<path>: <why>") and
	// what else people should know.
	Errors []string
}

var restoreAccountRE = regexp.MustCompile(`^[A-Za-z0-9._'&=+-]{1,64}@[A-Za-z0-9-]{1,63}(\.[A-Za-z0-9-]{1,63})+$`)

// rstPick is the tree of the chosen paths.
type rstPick struct {
	all bool
	sub map[string]*rstPick
}

// at is the choice for the item name in a folder; nil: not chosen.
func (p *rstPick) at(name string) *rstPick {
	if p == nil || p.all {
		return p
	}
	return p.sub[name]
}

// rstName reports a usable name of a snapshot item or path component.
func rstName(s string) bool {
	return s != "" && s != "." && s != ".." && len(s) <= 1024 && utf8.ValidString(s) && !strings.ContainsFunc(s, func(r rune) bool { return r == '/' || unicode.IsControl(r) })
}

const rstMaxPaths = 100000

func rstPicks(paths []string) (*rstPick, error) {
	if len(paths) > rstMaxPaths {
		return nil, fmt.Errorf("more than %d paths are chosen: choose their folder", rstMaxPaths)
	}
	root := &rstPick{sub: map[string]*rstPick{}}
	for _, s := range paths {
		comps := strings.Split(strings.Trim(s, "/"), "/")
		if len(comps) > rstMaxDepth {
			return nil, fmt.Errorf("the path %.200q is too deep", s)
		}
		p := root
		for _, c := range comps {
			if !rstName(c) {
				return nil, fmt.Errorf("%.200q is not a path of the backup", s)
			}
			n := p.sub[c]
			if n == nil {
				n = &rstPick{sub: map[string]*rstPick{}}
				p.sub[c] = n
			}
			p = n
		}
		p.all = true
		if len(comps) > 1 && comps[0] != rstShared && comps[1] == rstContacts {
			return nil, fmt.Errorf("%s: contacts cannot be restored into Google Workspace, because Google has no permission that only adds contacts. Download the .vcf files and import them in Google Contacts", s)
		}
	}
	if len(root.sub) == 0 {
		return nil, errors.New("choose what to restore")
	}
	return root, nil
}

// rstPart is the Gmail, Drive or one calendar of an account, or a shared
// drive.
type rstPart struct {
	kind  string // rstGmail, rstDrive, rstCalendar; a shared drive is rstDrive
	comps []string
	node  repo.Node
	pick  *rstPick
	to    string
	// below are the folders between the restore's new place and the part.
	below []string
}

func (p *rstPart) path() string { return strings.Join(p.comps, "/") }

// rstStop ends one part (no access, a full account); the others go on.
type rstStop struct{ err error }

func (e *rstStop) Error() string { return e.err.Error() }
func (e *rstStop) Unwrap() error { return e.err }

// rstSourceError: the backup, not Google, is the problem.
type rstSourceError struct{ err error }

func (e *rstSourceError) Error() string { return "the backup cannot be read: " + e.err.Error() }
func (e *rstSourceError) Unwrap() error { return e.err }

// rstNetError is a call without an answer. It leaves out the address, which
// may be the one of an upload session.
type rstNetError struct{ err error }

func (e *rstNetError) Error() string { return "no answer from Google: " + e.err.Error() }
func (e *rstNetError) Unwrap() error { return e.err }

// restorer is one restore.
type restorer struct {
	r    *repo.Repository
	c    *Client // its only way out is the gate
	gate *restoreGate
	opts RestoreOptions
	name string // of the new places
	when string

	done, bytes, totalBytes atomic.Uint64
	badReads, unavailable   atomic.Int32

	mu       sync.Mutex
	res      *RestoreResult
	more     int             // errors beyond MaxRestoreErrors
	unread   map[string]bool // folders of the backup already reported
	noLabels bool            // reported

	boxes  map[string]*rstBox
	drives map[string]*rstTree
}

// Restore puts the chosen parts of the snapshot into the domain. An error
// means that nothing was sent (without a result) or that the restore ended
// early (the result tells what was restored until then).
func Restore(ctx context.Context, r *repo.Repository, sn *repo.Snapshot, c *Client, o RestoreOptions) (*RestoreResult, error) {
	picks, err := rstPicks(o.Paths)
	if err != nil {
		return nil, err
	}
	if o.Destination = strings.TrimSpace(o.Destination); o.Destination != "" && !restoreAccountRE.MatchString(o.Destination) {
		return nil, fmt.Errorf("%.200q is not an account address (user@example.com)", o.Destination)
	}
	if o.Now.IsZero() {
		o.Now = time.Now()
	}
	x := &restorer{r: r, gate: newRestoreGate(c.http.Transport), opts: o, when: o.Now.Format("2006-01-02 1504"),
		res: &RestoreResult{}, unread: map[string]bool{}, boxes: map[string]*rstBox{}, drives: map[string]*rstTree{}}
	x.name = RestorePrefix + " " + x.when
	// Its own client, so that every request passes the gate. A redirect is
	// not followed: none of these calls has one, and a 308 is the answer to
	// a part of an upload.
	x.c = &Client{key: c.key, pacers: map[string]*pacer{}, http: &http.Client{Transport: x.gate,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	defer func() {
		n, d := x.c.Throttled()
		c.mu.Lock()
		c.throttled += n
		c.waited += d
		c.mu.Unlock()
	}()
	parts, err := x.plan(ctx, sn, picks)
	if err != nil {
		return nil, err
	}
	err = x.run(ctx, parts)
	x.mu.Lock()
	defer x.mu.Unlock()
	x.res.Done, x.res.Bytes = x.done.Load(), x.bytes.Load()
	if x.more > 0 {
		x.res.Errors = append(x.res.Errors, fmt.Sprintf("... and %d more", x.more))
	}
	return x.res, err
}

// plan finds the chosen parts and counts their items, so that mistakes
// show before anything is sent.
func (x *restorer) plan(ctx context.Context, sn *repo.Snapshot, picks *rstPick) ([]*rstPart, error) {
	root, err := x.r.LoadTree(ctx, sn.Tree)
	if err != nil {
		return nil, err
	}
	if err := x.exists(ctx, root, picks, ""); err != nil {
		return nil, err
	}
	var parts []*rstPart
	owners := map[string]bool{}
	for i := range root.Nodes {
		top := &root.Nodes[i]
		pick := picks.at(top.Name)
		if pick == nil || top.Type != repo.NodeDir || top.Subtree == nil {
			continue
		}
		t, err := x.r.LoadTree(ctx, *top.Subtree)
		if err != nil {
			return nil, err
		}
		for j := range t.Nodes {
			n := t.Nodes[j]
			p := pick.at(n.Name)
			if p == nil || n.Type != repo.NodeDir || n.Subtree == nil {
				continue
			}
			part := &rstPart{kind: n.Name, comps: []string{top.Name, n.Name}, node: n, pick: p, to: top.Name}
			owner := top.Name
			switch {
			case top.Name == rstShared:
				if x.opts.Destination == "" {
					return nil, errors.New("files of shared drives are restored into the My Drive of an account: choose the account that gets them")
				}
				part.kind, part.below = rstDrive, []string{n.Name}
				owner = top.Name + "/" + n.Name
			case n.Name == rstContacts:
				if ct, err := x.r.LoadTree(ctx, *n.Subtree); err != nil || len(ct.Nodes) > 0 {
					x.fail(part.path(), errors.New("not restored: Google has no permission that only adds contacts. Download the .vcf files and import them in Google Contacts"))
				}
				continue
			case n.Name != rstGmail && n.Name != rstDrive && n.Name != rstCalendar:
				x.fail(part.path(), errors.New("BackupZit does not know how to restore this folder"))
				continue
			}
			if x.opts.Destination != "" {
				part.to = x.opts.Destination
			}
			if !restoreAccountRE.MatchString(part.to) {
				return nil, fmt.Errorf("%.200q is not an account address: choose the account that gets the items", part.to)
			}
			owners[owner] = true
			parts = append(parts, part)
		}
	}
	for _, part := range parts {
		if len(owners) > 1 && x.opts.Destination != "" && part.comps[0] != rstShared {
			part.below = []string{part.comps[0]} // several accounts into one: kept apart
		}
		n, size, err := x.count(ctx, part)
		if err != nil {
			return nil, err
		}
		x.res.Total += n
		x.totalBytes.Add(size)
	}
	if x.res.Total == 0 {
		if len(x.res.Errors) > 0 {
			return nil, errors.New(x.res.Errors[0])
		}
		return nil, errors.New("there is nothing to restore in the chosen folders")
	}
	return parts, nil
}

// exists checks that every chosen path is in the backup.
func (x *restorer) exists(ctx context.Context, t *repo.Tree, p *rstPick, at string) error {
	if p.all {
		return nil
	}
	for name, sub := range p.sub {
		if err := ctx.Err(); err != nil {
			return err
		}
		n := t.Find(name)
		if n == nil || !sub.all && (n.Type != repo.NodeDir || n.Subtree == nil) {
			return fmt.Errorf("%s is not in the backup", at+name)
		}
		if sub.all {
			continue
		}
		st, err := x.r.LoadTree(ctx, *n.Subtree)
		if err != nil {
			return err
		}
		if err := x.exists(ctx, st, sub, at+name+"/"); err != nil {
			return err
		}
	}
	return nil
}

func (x *restorer) count(ctx context.Context, part *rstPart) (items, size uint64, err error) {
	if part.kind == rstGmail {
		msgs, _, err := x.messages(ctx, part)
		for _, m := range msgs {
			size += m.node.Size
		}
		return uint64(len(msgs)), size, err
	}
	err = x.walk(ctx, part, func(_ []string, files []repo.Node) error {
		for i := range files {
			items++
			size += files[i].Size
		}
		return nil
	})
	return items, size, err
}

// rstMaxDepth bounds the folders within each other.
const rstMaxDepth = 256

// walk calls fn for every folder of a part that is chosen or holds chosen
// files, the folder above first; comps are its names below the part.
func (x *restorer) walk(ctx context.Context, part *rstPart, fn func(comps []string, files []repo.Node) error) error {
	var dir func(comps []string, n *repo.Node, pick *rstPick) error
	dir = func(comps []string, n *repo.Node, pick *rstPick) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		at := strings.Join(append([]string{part.path()}, comps...), "/")
		if len(comps) > rstMaxDepth {
			x.failFolder(at, errors.New("the folders are too deep; what is below was not restored"))
			return nil
		}
		t, err := x.r.LoadTree(ctx, *n.Subtree)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			x.failFolder(at, fmt.Errorf("the folder cannot be read from the backup: %w", err))
			return nil
		}
		var files []repo.Node
		var dirs []int
		for i := range t.Nodes {
			c := &t.Nodes[i]
			if pick.at(c.Name) == nil {
				continue
			}
			if !rstName(c.Name) {
				x.failFolder(at+"/"+clip(c.Name), errors.New("not a usable name; not restored"))
				continue
			}
			switch {
			case c.Type == repo.NodeFile:
				files = append(files, *c)
			case c.Type == repo.NodeDir && c.Subtree != nil:
				dirs = append(dirs, i)
			}
		}
		if pick.all || len(files) > 0 {
			if err := fn(comps, files); err != nil {
				return err
			}
		}
		for _, i := range dirs {
			c := &t.Nodes[i]
			if err := dir(append(comps[:len(comps):len(comps)], c.Name), c, pick.at(c.Name)); err != nil {
				return err
			}
		}
		return nil
	}
	return dir(nil, &part.node, part.pick)
}

func (x *restorer) run(ctx context.Context, parts []*rstPart) error {
	x.progress()
	// Missing scopes show now, not after hours of restoring.
	refused := map[string]error{}
	for _, part := range parts {
		if _, checked := refused[part.kind]; checked {
			continue
		}
		err := x.c.As(part.to, rstScopes[part.kind]).Check(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !IsNotDelegated(err) {
			err = nil // of this account: its part reports it
		}
		refused[part.kind] = err
	}
	for _, part := range parts {
		var err error
		if refused[part.kind] != nil {
			err = x.notDelegated(rstScopes[part.kind])
		} else {
			switch part.kind {
			case rstGmail:
				err = x.mail(ctx, part)
			case rstDrive:
				err = x.drive(ctx, part)
			case rstCalendar:
				err = x.calendars(ctx, part)
			}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var stop *rstStop
		if errors.As(err, &stop) {
			x.fail(part.path(), stop.err)
		} else if err != nil {
			return fmt.Errorf("%s: %w", part.path(), err)
		}
	}
	return nil
}

var rstScopes = map[string]string{rstGmail: ScopeRestoreGmail, rstDrive: ScopeRestoreDrive, rstCalendar: ScopeRestoreCalendar}

func (x *restorer) notDelegated(scope string) error {
	return &rstStop{fmt.Errorf("the scope %s is not delegated to the service account of the restore (client ID %s): add it in the Google Admin console under Security, API controls, Domain-wide delegation", scope, x.c.key.ClientID)}
}

// session signs in as an account for one part; its failure ends the part.
func (x *restorer) session(ctx context.Context, user, scope string) (*Session, error) {
	s := x.c.As(user, scope)
	if err := s.Check(ctx); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if IsNotDelegated(err) {
			return nil, x.notDelegated(scope)
		}
		return nil, &rstStop{err}
	}
	return s, nil
}

func (x *restorer) progress() {
	if x.opts.Progress != nil {
		x.opts.Progress(x.bytes.Load(), max(x.totalBytes.Load(), x.bytes.Load()))
	}
}

// sent counts restored bytes (negative: they go again).
func (x *restorer) sent(n int64) {
	x.bytes.Add(uint64(n)) // #nosec G115 -- wraps around to subtract
	x.progress()
}

// fail records an item (or part) that was not restored.
func (x *restorer) fail(at string, err error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if len(x.res.Errors) >= MaxRestoreErrors {
		x.more++
		return
	}
	x.res.Errors = append(x.res.Errors, fmt.Sprintf("%s: %v", at, err))
}

// failFolder is fail for a folder of the backup, which is read twice.
func (x *restorer) failFolder(at string, err error) {
	x.mu.Lock()
	known := x.unread[at]
	x.unread[at] = true
	x.mu.Unlock()
	if !known {
		x.fail(at, err)
	}
}

func (x *restorer) place(format string, a ...any) {
	x.mu.Lock()
	x.res.Places = append(x.res.Places, fmt.Sprintf(format, a...))
	x.mu.Unlock()
}

const (
	// rstBadReads is how many items in a row may be unreadable in the
	// backup before the storage counts as gone.
	rstBadReads = 20
	// rstUnavailable is the same for items Google answers with a server
	// error, each after all its retries.
	rstUnavailable = 5
)

// judge turns errors after which the other items of the part would fail
// too into an rstStop.
func (x *restorer) judge(err error) error {
	var stop *rstStop
	var src *rstSourceError
	if err == nil || errors.Is(err, errRestoreGate) || errors.As(err, &stop) || errors.As(err, &src) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var e *Error
	var ue *url.Error
	var ne *rstNetError
	switch {
	case errors.As(err, &e):
	case errors.As(err, &ue), errors.As(err, &ne):
		return &rstStop{err}
	default:
		return err
	}
	switch {
	case e.Status == http.StatusTooManyRequests, rateReason(e.Reason), strings.HasPrefix(e.Reason, "dailyLimitExceeded"):
		// Google reports its daily limits (750 GB a day into the Drive of an
		// account) with the reasons of its short ones; retries did not help.
		return &rstStop{fmt.Errorf("Google takes no more from this account for now, probably because of a daily upload limit (750 GB a day for Google Drive). Restore the rest after 24 hours: %w", err)}
	case e.Reason == "storageQuotaExceeded":
		return &rstStop{fmt.Errorf("the storage of the account is full: %w", err)}
	case e.Reason == "quotaExceeded":
		return &rstStop{fmt.Errorf("Google's usage limit for the account is reached. Restore the rest after some hours: %w", err)}
	case e.Reason == "accessNotConfigured", e.Reason == "SERVICE_DISABLED":
		return &rstStop{fmt.Errorf("the API is not enabled in the Google Cloud project of the service account: %w", err)}
	case e.Status == http.StatusUnauthorized, e.Reason == "domainPolicy", e.Reason == "insufficientPermissions", e.Reason == "invalid_grant", IsNotDelegated(err):
		return &rstStop{err}
	case e.Status >= 500:
		if x.unavailable.Add(1) >= rstUnavailable {
			return &rstStop{fmt.Errorf("Google keeps answering with errors: %w", err)}
		}
	}
	return err
}

// rstEach runs fn for the items on up to n goroutines. An error of one item
// is recorded and the others go on; one that ends the part or the run stops
// them. fn counts the bytes.
func rstEach[T any](run context.Context, x *restorer, n int, items []T, path func(T) string, fn func(ctx context.Context, worker int, it T) error) error {
	ctx, cancel := context.WithCancel(run)
	defer cancel()
	var stop error
	var once sync.Once
	var next atomic.Int64
	var wg sync.WaitGroup
	for w := range min(n, len(items)) {
		wg.Go(func() {
			for {
				i := int(next.Add(1)) - 1
				if i >= len(items) || ctx.Err() != nil {
					return
				}
				err := x.judge(fn(ctx, w, items[i]))
				if err == nil {
					x.badReads.Store(0)
					x.unavailable.Store(0)
					x.done.Add(1)
					x.progress()
					continue
				}
				if ctx.Err() != nil {
					return
				}
				var src *rstSourceError
				var part *rstStop
				switch {
				case errors.As(err, &src) && x.badReads.Add(1) >= rstBadReads:
					err = fmt.Errorf("many items in a row failed: %w", err)
				case errors.As(err, &part), errors.Is(err, errRestoreGate):
				default:
					x.fail(path(items[i]), err)
					continue
				}
				once.Do(func() { stop = err; cancel() })
				return
			}
		})
	}
	wg.Wait()
	if run.Err() != nil {
		return run.Err()
	}
	return stop
}

// rstItemTime bounds one call with its retries, so that a connection that
// hangs ends with an error for its item.
const rstItemTime = time.Hour

// call sends JSON through the gate and reads the answer into out.
func (x *restorer) call(ctx context.Context, s *Session, method, u string, body, out any) error {
	resp, err := x.send(ctx, s, method, u, body, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxJSON))
	if err != nil {
		return &rstNetError{err}
	}
	if out != nil && json.Unmarshal(b, out) != nil {
		return errors.New("Google sent an answer that cannot be read")
	}
	return nil
}

// send returns the answer of a successful call; its body is read within
// rstItemTime.
func (x *restorer) send(ctx context.Context, s *Session, method, u string, body any, head map[string]string) (*http.Response, error) {
	var data []byte
	if body != nil {
		var err error
		if data, err = json.Marshal(body); err != nil {
			return nil, err
		}
	}
	return x.do(ctx, s, func() (*http.Request, error) {
		var rd io.Reader
		if body != nil {
			rd = bytes.NewReader(data)
		}
		req, err := http.NewRequest(method, u, rd)
		if err != nil {
			return nil, err
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json; charset=UTF-8")
		}
		for k, v := range head {
			req.Header.Set(k, v)
		}
		return req, nil
	})
}

func (x *restorer) do(ctx context.Context, s *Session, mk func() (*http.Request, error)) (*http.Response, error) {
	ctx, cancel := context.WithTimeout(ctx, rstItemTime)
	resp, err := s.do(ctx, func() (*http.Request, error) {
		req, err := mk()
		if err == nil {
			// The transport checks again; an error there would be retried.
			err = x.gate.check(req)
		}
		return req, err
	})
	if err != nil {
		cancel()
		return nil, err
	}
	if resp.StatusCode >= 300 { // a redirect: nothing was made
		cancel()
		_ = resp.Body.Close()
		return nil, &Error{Status: resp.StatusCode, Message: "Google sent the request on to another address; not followed"}
	}
	resp.Body = &rstBody{resp.Body, cancel}
	return resp, nil
}

// rstBody ends the context of a call when its answer was read.
type rstBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *rstBody) Close() error {
	defer b.cancel()
	return b.ReadCloser.Close()
}

// rstIsConflict: what is to be made exists.
func rstIsConflict(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Status == http.StatusConflict
}

// rstContent reads a file of the backup piece by piece; one that is not as
// long as the backup says is an rstSourceError.
type rstContent struct {
	ctx  context.Context
	r    *repo.Repository
	ids  []repo.ID
	buf  []byte
	left uint64
}

func (x *restorer) open(ctx context.Context, f *repo.Node) *rstContent {
	return &rstContent{ctx: ctx, r: x.r, ids: f.Content, left: f.Size}
}

func (c *rstContent) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for len(c.buf) == 0 {
		if err := c.ctx.Err(); err != nil {
			return 0, err
		}
		if len(c.ids) == 0 {
			if c.left > 0 {
				return 0, &rstSourceError{fmt.Errorf("%d bytes are missing", c.left)}
			}
			return 0, io.EOF
		}
		b, err := c.r.LoadBlob(c.ctx, repo.DataBlob, c.ids[0])
		if err != nil {
			if c.ctx.Err() != nil {
				return 0, c.ctx.Err()
			}
			return 0, &rstSourceError{err}
		}
		if uint64(len(b)) > c.left {
			return 0, &rstSourceError{errors.New("the file is longer than recorded")}
		}
		c.ids, c.buf, c.left = c.ids[1:], b, c.left-uint64(len(b))
	}
	n := copy(p, c.buf)
	c.buf = c.buf[n:]
	return n, nil
}
