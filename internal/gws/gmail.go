package gws

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/max-zit/backupzit/internal/repo"
)

// Gmail has labels, not folders: a message is stored once and stands in the
// folder of each of its labels. Labels nest by "/" in their names. A message
// never changes (a changed draft is a new message), so one the previous
// backup holds is not requested again, wherever its labels put it now.

// systemFolders are the folders of Gmail's own labels; the others (UNREAD,
// CATEGORY_...) are states of a message and no folders.
var systemFolders = map[string]string{
	"INBOX": "Inbox", "SENT": "Sent", "DRAFT": "Drafts", "SPAM": "Spam", "TRASH": "Trash",
	"STARRED": "Starred", "IMPORTANT": "Important",
}

// ArchivedDir holds the messages that are in no other folder.
const ArchivedDir = "Archived"

// Costs in Gmail's quota units.
const (
	listUnits    = 5
	messageUnits = 60
)

// maxLabelDepth bounds nested labels; deeper parts stay in the last name.
const maxLabelDepth = 20

type label struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Type string `json:"type"`
}

// mailFolder is a folder of the snapshot being made.
type mailFolder struct {
	name string
	kids map[string]*mailFolder // by lower case part of the label's name
	msgs []int
	// failed: its messages could not be listed; those the previous backup
	// has there stay.
	failed bool
}

func (f *mailFolder) child(part string) *mailFolder {
	k := strings.ToLower(part)
	c := f.kids[k]
	if c == nil {
		c = &mailFolder{name: part}
		if f.kids == nil {
			f.kids = map[string]*mailFolder{}
		}
		f.kids[k] = c
	}
	return c
}

// messageIDs lists the messages with a label ("": all), newest first.
func (s *Session) messageIDs(ctx context.Context, labelID string, spamTrash bool) ([]string, error) {
	q := url.Values{"maxResults": {"500"}, "fields": {"nextPageToken,messages/id"}}
	if labelID != "" {
		q.Set("labelIds", labelID)
	}
	if spamTrash {
		q.Set("includeSpamTrash", "true")
	}
	var out []string
	err := pages(ctx, s, GmailURL+"/gmail/v1/users/me/messages?"+q.Encode(), "messages", listUnits, func(ms []struct {
		ID string `json:"id"`
	}) error {
		for _, m := range ms {
			if m.ID != "" {
				out = append(out, m.ID)
			}
		}
		return nil
	})
	return out, err
}

// gmail stores the messages of an account.
func (b *backup) gmail(ctx context.Context, u User, at string, ptree *repo.Tree) (*repo.Tree, error) {
	s := b.c.As(u.Email, ScopeGmail)
	if err := s.pace(ctx, listUnits); err != nil {
		return nil, err
	}
	var ll struct {
		Labels []label `json:"labels"`
	}
	if err := s.getJSON(ctx, GmailURL+"/gmail/v1/users/me/labels?fields=labels(id,name,type)", &ll); err != nil {
		return nil, err
	}
	sort.Slice(ll.Labels, func(i, j int) bool { return ll.Labels[i].Name < ll.Labels[j].Name })

	var ids []string
	index := map[string]int{}
	add := func(id string) int {
		i, ok := index[id]
		if !ok {
			i = len(ids)
			index[id], ids = i, append(ids, id)
		}
		return i
	}
	// The list of all messages first: its order, newest first, is the order
	// of the downloads, so that a time budget covers the recent ones.
	all, err := s.messageIDs(ctx, "", b.opts.SpamTrash)
	if err != nil {
		return nil, err
	}
	for _, id := range all {
		add(id)
	}

	root := &mailFolder{}
	chats := map[int]bool{}
	folderOf := map[int]bool{} // messages in at least one folder
	type listing struct {
		id string
		f  *mailFolder
	}
	var lists []listing
	for _, l := range ll.Labels {
		if name := systemFolders[l.ID]; name != "" {
			if b.opts.SpamTrash || l.ID != "SPAM" && l.ID != "TRASH" {
				f := root.child("\x00" + name) // apart from a user's label of the same name
				f.name = name
				lists = append(lists, listing{l.ID, f})
			}
			continue
		}
		if l.ID == "CHAT" {
			// Chats are no mail, but the list of all messages may hold them.
			old, err := s.messageIDs(ctx, l.ID, false)
			if err != nil && fatal(ctx, err) {
				return nil, err
			}
			for _, id := range old {
				chats[add(id)] = true
			}
			continue
		}
		if l.Type != "user" || l.ID == "" {
			continue
		}
		f := root
		for _, part := range strings.SplitN(l.Name, "/", maxLabelDepth) {
			f = f.child(part)
		}
		lists = append(lists, listing{l.ID, f})
	}
	for _, l := range lists {
		// A message in the trash keeps its labels, but belongs only there.
		got, err := s.messageIDs(ctx, l.id, l.id == "SPAM" || l.id == "TRASH")
		if err != nil {
			if fatal(ctx, err) {
				return nil, err
			}
			if !IsNotFound(err) { // else: deleted meanwhile
				l.f.failed = true
				b.addError(at+"/"+l.f.name, fmt.Errorf("the messages of this label cannot be listed; those of the previous backup are kept: %w", err))
			}
			continue
		}
		seen := map[int]bool{}
		for _, id := range got {
			if i := add(id); !seen[i] {
				seen[i], folderOf[i] = true, true
				l.f.msgs = append(l.f.msgs, i)
			}
		}
	}

	m := &mailRun{b: b, s: s, at: at, ids: ids, nodes: make([]repo.Node, len(ids)), have: make([]bool, len(ids)), counted: make([]bool, len(ids))}
	m.hash = make([]string, len(ids))
	for i, id := range ids {
		m.hash[i] = idHash(id)
	}
	m.old = map[string]repo.Node{}
	b.oldMessages(ctx, ptree, m.old)

	// What a label that could not be listed had before is not "archived".
	kept := map[string]bool{}
	m.keptHashes(ctx, root, ptree, kept)
	arch := root.child("\x00" + ArchivedDir)
	arch.name = ArchivedDir
	for i := range ids {
		if !folderOf[i] && !chats[i] && !kept[m.hash[i]] {
			arch.msgs = append(arch.msgs, i)
			folderOf[i] = true
		}
	}
	if len(arch.msgs) == 0 {
		delete(root.kids, "\x00"+strings.ToLower(ArchivedDir))
	}
	if err := m.download(ctx, folderOf); err != nil {
		return nil, err
	}
	return m.tree(ctx, root, ptree)
}

