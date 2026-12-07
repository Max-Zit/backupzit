package backend

import (
	"context"
	"slices"
	"testing"

	"github.com/max-zit/backupzit/internal/testutil"
)

// S6: names a storage lists must stay inside the repository, or a later
// delete of a listed name reaches outside it.
func TestValidName(t *testing.T) {
	for _, tc := range []struct {
		name string
		ok   bool
	}{
		{"config", true},
		{"data/ab/abcdef", true},
		{"locks/1a2b", true},
		{"..", false},
		{"data/../../other", false},
		{"data/./x", false},
		{"data//x", false},
		{"/etc/passwd", false},
		{"data/", false},
		{"", false},
		{`data\..\x`, false},
		{"data/x\x00y", false},
	} {
		if got := validName(tc.name); got != tc.ok {
			t.Errorf("validName(%q) = %v, want %v", tc.name, got, tc.ok)
		}
	}
	for _, tc := range []struct {
		name string
		ok   bool
	}{{"ab", true}, {"..", false}, {".", false}, {"", false}, {"a/b", false}, {`a\b`, false}} {
		if got := validEntry(tc.name); got != tc.ok {
			t.Errorf("validEntry(%q) = %v, want %v", tc.name, got, tc.ok)
		}
	}
}

func TestS3ListDropsUnsafeNames(t *testing.T) {
	srv, err := testutil.StartS3Server("bkt")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	ctx := context.Background()
	be, err := Open(ctx, "s3://"+srv.Host+"/bkt/p?tls=false", Options{S3AccessKey: "k", S3SecretKey: "s"})
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"p/data/aa/good", "p/data/../../outside", "p/data//double", `p/data/back\slash`} {
		if err := srv.Replace("bkt", k, []byte("x")); err != nil {
			t.Fatal(err)
		}
	}
	names, err := be.List(ctx, "data")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(names, []string{"data/aa/good"}) {
		t.Errorf("listed %q, want only data/aa/good", names)
	}
}
