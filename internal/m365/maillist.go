package m365

import (
	"context"
	"sync"
)

// The folders of a mailbox and the messages in them are listed several at once
// before anything is downloaded (0.84, #214): each folder is a request, and one
// after another they took most of the time of a backup without changes. What
// the listing has not is asked for when the folder is stored, as before.

const (
	// mailRequests is what Exchange Online allows an app per mailbox at once.
	mailRequests = 4
	// maxListed bounds the messages held in memory per mailbox.
	maxListed = 300000
)

type folderListing struct {
	children    []MailFolder
	childrenErr error
	msgs        []Message
	msgsErr     error
	hasMsgs     bool
}

// folderMessages lists the messages of a folder. The list comes in pages, and
// a message that arrives or goes meanwhile can move another one past the page
// that is read next: when fewer came than the folder holds, it is listed once
// more, and a message counts when either list has it. Fewer than that is no
// error: messages may have been deleted since the folder was listed. Nor is a
// second list that fails: the first one was read to its end.
func (c *Client) folderMessages(ctx context.Context, user string, f MailFolder) ([]Message, error) {
	var out []Message
	have := map[string]bool{}
	add := func(ms []Message) error {
		for _, m := range ms {
			if !have[m.ID] {
				have[m.ID] = true
				out = append(out, m)
			}
		}
		return nil
	}
	err := c.messages(ctx, user, f.ID, add)
	if err == nil && len(out) < f.TotalCount {
		if c.messages(ctx, user, f.ID, add) != nil {
			err = ctx.Err()
		}
	}
	return out, err
}

// listMailbox lists the folders below top and their messages.
func (b *backup) listMailbox(ctx context.Context, user string, top []MailFolder) map[string]*folderListing {
	var mu sync.Mutex
	out := map[string]*folderListing{}
	held := 0
	var wg sync.WaitGroup
	slots := make(chan struct{}, mailRequests)
	var visit func(f MailFolder)
	start := func(fs []MailFolder) {
		for _, f := range fs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				visit(f)
			}()
		}
	}
	visit = func(f MailFolder) {
		l := &folderListing{}
		mu.Lock()
		if out[f.ID] != nil { // a folder named twice by the server
			mu.Unlock()
			return
		}
		out[f.ID] = l
		// More than fits stays for later: it is read folder by folder then.
		room := held+f.TotalCount <= maxListed
		if room {
			held += f.TotalCount
		}
		mu.Unlock()
		slots <- struct{}{}
		if f.ChildCount > 0 {
			l.children, l.childrenErr = b.c.mailFolders(ctx, user, f.ID)
		}
		if room && ctx.Err() == nil {
			l.msgs, l.msgsErr = b.c.folderMessages(ctx, user, f)
			l.hasMsgs = true
		}
		<-slots
		start(l.children)
	}
	start(top)
	wg.Wait()
	return out
}
