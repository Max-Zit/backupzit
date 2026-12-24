package gws

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/max-zit/backupzit/internal/repo"
)

const (
	// rstMaxMessage is the most users.messages.insert takes.
	rstMaxMessage = 150 << 20
	// rstSmallMessage: up to this size a message is read before it is sent,
	// a larger one while it is sent.
	rstSmallMessage = 4 << 20

	rstMailWorkers = 4

	// Quota units of Gmail's calls.
	rstUnitsInsert = 25
	rstUnitsCreate = 5
	rstUnitsList   = 1
)

// rstMessage is a message of the backup with all its chosen folders.
type rstMessage struct {
	path   string
	node   repo.Node
	labels []int // of the list messages returns
}

var rstHashRE = regexp.MustCompile(`\[[0-9A-Za-z_-]+\]\.eml$`)

// messages lists the chosen messages of a mailbox, each once with all the
// chosen folders it is in, and those folders ("Work/Clients").
func (x *restorer) messages(ctx context.Context, part *rstPart) ([]*rstMessage, [][]string, error) {
	var msgs []*rstMessage
	var folders [][]string
	seen := map[string]*rstMessage{}
	err := x.walk(ctx, part, func(comps []string, files []repo.Node) error {
		if len(files) == 0 {
			return nil
		}
		l := len(folders)
		folders = append(folders, comps)
		at := strings.Join(append([]string{part.path()}, comps...), "/") + "/"
		for _, f := range files {
			// The same message has the same hash of its ID in its name in
			// every folder. The content is compared too: twice is better
			// than lost.
			key := at + f.Name
			if h := rstHashRE.FindString(f.Name); h != "" {
				key = fmt.Sprintf("%s %d", h, f.Size)
				if len(f.Content) > 0 {
					key += " " + f.Content[0].String()
				}
			}
			if m := seen[key]; m != nil {
				if !slices.Contains(m.labels, l) {
					m.labels = append(m.labels, l)
				}
				continue
			}
			m := &rstMessage{path: at + f.Name, labels: []int{l},
				node: repo.Node{Name: f.Name, Size: f.Size, Content: f.Content}}
			seen[key] = m
			msgs = append(msgs, m)
		}
		return nil
	})
	return msgs, folders, err
}

// rstBox is the mailbox messages go to.
type rstBox struct {
	x      *restorer
	insert *Session
	labels *Session // nil: may not make labels
	root   string   // name of the restore's label
	ids    map[string]string
	names  map[string]string // the names the labels got
}

// box signs in to a mailbox and makes the restore's label there.
func (x *restorer) box(ctx context.Context, user string) (*rstBox, error) {
	key := strings.ToLower(user)
	if b := x.boxes[key]; b != nil {
		return b, nil
	}
	b := &rstBox{x: x, ids: map[string]string{}, names: map[string]string{}}
	var err error
	if b.insert, err = x.session(ctx, user, ScopeRestoreGmail); err != nil {
		return nil, err
	}
	ls := x.c.As(user, ScopeRestoreLabels)
	switch err := ls.Check(ctx); {
	case IsNotDelegated(err):
		if !x.noLabels {
			x.noLabels = true
			x.fail("Gmail", fmt.Errorf("the scope %s is not delegated to the service account of the restore, so the messages have no labels: they are in All Mail only", ScopeRestoreLabels))
		}
		x.place("All Mail of %s (messages without labels)", user)
		x.boxes[key] = b
		return b, nil
	case err != nil:
		return nil, &rstStop{err}
	}
	b.labels = ls
	// A label that is there is not used, also not one of a restore in the
	// same minute.
	if err := ls.pace(ctx, rstUnitsList); err != nil {
		return nil, err
	}
	var a struct {
		Labels []struct {
			Name string `json:"name"`
		} `json:"labels"`
	}
	if err := x.call(ctx, ls, http.MethodGet, b.labelsURL(), nil, &a); err != nil {
		return nil, x.ends(err, "the labels of "+user+" cannot be listed")
	}
	taken := map[string]bool{}
	for _, l := range a.Labels {
		taken[strings.ToLower(l.Name)] = true
	}
	name := x.name
	for i := 2; taken[strings.ToLower(name)]; i++ {
		name = fmt.Sprintf("%s (%d)", x.name, i)
	}
	id, name, err := b.create(ctx, name)
	if err != nil {
		return nil, x.ends(err, "the label for the restore cannot be made in Gmail of "+user)
	}
	b.root, b.ids[""], b.names[""] = name, id, name
	x.place("label %q in Gmail of %s", name, user)
	x.boxes[key] = b
	return b, nil
}

// ends makes the failure of a whole mailbox, drive or calendar end its
// part.
func (x *restorer) ends(err error, what string) error {
	var stop *rstStop
	if err = x.judge(err); errors.Is(err, errRestoreGate) || errors.Is(err, context.Canceled) {
		return err
	}
	if errors.As(err, &stop) {
		err = stop.err
	}
	return &rstStop{fmt.Errorf("%s: %w", what, err)}
}

func (b *rstBox) labelsURL() string {
	return GmailURL + "/gmail/v1/users/" + url.PathEscape(b.insert.User) + "/labels"
}

// create makes a label. A name that is taken (by a try whose answer was
// lost, or by one that differs in case only) gets a number.
func (b *rstBox) create(ctx context.Context, name string) (id, made string, err error) {
	made = name
	for i := 2; ; i++ {
		if err := b.labels.pace(ctx, rstUnitsCreate); err != nil {
			return "", "", err
		}
		var a struct {
			ID string `json:"id"`
		}
		err = b.x.call(ctx, b.labels, http.MethodPost, b.labelsURL(),
			map[string]any{"name": made, "labelListVisibility": "labelShow", "messageListVisibility": "show"}, &a)
		if rstIsConflict(err) && i <= 10 {
			made = fmt.Sprintf("%s (%d)", name, i)
			continue
		}
		if err == nil && a.ID == "" {
			err = errors.New("Google did not name the new label")
		}
		if err != nil {
			return "", "", err
		}
		b.x.gate.add("label", b.insert.User+" "+a.ID)
		return a.ID, made, nil
	}
}

