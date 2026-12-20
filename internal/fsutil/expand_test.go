package fsutil

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
)

func mkdirs(t *testing.T, root string, dirs ...string) {
	t.Helper()
	for _, d := range dirs {
		if err := os.MkdirAll(filepath.Join(root, filepath.FromSlash(d)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

func setProfiles(t *testing.T, os_, root string, homes ...string) {
	t.Helper()
	g, u, h := goos, usersRoot, homeDirs
	goos, usersRoot, homeDirs = os_, func() string { return root }, homes
	t.Cleanup(func() { goos, usersRoot, homeDirs = g, u, h })
}

func rel(t *testing.T, root string, paths []string) []string {
	t.Helper()
	var out []string
	for _, p := range paths {
		r, err := filepath.Rel(root, p)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, filepath.ToSlash(r))
	}
	return out
}

func TestExpandUsersWindows(t *testing.T) {
	root := t.TempDir()
	mkdirs(t, root, "ana/Desktop", "ana/Documents", "marko/Documents", "marko/OneDrive - MaxZit/Desktop",
		"Public/Desktop", "Default/Desktop", ".hidden/Desktop")
	setProfiles(t, "windows", root)

	got, unmatched := ExpandSources([]string{"{users}/Desktop", `{USERS}\Documents`, "{users}/Downloads"})
	want := []string{"ana/Desktop", "marko/OneDrive - MaxZit/Desktop", "ana/Documents", "marko/Documents"}
	if r := rel(t, root, got); !slices.Equal(r, want) {
		t.Fatalf("paths = %v, want %v", r, want)
	}
	if !slices.Equal(unmatched, []string{"{users}/Downloads"}) {
		t.Fatalf("unmatched = %v", unmatched)
	}
	got, _ = ExpandSources([]string{"{users}"})
	if r := rel(t, root, got); !slices.Equal(r, []string{"ana", "marko"}) {
		t.Fatalf("whole profiles = %v", r)
	}
}

func TestExpandWildcards(t *testing.T) {
	root := t.TempDir()
	mkdirs(t, root, "ana/Desktop", "Public/Desktop", "data/p1/docs", "data/p2/docs", "data/p3/other")
	setProfiles(t, "linux", root)

	plain := filepath.Join(root, "data")
	got, unmatched := ExpandSources([]string{
		filepath.Join(root, "*", "Desktop"),      // system profile Public left out
		filepath.Join(root, "data", "*", "docs"), // any wildcard folder
		plain, plain,                             // plain paths kept once
		filepath.Join(root, "nothing", "*"), // matches nothing
	})
	want := []string{"ana/Desktop", "data/p1/docs", "data/p2/docs", "data"}
	if r := rel(t, root, got); !slices.Equal(r, want) {
		t.Fatalf("paths = %v, want %v", r, want)
	}
	if len(unmatched) != 1 {
		t.Fatalf("unmatched = %v", unmatched)
	}
}

func TestExpandUsersLinuxRoot(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	admin := filepath.Join(root, "root")
	mkdirs(t, root, "home/ana/Documents", "root/Documents")
	setProfiles(t, "linux", home, admin, filepath.Join(root, "missing"))
	got, _ := ExpandSources([]string{"{users}/Documents"})
	if r := rel(t, root, got); !slices.Equal(r, []string{"home/ana/Documents", "root/Documents"}) {
		t.Fatalf("paths = %v", r)
	}
}

func TestIsPattern(t *testing.T) {
	for p, want := range map[string]bool{
		"{users}": true, "{users}/Desktop": true, `{Users}\Documents`: true, "C:\\Users\\*\\Desktop": true,
		"/srv/data": false, `D:\Projects [2024]`: false, "{usersx}/a": false, "/srv/{users}": false,
	} {
		if IsPattern(p) != want {
			t.Errorf("IsPattern(%q) = %v", p, !want)
		}
	}
}

// On Windows a wildcard ignores upper and lower case, like the file system.
func TestExpandWildcardsFoldCase(t *testing.T) {
	root := t.TempDir()
	mkdirs(t, root, "Ana/Desktop", "Marko/DESKTOP", "Data/Proj1/Docs")
	setProfiles(t, "windows", root)
	got, _ := ExpandSources([]string{filepath.Join(root, "*", "desktop"), filepath.Join(root, "data", "PROJ*", "docs")})
	want := []string{"Ana/Desktop", "Marko/DESKTOP", "Data/Proj1/Docs"}
	if r := rel(t, root, got); !slices.Equal(r, want) {
		t.Fatalf("paths = %v, want %v", r, want)
	}
}

// A folder the listing does not show but that exists (an 8.3 short name such
// as C:\Users\RUNNER~1, which is how a runner's temp folder is named) is
// still followed by a wildcard path.
func TestExpandWildcardsThroughAnUnlistedName(t *testing.T) {
	root := t.TempDir()
	mkdirs(t, root, "short/Ana/Desktop", "short/marko/OneDrive - X/Desktop")
	setProfiles(t, "windows", filepath.Join(root, "short"))
	saved := readDirFold
	readDirFold = func(dir string) ([]os.DirEntry, error) {
		entries, err := saved(dir)
		var out []os.DirEntry
		for _, e := range entries {
			if e.Name() != "short" { // the parent does not list it
				out = append(out, e)
			}
		}
		return out, err
	}
	t.Cleanup(func() { readDirFold = saved })

	got, _ := ExpandSources([]string{filepath.Join(root, "short", "*", "desktop")})
	if r := rel(t, root, got); !slices.Equal(r, []string{"short/Ana/Desktop"}) {
		t.Fatalf("paths = %v", r)
	}
	got, _ = ExpandSources([]string{"{users}/Desktop"})
	if r := rel(t, root, got); !slices.Equal(r, []string{"short/Ana/Desktop", "short/marko/OneDrive - X/Desktop"}) {
		t.Fatalf("users = %v", r)
	}
}

// Brackets in a source are part of the name, not a character class: only *
// and ? are wildcards (IsPattern). "Projects [2024]\*\Docs" finds the folders
// under "Projects [2024]", on Windows (case folding) and elsewhere.
func TestExpandWildcardsBracketsAreLiteral(t *testing.T) {
	for _, os_ := range []string{"linux", "windows"} {
		t.Run(os_, func(t *testing.T) {
			root := t.TempDir()
			mkdirs(t, root, "Projects [2024]/a/Docs", "Projects [2024]/b/Docs", "Projects 2/a/Docs",
				"x]y [z/c/Docs", "[ab]/d/Docs", "a/d/Docs")
			setProfiles(t, os_, root)
			pat := "Projects [2024]"
			if os_ == "windows" {
				pat = "projects [2024]" // case folded
			}
			got, unmatched := ExpandSources([]string{
				filepath.Join(root, pat, "*", "Docs"),
				filepath.Join(root, "x]y [z", "*", "Docs"),
				filepath.Join(root, "[ab]", "*", "Docs"), // not "a" or "b"
				filepath.Join(root, "Projects [2024]", "?"),
			})
			want := []string{"Projects [2024]/a/Docs", "Projects [2024]/b/Docs", "x]y [z/c/Docs", "[ab]/d/Docs",
				"Projects [2024]/a", "Projects [2024]/b"}
			if r := rel(t, root, got); !slices.Equal(r, want) {
				t.Fatalf("paths = %v, want %v", r, want)
			}
			if len(unmatched) != 0 {
				t.Fatalf("unmatched = %v", unmatched)
			}
		})
	}
}

// A bracket name the folder listing does not show (behind an 8.3 short
// name, or a folder that may be entered but not listed) is still followed,
// and its brackets stay literal.
func TestExpandWildcardsShortNameAndBrackets(t *testing.T) {
	root := t.TempDir()
	mkdirs(t, root, "PROGRA~3/Projects [2024]/a/Docs", "PROGRA~3/Projects 2/a/Docs")
	setProfiles(t, "windows", root)
	saved := readDirFold
	readDirFold = func(dir string) ([]os.DirEntry, error) {
		entries, err := saved(dir)
		var out []os.DirEntry
		for _, e := range entries {
			if e.Name() != "PROGRA~3" && e.Name() != "Projects [2024]" { // not listed
				out = append(out, e)
			}
		}
		return out, err
	}
	t.Cleanup(func() { readDirFold = saved })

	got, _ := ExpandSources([]string{filepath.Join(root, "PROGRA~3", "Projects [2024]", "*", "docs")})
	if r := rel(t, root, got); !slices.Equal(r, []string{"PROGRA~3/Projects [2024]/a/Docs"}) {
		t.Fatalf("paths = %v", r)
	}
}

// X1: which sources of a job a backed-up path holds.
func TestCovers(t *testing.T) {
	defer func(g string) { goos = g }(goos)
	goos = runtime.GOOS
	sep := string(filepath.Separator)
	root := filepath.Join(t.TempDir(), "data")
	for _, c := range []struct {
		src, p string
		want   bool
	}{
		{root, root, true},
		{root, filepath.Join(root, "sub"), true},
		{filepath.Join(root, "sub"), root, false}, // only below, never above
		{root, root + "2", false},
		{filepath.Join(root, "*"), filepath.Join(root, "app"), true},
		{filepath.Join(root, "*"), filepath.Join(root, "app", "deep"), true},
		{filepath.Join(root, "a*"), filepath.Join(root, "b"), false},
		{filepath.Join(root, "[x]*"), filepath.Join(root, "[x]1"), true}, // brackets are literal
		{root + sep, root, true},
	} {
		if got := Covers(c.src, c.p); got != c.want {
			t.Errorf("Covers(%q, %q) = %v, want %v", c.src, c.p, got, c.want)
		}
	}
	goos = "windows"
	if runtime.GOOS == "windows" && !Covers(`C:\Data\*`, `c:\data\App`) {
		t.Error("case must not matter on Windows")
	}
}
