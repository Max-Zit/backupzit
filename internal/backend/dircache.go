package backend

import "sync"

// dirCache remembers the folders a backend has made (or found) so that it
// asks for them once, not before every file it saves: on a share each
// check is a round trip, and a backup writes thousands of packs into the
// same few folders.
type dirCache struct {
	mu   sync.Mutex
	made map[string]struct{}
}

// ensure calls mk for dir unless it did so successfully before.
func (c *dirCache) ensure(dir string, mk func(string) error) error {
	c.mu.Lock()
	_, ok := c.made[dir]
	c.mu.Unlock()
	if ok {
		return nil
	}
	if err := mk(dir); err != nil {
		return err
	}
	c.mu.Lock()
	if c.made == nil {
		c.made = map[string]struct{}{}
	}
	c.made[dir] = struct{}{}
	c.mu.Unlock()
	return nil
}

// forget drops dir: something removed it, or a file could not be created in it.
func (c *dirCache) forget(dir string) {
	c.mu.Lock()
	delete(c.made, dir)
	c.mu.Unlock()
}
