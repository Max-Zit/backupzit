package backend

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/pkg/sftp"
)

// On a server that cannot replace a file, a lock file is refreshed in place:
// no other client ever sees the repository without it, also when the
// connection is cut in the middle.
func TestLockRefreshedInPlace(t *testing.T) {
	oldPosix, oldRename := sftpPosixRename, sftpRename
	defer func() { sftpPosixRename, sftpRename = oldPosix, oldRename }()
	s := newMemSFTP(t)
	sftpPosixRename = func(*sftp.Client, string, string) error { return errors.New("not supported") }
	sftpRename = func(c *sftp.Client, from, to string) error {
		if _, err := c.Stat(to); err == nil {
			return errors.New("the file exists")
		}
		return oldRename(c, from, to)
	}
	ctx := context.Background()
	const name = "locks/abc"
	for _, v := range []string{"first and quite a long one", "short", "a longer one than the first, much longer"} {
		b, _ := json.Marshal(v)
		if err := s.Save(ctx, name, b); err != nil {
			t.Fatal(err)
		}
		got, err := s.Load(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		var back string
		if err := json.Unmarshal(got, &back); err != nil || back != v {
			t.Errorf("%q reads as %q: %v", v, got, err)
		}
	}
	// The old file is never removed: with rename broken for good, the refresh
	// still works and the lock is there.
	sftpRename = func(*sftp.Client, string, string) error { return errors.New("the connection is cut") }
	if err := s.Save(ctx, name, []byte(`"x"`)); err != nil {
		t.Error(err)
	}
	if _, err := s.Load(ctx, name); err != nil {
		t.Errorf("the lock is gone: %v", err)
	}
}
