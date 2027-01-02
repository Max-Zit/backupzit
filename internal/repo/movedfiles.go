package repo

import (
	"context"
	"sync"
)

// MovedFiles tells which new files of a backup hold what files of the backup
// before it held: they were moved, renamed or copied (#231). That their blocks
// are somewhere in the repository is not enough: another job, or a run that was
// cut off, may have stored encrypted files already, and they would pass for
// moved ones.
type MovedFiles struct {
	mu sync.Mutex
	n  map[ID]uint64 // number of new files with this content
}

// contentID names the content of a file.
func contentID(blobs []ID) ID {
	b := make([]byte, 0, len(blobs)*len(ID{}))
	for i := range blobs {
		b = append(b, blobs[i][:]...)
	}
	return Hash(b)
}

// Add notes a new file whose blocks fresh says the repository held before the
// run: only such a file can be a moved one.
func (m *MovedFiles) Add(fresh *FreshBlobs, content []ID) {
	if !fresh.KnownBefore(content) {
		return
	}
	id := contentID(content)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.n == nil {
		m.n = map[ID]uint64{}
	}
	m.n[id]++
}

// In counts the noted files whose content is in the backup with the tree root.
// A file there accounts for one: many new files with the same content are not
// all moved. It reads all folders of that backup, so ask only when the number
// matters.
func (m *MovedFiles) In(ctx context.Context, r *Repository, root ID) (uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.n) == 0 {
		return 0, nil
	}
	left := make(map[ID]uint64, len(m.n))
	for id, n := range m.n {
		left[id] = n
	}
	var moved uint64
	todo := []ID{root}
	for len(todo) > 0 && len(left) > 0 {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		id := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		t, err := r.LoadTree(ctx, id)
		if err != nil {
			return 0, err
		}
		for i := range t.Nodes {
			n := &t.Nodes[i]
			if n.Type == NodeDir && n.Subtree != nil {
				todo = append(todo, *n.Subtree)
				continue
			}
			if n.Type != NodeFile || len(n.Content) == 0 {
				continue
			}
			c := contentID(n.Content)
			if k := left[c]; k > 1 {
				left[c] = k - 1
				moved++
			} else if k == 1 {
				delete(left, c)
				moved++
			}
		}
	}
	return moved, nil
}
