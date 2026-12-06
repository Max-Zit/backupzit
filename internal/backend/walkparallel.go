package backend

import (
	"context"
	"path"
	"sync"
)

// walkEntry is one entry of a folder listing.
type walkEntry struct {
	name string
	dir  bool
}

// walkListing lists every file below dir like a depth-first walk that reads
// the folders in the order of their entries, but reads up to workers folders
// at once. On a storage a round trip away, a repository has 257 folders
// below data/ and each listing is a few requests, so walking them one by one
// costs over a thousand round trips; several at a time cost a fraction.
//
// readDir returns the entries of a folder in the order the result should
// have (the listings of the backends are sorted by name); a folder it reports
// as missing (ok false) counts as empty, like a folder removed meanwhile.
// The names of the files are returned relative to the storage root, in the
// same order a sequential walk gives, whatever order the folders were read in.
func walkListing(ctx context.Context, dir string, workers int, readDir func(rel string) (entries []walkEntry, ok bool, err error)) ([]string, error) {
	type node struct {
		rel  string
		ents []walkEntry
		kids []*node // one per folder entry, in the order of the entries
	}
	var (
		mu       sync.Mutex
		firstErr error
		wg       sync.WaitGroup
		sem      = make(chan struct{}, max(workers, 1))
	)
	root := &node{rel: dir}
	var read func(n *node)
	read = func(n *node) {
		defer wg.Done()
		sem <- struct{}{}
		var (
			ents []walkEntry
			ok   bool
			err  error
		)
		mu.Lock()
		failed := firstErr != nil
		mu.Unlock()
		if !failed {
			if err = ctx.Err(); err == nil {
				ents, ok, err = readDir(n.rel)
			}
		}
		<-sem
		if err != nil {
			mu.Lock()
			if firstErr == nil {
				firstErr = err
			}
			mu.Unlock()
			return
		}
		if !ok {
			return
		}
		n.ents = ents
		for _, e := range ents {
			if e.dir {
				kid := &node{rel: path.Join(n.rel, e.name)}
				n.kids = append(n.kids, kid)
				wg.Add(1)
				go read(kid)
			}
		}
	}
	wg.Add(1)
	go read(root)
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	var out []string
	var flatten func(n *node)
	flatten = func(n *node) {
		k := 0
		for _, e := range n.ents {
			if e.dir {
				flatten(n.kids[k])
				k++
				continue
			}
			out = append(out, path.Join(n.rel, e.name))
		}
	}
	flatten(root)
	return out, nil
}
