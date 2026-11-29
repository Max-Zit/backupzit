package server

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/max-zit/backupzit/internal/api"
)

// A job command's output with a NUL character (PowerShell prints the empty
// drive letter of a partition as [char]0) must not make the run result
// undeliverable: PostgreSQL refuses \u0000 in text and jsonb.
func TestReadJSONReplacesNUL(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{`{"message":"P 1:1 \u0000 16MB"}`, "P 1:1 � 16MB"},
		{`{"message":"a\\u0000b"}`, `a\u0000b`}, // an escaped backslash: the text \u0000 stays
		{`{"message":"a\\\u0000b"}`, "a\\�b"},   // a backslash, then a NUL
		{`{"message":"\u00001\u0000"}`, "�1�"},
		{`{"message":"no nul here"}`, "no nul here"},
	} {
		r := httptest.NewRequest("POST", "/", strings.NewReader(tc.in))
		var res api.RunResult
		if err := readJSON(r, &res); err != nil {
			t.Fatalf("%s: %v", tc.in, err)
		}
		if res.Message != tc.want {
			t.Errorf("%s: message %q, want %q", tc.in, res.Message, tc.want)
		}
	}
	// Raw JSON fields (details, stats) keep no NUL escape either.
	r := httptest.NewRequest("POST", "/", strings.NewReader(`{"commands":[{"stage":"pre","output":"x\u0000"}],"details":{"note":"y\u0000"}}`))
	var res api.RunResult
	if err := readJSON(r, &res); err != nil {
		t.Fatal(err)
	}
	if res.Commands[0].Output != "x�" || strings.Contains(string(res.Details), `\u0000`) {
		t.Errorf("commands %q, details %s", res.Commands[0].Output, res.Details)
	}
	var d map[string]string
	if err := json.Unmarshal(res.Details, &d); err != nil || d["note"] != "y�" {
		t.Errorf("details %s: %v", res.Details, err)
	}
}
