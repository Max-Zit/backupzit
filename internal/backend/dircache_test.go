package backend

import (
	"errors"
	"testing"
)

func TestDirCache(t *testing.T) {
	var c dirCache
	calls := 0
	mk := func(string) error { calls++; return nil }
	for range 5 {
		if err := c.ensure(`a\data\00`, mk); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.ensure(`a\data\01`, mk); err != nil || calls != 2 {
		t.Fatalf("%d calls for two folders: %v", calls, err)
	}
	c.forget(`a\data\00`)
	c.ensure(`a\data\00`, mk)
	if calls != 3 {
		t.Errorf("a forgotten folder was not made again (%d calls)", calls)
	}
	// A failure is not remembered.
	fail := errors.New("denied")
	if err := c.ensure("x", func(string) error { return fail }); !errors.Is(err, fail) {
		t.Fatal(err)
	}
	calls = 0
	c.ensure("x", mk)
	if calls != 1 {
		t.Error("a failed mkdir was remembered")
	}
}
