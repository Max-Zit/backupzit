package uicheck

import (
	"strings"
	"testing"

	"golang.org/x/net/html"
)

// TestRestoreFormFields: text fields of restore forms are full width and
// not filled in by the browser (#145).
func TestRestoreFormFields(t *testing.T) {
	page := func(form string) string {
		return `<!DOCTYPE html><html><body>` + form + `</body></html>`
	}
	for _, c := range []struct {
		name, form string
		want       []string // parts of the problems, none when empty
	}{
		{"0.72 database name", `<form method="post" action="/runs/7/restore"><label class="check"><input type="radio" name="target_mode" value="new"> As a new database named <input name="target" class="narrow"></label><button>Restore</button></form>`,
			[]string{`"target" of the restore form /runs/7/restore lacks autocomplete`, `text field "target" of the restore form /runs/7/restore is a narrow field`}},
		{"own label", `<form method="post" action="/runs/7/restore"><label class="check"><input type="radio" name="target_mode" value="new"> As a new database</label><label>Name<input type="text" name="target" autocomplete="off"></label><button>Restore</button></form>`, nil},
		{"narrow class", `<form method="post" action="/runs/7/files-download"><label>Folder<input name="target" class="narrow" autocomplete="off"></label><button>Go</button></form>`,
			[]string{`is a narrow field`}},
		{"number next to a radio", `<form method="post" action="/runs/7/restore"><label class="check"><input type="radio" name="id_mode" value="custom"> ID <input name="new_vmid" type="number" class="narrow" autocomplete="off"></label><button>Go</button></form>`, nil},
		{"number without autocomplete", `<form method="post" action="/runs/7/restore"><label>VM ID<input name="vmid" type="number"></label><button>Go</button></form>`,
			[]string{`"vmid" of the restore form /runs/7/restore lacks autocomplete`}},
		{"other forms unchecked", `<form method="post" action="/jobs/3/edit"><label class="check"><input type="checkbox" name="x"> keep <input name="days" class="narrow"></label><button>Save</button></form>`, nil},
	} {
		body := page(c.form)
		doc, err := html.Parse(strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		var r Result
		CheckPage(&r, "/p", doc, body)
		if len(r.Problems) != len(c.want) {
			t.Errorf("%s: problems %q, want %d", c.name, r.Problems, len(c.want))
			continue
		}
		for i, w := range c.want {
			if !strings.Contains(r.Problems[i], w) {
				t.Errorf("%s: problem %q lacks %q", c.name, r.Problems[i], w)
			}
		}
	}
}