// mailRun is the state of one account's mail.
type mailRun struct {
	b     *backup
	s     *Session
	at    string
	ids   []string // newest first
	hash  []string // idHash of each
	nodes []repo.Node
	have  []bool // nodes[i] is complete
	// counted: the message is in the statistics; its other folders add to
	// the files but not to what was read.
	counted []bool
	old     map[string]repo.Node // messages of the previous backup by hash
}

var messageHashRE = regexp.MustCompile(`\[([0-9a-f]{16})\]\.eml$`)

func messageHash(n *repo.Node) string {
	if n.Type == repo.NodeFile {
		if h := messageHashRE.FindStringSubmatch(n.Name); h != nil {
			return h[1]
		}
	}
	return ""
}

// oldMessages collects the messages of the previous backup whose data is all
// there.
func (b *backup) oldMessages(ctx context.Context, t *repo.Tree, out map[string]repo.Node) {
	if t == nil || ctx.Err() != nil {
		return
	}
	for i := range t.Nodes {
		n := &t.Nodes[i]
		if h := messageHash(n); h != "" {
			if _, ok := out[h]; !ok && b.allKnown(n.Content) {
				out[h] = *n
			}
		}
		b.oldMessages(ctx, b.nodeTree(ctx, n), out)
	}
}

// keptHashes collects what folders that could not be listed had before.
func (m *mailRun) keptHashes(ctx context.Context, f *mailFolder, ptree *repo.Tree, out map[string]bool) {
	if ptree == nil {
		return
	}
	if f.failed {
		for i := range ptree.Nodes {
			if h := messageHash(&ptree.Nodes[i]); h != "" {
				out[h] = true
			}
		}
	}
	names := f.childNames()
	for k, c := range f.kids {
		m.keptHashes(ctx, c, m.b.subtree(ctx, ptree, names[k]), out)
	}
}

