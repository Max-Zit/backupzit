package server

import (
	"strings"
	"sync"
	"testing"
)

// A panic in a helper goroutine of a request (dashboard parts, the
// coverage's three queries) becomes an error of that request instead of
// stopping the console (#149 review).
func TestRecoverIntoTurnsPanicIntoError(t *testing.T) {
	var got error
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer recoverInto(func(err error) { got = err })
		var m map[string]int
		m["x"] = 1 // nil map write panics
	}()
	wg.Wait()
	if got == nil || !strings.Contains(got.Error(), "panic:") {
		t.Fatalf("got %v, want a panic error", got)
	}
	// Without a panic nothing is reported.
	got = nil
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer recoverInto(func(err error) { got = err })
	}()
	wg.Wait()
	if got != nil {
		t.Fatalf("no panic, got %v", got)
	}
}
