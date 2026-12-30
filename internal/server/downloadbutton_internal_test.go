package server

import (
	"regexp"
	"testing"
)

// The Download button keeps a distance to the password field above it (#206).
func TestDownloadButtonSpacing(t *testing.T) {
	re := regexp.MustCompile(`\{\{template "reauth_download" \$\}\}(\{\{end\}\})?\s*<p(\{\{if \.Data\.StepUp\}\})? class="mt"`)
	for _, f := range []string{"filebrowse.html", "browse.html", "vmbrowse.html"} {
		b, err := templateFS.ReadFile("templates/" + f)
		if err != nil {
			t.Fatal(err)
		}
		if !re.Match(b) {
			t.Errorf("%s: the button follows the confirmation without a margin", f)
		}
	}
}
