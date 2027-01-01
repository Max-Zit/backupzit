package server_test

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"testing"
)

// countBody tells how much of a request body was sent.
type countBody struct {
	r io.Reader
	n int64
}

func (c *countBody) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// A GET has no body: nobody who is not signed in makes the console read, or
// keep in temporary files, a large form sent with one.
func TestGetBodyIsNotRead(t *testing.T) {
	e := setup(t)
	const size = 64 << 20
	for _, p := range []string{"/login/sso?next=/jobs", "/login", "/"} {
		var head bytes.Buffer
		mw := multipart.NewWriter(&head)
		if _, err := mw.CreateFormFile("next", "big"); err != nil {
			t.Fatal(err)
		}
		body := &countBody{r: io.MultiReader(&head, io.LimitReader(zeros{}, size))}
		req, _ := http.NewRequest("GET", e.ts.URL+p, body)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		c := *e.ts.Client()
		c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		if resp, err := c.Do(req); err == nil {
			_ = resp.Body.Close()
		}
		if body.n > size/4 {
			t.Errorf("%s: the console took %d MiB of the body", p, body.n>>20)
		}
	}
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { return len(p), nil }
