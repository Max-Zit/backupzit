package server

import (
	"io/fs"
	"regexp"
	"strings"
	"testing"
)

// #179: a native file input shows the browser's language ("Choose File" in
// a Serbian console). Every file input of the console sits in a filepick:
// the console's translated button over the real input.
func TestFileInputsInFilepick(t *testing.T) {
	fileInput := regexp.MustCompile(`<span class="filepick"><input type="file"[^>]*><span class="btn" aria-hidden="true">\{\{T "Choose file"\}\}</span><span class="filepick-name muted small" data-none="\{\{T "No file chosen"\}\}">`)
	n := 0
	err := fs.WalkDir(templateFS, "templates", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".html") {
			return err
		}
		b, err := fs.ReadFile(templateFS, p)
		if err != nil {
			return err
		}
		all := strings.Count(string(b), `type="file"`)
		picks := len(fileInput.FindAllIndex(b, -1))
		if all != picks {
			t.Errorf("%s: %d file inputs, %d of them in a filepick", p, all, picks)
		}
		n += all
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if n == 0 {
		t.Fatal("no file inputs found")
	}
}
