package server_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/api"
)

// 0.70 review P3: enrollment is open to anyone before the token is checked,
// so its request is small (64 KiB).
func TestEnrollRequestSize(t *testing.T) {
	e := setup(t)
	body := `{"token":"x","hostname":"` + strings.Repeat("a", 100<<10) + `"}`
	resp, err := e.ts.Client().Post(e.ts.URL+api.PathEnroll, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("a 100 KiB enrollment request: %d", resp.StatusCode)
	}
	resp, err = e.ts.Client().Post(e.ts.URL+api.PathEnroll, "application/json", strings.NewReader(`{"token":"x","hostname":"pc1"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("a small request with a wrong token: %d", resp.StatusCode)
	}
}
