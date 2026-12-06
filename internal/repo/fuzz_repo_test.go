package repo

import (
	"context"
	"testing"
	"time"
)

// A lock file comes from the storage, where anyone with write access may put
// anything: whatever it holds, looking for conflicting locks must not panic,
// and a damaged or planted one must not stop a backup that has no conflict.
func FuzzLockFile(f *testing.F) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	f.Add([]byte(`{"time":"` + now + `","hostname":"h","pid":1,"exclusive":false}`))
	f.Add([]byte(`{"time":"` + now + `","exclusive":true}`))
	f.Add([]byte(`{"time":"9999-01-01T00:00:00Z","exclusive":true}`))
	f.Add([]byte(`{"time":"x"}`))
	f.Add([]byte(`[`))
	ctx := context.Background()
	mem := newMemBackend()
	r, err := Init(ctx, mem)
	if err != nil {
		f.Fatal(err)
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		mem.mu.Lock()
		mem.objs["locks/fuzz"] = b
		mem.mu.Unlock()
		_, _ = r.conflicting(ctx, false, "")
		_, _ = r.conflicting(ctx, true, "")
	})
}

// A tree blob of an unencrypted repository is whatever the storage says
// (the ID only has to match its content): decoding it must end in a tree or
// an error.
func FuzzLoadTree(f *testing.F) {
	f.Add([]byte(`{"nodes":[{"name":"a","type":"file","size":1}]}`))
	f.Add([]byte(`{"nodes":[{"name":"","type":"dir","subtree":"zz"}]}`))
	f.Add([]byte(`null`))
	f.Add([]byte(`{"nodes":[{"name":"a","content":["` + Hash(nil).String() + `"],"size":-1}]}`))
	ctx := context.Background()
	r, err := Init(ctx, newMemBackend())
	if err != nil {
		f.Fatal(err)
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		id, _, err := r.SaveBlob(ctx, TreeBlob, b)
		if err != nil {
			t.Skip()
		}
		_, _ = r.LoadTree(ctx, id)
	})
}

// A key file is read before the password is known, and may be planted: its
// parameters must be checked before they reach argon2 (which panics on zero
// rounds and would take all memory otherwise).
func FuzzOpenKeyFile(f *testing.F) {
	ctx := context.Background()
	base := newMemBackend()
	if _, err := Init(ctx, base, Password("fuzz")); err != nil {
		f.Fatal(err)
	}
	var keyName string
	var valid []byte
	for n, b := range base.objs {
		if len(n) > 5 && n[:5] == "keys/" {
			keyName, valid = n, b
		}
	}
	if keyName == "" {
		f.Fatal("no key file written")
	}
	f.Add(valid)
	f.Add([]byte(`{"kdf":"argon2id","memory":0,"time":0,"threads":0}`))
	f.Add([]byte(`{"kdf":"argon2id","memory":4294967295,"time":1,"threads":1}`))
	f.Fuzz(func(t *testing.T, b []byte) {
		mem := newMemBackend()
		for n, o := range base.objs {
			mem.objs[n] = o
		}
		mem.objs[keyName] = b
		r, err := Open(ctx, mem, Password("fuzz"))
		if err == nil {
			r.Close()
		}
	})
}
