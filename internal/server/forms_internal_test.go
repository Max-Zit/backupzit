package server

import (
	"io/fs"
	"regexp"
	"strings"
	"testing"
)

// The job create and edit forms keep their values when the console sends
// them back with an error (#160): app.js saves and restores forms marked
// data-keep-form, and never keeps passwords, codes or hidden fields.
func TestJobFormsKeepValuesOnError(t *testing.T) {
	forms := map[string]string{
		"templates/job_new.html":      `<form method="post" action="/jobs" class="stack" data-keep-form="job-new">`,
		"templates/target_new.html":   `<form method="post" action="/targets" class="stack" data-keep-form="target-new">`,
		"templates/user_new.html":     `<form method="post" action="/users" class="stack" data-keep-form="user-new">`,
		"templates/jobedit.html":      `<form method="post" action="/jobs/{{.ID}}/edit" class="stack" data-keep-form="job-edit">`,
		"templates/jobgroupedit.html": `<form method="post" action="/job-groups/{{.ID}}/edit" class="stack" data-keep-form="jobgroup-edit">`,
	}
	for p, want := range forms {
		b, err := templateFS.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), want) {
			t.Errorf("%s: no %s", p, want)
		}
	}
	js, err := staticFS.ReadFile("static/app.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`form[data-keep-form]`,
		`var SKIP_TYPES = ["hidden", "password", "file", "submit", "button", "reset", "image"];`,
		`var SENSITIVE = /pass|secret|token|key|code|otp|reauth|credential/i;`,
		`.has("err") || !document.querySelector(".flash.err")`,
		`sessionStorage.removeItem(KEY);`,
	} {
		if !strings.Contains(string(js), want) {
			t.Errorf("app.js: no %s", want)
		}
	}
}

// Every page template closes each form once: a stray </form> ends the form
// early, and the browser then ignores the buttons after it (issue #9, the
// "Save changes" button of the job edit page did nothing).
func TestTemplateFormsBalanced(t *testing.T) {
	open, closing := regexp.MustCompile(`<form[\s>]`), regexp.MustCompile(`</form>`)
	err := fs.WalkDir(templateFS, "templates", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := templateFS.ReadFile(p)
		if err != nil {
			return err
		}
		if o, c := len(open.FindAll(b, -1)), len(closing.FindAll(b, -1)); o != c {
			t.Errorf("%s: %d <form> but %d </form>", p, o, c)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
