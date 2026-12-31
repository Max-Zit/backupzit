package backend

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// A delete whose answer was lost is asked again and finds nothing any more:
// that is a success. The same answer at the first try is not.
func TestHardenedRemoveLostAnswer(t *testing.T) {
	deletes, lose := 0, true
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			return
		}
		deletes++
		if deletes == 1 && lose {
			panic(http.ErrAbortHandler)
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	h := &Hardened{base: srv.URL + "/", prefix: "x", client: srv.Client(), key: "k"}
	if err := h.Remove(context.Background(), "snapshots/aa"); err != nil {
		t.Errorf("delete with a lost answer: %v", err)
	}
	deletes, lose = 0, false
	if err := h.Remove(context.Background(), "snapshots/aa"); !errors.Is(err, ErrNotFound) {
		t.Errorf("delete of a file that is not there: %v", err)
	}
}
