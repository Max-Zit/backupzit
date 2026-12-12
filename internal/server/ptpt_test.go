package server_test

import (
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
)

// European Portuguese is a language of its own next to the existing
// (Brazilian) Portuguese: the console and every guide page are shown in it.
func TestEuropeanPortuguese(t *testing.T) {
	e := setup(t)
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	_, _, body := admin.do("GET", "/", nil)
	for _, want := range []string{`<option value="pt" `, `>Português (Brasil)</option>`, `<option value="pt-PT" `, `>Português (Portugal)</option>`} {
		if !strings.Contains(body, want) {
			t.Errorf("language list without %q", want)
		}
	}
	admin.do("POST", "/lang", url.Values{"lang": {"pt-PT"}, "back": {"/"}})
	_, _, body = admin.do("GET", "/", nil)
	if !strings.Contains(body, `<html lang="pt-PT"`) || !strings.Contains(body, "Definições") || !strings.Contains(body, "Tarefas de cópia de segurança") {
		t.Error("dashboard not in European Portuguese")
	}
	admin.do("POST", "/lang", url.Values{"lang": {"pt"}, "back": {"/"}})
	if _, _, body = admin.do("GET", "/", nil); !strings.Contains(body, `<html lang="pt"`) || !strings.Contains(body, "Configurações") {
		t.Error("Brazilian Portuguese changed")
	}

	admin.do("POST", "/lang", url.Values{"lang": {"pt-PT"}, "back": {"/"}})
	files, err := os.ReadDir("templates/docs/pt-PT")
	if err != nil {
		t.Fatal(err)
	}
	h1 := regexp.MustCompile(`<h1[^>]*>[^<]*</h1>`)
	n := 0
	for _, f := range files {
		slug := strings.TrimSuffix(strings.TrimPrefix(f.Name(), "doc_"), ".html")
		src, err := os.ReadFile("templates/docs/pt-PT/" + f.Name())
		if err != nil {
			t.Fatal(err)
		}
		head := h1.FindString(string(src))
		code, _, body := admin.do("GET", "/docs/"+slug, nil)
		if code != 200 || !strings.Contains(body, `<html lang="pt-PT"`) || head == "" || !strings.Contains(body, head) {
			t.Errorf("/docs/%s: %d, heading %q not shown in pt-PT", slug, code, head)
		}
		n++
	}
	if n < 20 {
		t.Errorf("only %d guide pages in pt-PT", n)
	}
	if _, _, body = admin.do("GET", "/docs/search?q="+url.QueryEscape("ficheiros"), nil); !strings.Contains(body, "<mark>") {
		t.Error("search does not find the European Portuguese text")
	}
}
