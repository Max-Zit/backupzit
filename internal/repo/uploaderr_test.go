package repo

import (
	"bytes"
	"context"
	"errors"
	"testing"
)

// A pack upload that fails on a sequential backend (local, SFTP, SMB) must
// fail everything after it: before, its blobs stayed "pending", a later
// save of the same data counted as stored (the next VM of the run) and
// Flush succeeded, so a snapshot could reference data that was never
// uploaded.
func TestFailedSequentialUploadIsSticky(t *testing.T) {
	ctx := context.Background()
	be := newMemBackend()
	r := newTestRepo(t, be, 1<<20)
	if r.maxUploads > 1 {
		t.Fatalf("memBackend should be sequential, got %d uploads", r.maxUploads)
	}
	be.failPacks = 1 // the first pack upload fails
	data := bytes.Repeat([]byte("vm1 block "), 200000)
	if _, _, err := r.SaveBlob(ctx, DataBlob, data); err == nil {
		if err = r.Flush(ctx); err == nil {
			t.Fatal("the failed upload was not reported")
		}
	}
	be.failPacks = 0 // the storage works again
	if _, added, err := r.SaveBlob(ctx, DataBlob, data); err == nil && !added {
		if err := r.Flush(ctx); err == nil {
			t.Fatal("the same data counted as stored after its upload failed, and Flush succeeded")
		}
	}
	if err := r.Flush(ctx); err == nil || !errors.Is(err, errUpload) {
		t.Fatalf("Flush after a failed upload: %v, want the upload error", err)
	}
}

// UploadErr tells a run's VM loop that an upload failed, so it starts no
// further VM: nothing more can be saved, and the next VM would only fail
// with the earlier VM's error (#86). Uploads that work leave it unset, and
// the next run (its own Repository) starts without it.
func TestUploadErrAfterFailedUpload(t *testing.T) {
	ctx := context.Background()
	be := newMemBackend()
	r := newTestRepo(t, be, 1<<20)
	if err := r.UploadErr(); err != nil {
		t.Fatalf("UploadErr before any upload: %v", err)
	}
	// The first VM's data reaches the storage.
	if _, _, err := r.SaveBlob(ctx, DataBlob, bytes.Repeat([]byte("vm1 block "), 200000)); err != nil {
		t.Fatal(err)
	}
	if err := r.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if err := r.UploadErr(); err != nil {
		t.Fatalf("UploadErr after uploads that worked: %v", err)
	}
	// The second VM's pack does not.
	be.failPacks = be.packs + 1
	if _, _, err := r.SaveBlob(ctx, DataBlob, bytes.Repeat([]byte("vm2 block "), 200000)); err == nil {
		_ = r.Flush(ctx)
	}
	if err := r.UploadErr(); !errors.Is(err, errUpload) {
		t.Fatalf("UploadErr after a failed upload: %v, want the upload error", err)
	}
	if err := r.Flush(ctx); !errors.Is(err, errUpload) {
		t.Fatalf("Flush after the failed upload: %v", err)
	}
	// The next run opens the repository again: the storage works again.
	be.failPacks = 0
	r2, err := Open(ctx, be)
	if err != nil {
		t.Fatal(err)
	}
	if err := r2.UploadErr(); err != nil {
		t.Fatalf("UploadErr of the next run: %v", err)
	}
}