// label is the ID of a label below the restore's own, made if needed with
// those above it.
func (b *rstBox) label(ctx context.Context, comps []string) (string, error) {
	at, id := "", b.ids[""]
	for _, c := range comps {
		above := b.names[at]
		if at += "/" + c; b.ids[at] == "" {
			n, name, err := b.create(ctx, above+"/"+c)
			if err != nil {
				return "", err
			}
			b.ids[at], b.names[at] = n, name
		}
		id = b.ids[at]
	}
	return id, nil
}

func (x *restorer) mail(ctx context.Context, part *rstPart) error {
	msgs, folders, err := x.messages(ctx, part)
	if err != nil || len(msgs) == 0 {
		return err
	}
	b, err := x.box(ctx, part.to)
	if err != nil {
		return err
	}
	ids := make([]string, len(folders))
	for i, comps := range folders {
		if b.labels == nil {
			break
		}
		id, err := b.label(ctx, append(part.below[:len(part.below):len(part.below)], comps...))
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			var stop *rstStop
			if err = x.judge(err); errors.As(err, &stop) || errors.Is(err, errRestoreGate) {
				return err
			}
			x.fail(part.path()+"/"+strings.Join(comps, "/"), fmt.Errorf("the label could not be made, its messages have only the label %q: %w", b.root, err))
			continue
		}
		ids[i] = id
	}
	return rstEach(ctx, x, rstMailWorkers, msgs, func(m *rstMessage) string { return m.path }, func(ctx context.Context, _ int, m *rstMessage) error {
		var labels []string
		if b.labels != nil {
			labels = append(labels, b.ids[""])
			for _, l := range m.labels {
				if id := ids[l]; id != "" && !slices.Contains(labels, id) {
					labels = append(labels, id)
				}
			}
		}
		return b.add(ctx, m, labels)
	})
}

// add inserts one message. INBOX and UNREAD are not among the labels, so it
// arrives read and outside the inbox; Gmail itself adds SENT to messages
// the account wrote.
//
// A try whose answer was lost is sent again and may then be in the mailbox
// twice: Gmail has no way to name a message beforehand, and a message twice
// is better than one that is missing.
func (b *rstBox) add(ctx context.Context, m *rstMessage, labels []string) error {
	switch f := &m.node; {
	case !strings.HasSuffix(f.Name, ".eml"):
		return errors.New("not a message")
	case f.Size == 0:
		return errors.New("the message is empty in the backup")
	case f.Size > rstMaxMessage:
		return fmt.Errorf("the message is larger (%d MiB) than Gmail takes (150 MiB)", f.Size>>20)
	}
	meta := map[string]any{}
	if len(labels) > 0 {
		meta["labelIds"] = labels
	}
	j, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	open := func() io.Reader { return b.x.open(ctx, &m.node) }
	if m.node.Size <= rstSmallMessage {
		data, err := io.ReadAll(open())
		if err != nil {
			return err
		}
		open = func() io.Reader { return bytes.NewReader(data) }
	}
	// The date of the message stays: Gmail takes it from the Date header (a
	// message without a valid one gets the time of the restore).
	u := GmailURL + "/upload/gmail/v1/users/" + url.PathEscape(b.insert.User) + "/messages?uploadType=multipart&internalDateSource=dateHeader"
	boundary := "backupzit-" + rand.Text()
	head := "--" + boundary + "\r\nContent-Type: application/json; charset=UTF-8\r\n\r\n" + string(j) +
		"\r\n--" + boundary + "\r\nContent-Type: message/rfc822\r\n\r\n"
	tail := "\r\n--" + boundary + "--\r\n"
	var bad rstFirstError
	body := func() io.ReadCloser {
		return io.NopCloser(io.MultiReader(strings.NewReader(head), &rstWatched{open(), &bad}, strings.NewReader(tail)))
	}
	if err := b.insert.pace(ctx, rstUnitsInsert); err != nil {
		return err
	}
	resp, err := b.x.do(ctx, b.insert, func() (*http.Request, error) {
		if err := bad.get(); err != nil {
			return nil, err // the backup, not the network, broke the last try
		}
		req, err := http.NewRequest(http.MethodPost, u, body())
		if err != nil {
			return nil, err
		}
		req.GetBody = func() (io.ReadCloser, error) { return body(), nil }
		req.ContentLength = int64(len(head)+len(tail)) + int64(m.node.Size) // #nosec G115 -- at most rstMaxMessage
		req.Header.Set("Content-Type", `multipart/related; boundary="`+boundary+`"`)
		return req, nil
	})
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20)) // keeps the connection
	_ = resp.Body.Close()
	b.x.sent(int64(m.node.Size)) // #nosec G115 -- at most rstMaxMessage
	return nil
}

// rstFirstError keeps the first error of reading the backup in a request.
type rstFirstError struct {
	mu  sync.Mutex
	err error
}

func (e *rstFirstError) get() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.err
}

type rstWatched struct {
	r   io.Reader
	bad *rstFirstError
}

func (w *rstWatched) Read(p []byte) (int, error) {
	n, err := w.r.Read(p)
	var src *rstSourceError
	if errors.As(err, &src) {
		w.bad.mu.Lock()
		if w.bad.err == nil {
			w.bad.err = err
		}
		w.bad.mu.Unlock()
	}
	return n, err
}