// download fetches the messages the previous backup does not have, until the
// time for it is over.
func (m *mailRun) download(ctx context.Context, wanted map[int]bool) error {
	b := m.b
	var todo []int
	for i := range m.ids {
		if !wanted[i] {
			continue
		}
		if n, ok := m.old[m.hash[i]]; ok {
			m.nodes[i], m.have[i] = n, true
			continue
		}
		// Its name is not known before the download, so an ignored message
		// goes by its hash alone, as its error line does.
		if b.ignore[strings.ToLower(m.errorPath(i))] {
			b.countIgnored()
			continue
		}
		todo = append(todo, i)
	}
	left := make([]bool, len(todo))
	err := b.pool(ctx, len(todo), func(ctx context.Context, w *sink, k int) error {
		if !time.Now().Before(b.mailEnd) {
			left[k] = true
			return nil
		}
		i := todo[k]
		n, err := m.message(ctx, m.ids[i], m.hash[i], w)
		if err != nil {
			if fatal(ctx, err) {
				return err
			}
			if !IsNotFound(err) { // else: deleted meanwhile
				b.addItemError(m.errorPath(i), fmt.Errorf("%w (Gmail message ID %s)", err, clip(m.ids[i])))
			}
			return nil
		}
		m.nodes[i], m.have[i], m.counted[i] = n, true, true
		b.countStored(n.Size, true)
		return nil
	})
	if err != nil {
		return err
	}
	n := 0
	for _, l := range left {
		if l {
			n++
		}
	}
	if n > 0 {
		b.mu.Lock()
		b.mailLeft += n
		b.mu.Unlock()
		what := fmt.Sprintf("%d messages are", n)
		if n == 1 {
			what = "1 message is"
		}
		b.addError(m.at, fmt.Errorf("%s left for the next run (Gmail allows about 100 messages a minute per account)", what))
	}
	return nil
}

func (m *mailRun) errorPath(i int) string { return m.at + "/[" + m.hash[i] + "].eml" }

// message downloads one message; its date and subject come with it.
func (m *mailRun) message(ctx context.Context, id, hash string, w *sink) (repo.Node, error) {
	var raw *rawMessage
	content, size, err := m.b.store(ctx, item{
		open: func(ctx context.Context) (io.ReadCloser, error) {
			if err := m.s.pace(ctx, messageUnits); err != nil {
				return nil, err
			}
			return m.s.open(ctx, GmailURL+"/gmail/v1/users/me/messages/"+url.PathEscape(id)+"?format=raw&fields=internalDate,raw")
		},
		decode: func(r io.Reader) io.Reader { raw = newRawMessage(r); return raw },
	}, w)
	if err != nil {
		return repo.Node{}, err
	}
	n := fileNode(messageName(raw.date, headerSubject(raw.head), hash), raw.date)
	n.Content, n.Size = content, size
	return n, nil
}

// messageName names a message file: when it arrived, its subject and the
// hash of its ID, by which the next backup finds it again.
func messageName(t time.Time, subject, hash string) string {
	subj := "(no subject)"
	if strings.TrimSpace(subject) != "" {
		subj = cleanName(subject, 80)
	}
	return fmt.Sprintf("%s %s [%s].eml", stamp(t).Format("2006-01-02 1504"), subj, hash)
}

// childNames are the folder names of the labels below f by their keys.
func (f *mailFolder) childNames() map[string]string {
	keys := make([]string, 0, len(f.kids))
	for k := range f.kids {
		keys = append(keys, k)
	}
	sort.Strings(keys) // Gmail's own folders ("\x00...") get their names first
	used := map[string]bool{}
	if f.name == "" {
		used[strings.ToLower(ArchivedDir)] = f.kids["\x00"+strings.ToLower(ArchivedDir)] == nil
	}
	out := make(map[string]string, len(keys))
	for _, k := range keys {
		out[k] = uniqueName(used, cleanName(f.kids[k].name, 120))
	}
	return out
}

// tree saves the folders below f and returns f's own tree.
func (m *mailRun) tree(ctx context.Context, f *mailFolder, ptree *repo.Tree) (*repo.Tree, error) {
	t := &repo.Tree{}
	names := f.childNames()
	used := map[string]bool{}
	for k, c := range f.kids {
		name := names[k]
		used[strings.ToLower(name)] = true
		ct, err := m.tree(ctx, c, m.b.subtree(ctx, ptree, name))
		if err != nil {
			return nil, err
		}
		n, err := m.b.dirNode(ctx, name, ct)
		if err != nil {
			return nil, err
		}
		t.Nodes = append(t.Nodes, n)
	}
	put := func(n repo.Node) {
		if used[strings.ToLower(n.Name)] { // a label named like a message
			n.Name = uniqueName(used, n.Name)
		}
		t.Nodes = append(t.Nodes, n)
	}
	slices.Sort(f.msgs) // two labels may share a folder
	for _, i := range slices.Compact(f.msgs) {
		if !m.have[i] {
			continue
		}
		n := m.nodes[i]
		put(n)
		if m.counted[i] {
			m.counted[i] = false // its first folder, counted at the download
			continue
		}
		m.b.countUnchanged(n.Size)
	}
	if f.failed && ptree != nil {
		for i := range ptree.Nodes {
			if n := ptree.Nodes[i]; n.Type == repo.NodeFile {
				put(n)
				m.b.countUnchanged(n.Size)
			}
		}
	}
	return t, ctx.Err()
}
