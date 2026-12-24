// Package backend abstracts the storage where a repository lives
// (local directory, SFTP, later S3 and SMB).
//
// All names are slash-separated paths relative to the repository root,
// e.g. "config", "snapshots/<id>", "data/ab/<id>".
package backend

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"
)

// ErrNotFound is returned when a named object does not exist.
var ErrNotFound = errors.New("backend: object not found")

// ErrReadOnly is returned for writes to a point-in-time view.
var ErrReadOnly = errors.New("backend: point-in-time view is read-only")

// Backend is a flat object store addressed by slash-separated names.
type Backend interface {
	// Save atomically stores data under name. Readers never observe a
	// partially written object.
	Save(ctx context.Context, name string, data []byte) error
	// Load returns the full content of name.
	Load(ctx context.Context, name string) ([]byte, error)
	// LoadRange returns length bytes starting at offset. A negative offset
	// counts from the end of the object.
	LoadRange(ctx context.Context, name string, offset int64, length int) ([]byte, error)
	// Size returns the size of name in bytes.
	Size(ctx context.Context, name string) (int64, error)
	// List returns all object names below dir (recursively), relative to
	// the repository root.
	List(ctx context.Context, dir string) ([]string, error)
	// Remove deletes name.
	Remove(ctx context.Context, name string) error
	// Location describes the backend for humans/logs.
	Location() string
	Close() error
}

// DirRemover is implemented by storage with real folders (SFTP, SMB, local
// disks): it removes the empty folders of a repository once all its
// objects were deleted, the repository folder itself included. Folders
// that still hold files stay.
type DirRemover interface {
	RemoveDirs(ctx context.Context) error
}

// Retainer is implemented by storage that can make objects immutable
// (S3 Object Lock).
type Retainer interface {
	// LockDays is the immutability period for new objects, 0 if off.
	LockDays() int
	// KeepLocked makes sure the named files stay immutable for at least
	// LockDays from now. It returns how many locks had to be extended.
	KeepLocked(ctx context.Context, names []string) (int, error)
}

// PackSaver is implemented by storage that wants to know which packs hold
// tree blobs (tape: those stay on disk as well, for browsing and restore
// planning). The repository then saves packs through SavePack instead of
// Save; everything else is unchanged.
type PackSaver interface {
	SavePack(ctx context.Context, name string, data []byte, hasTrees bool) error
}

// AsPackSaver returns be (or the storage it wraps) as a PackSaver.
func AsPackSaver(be Backend) (PackSaver, bool) {
	for range 8 {
		if ps, ok := be.(PackSaver); ok {
			return ps, true
		}
		u, ok := be.(interface{ Unwrap() Backend })
		if !ok {
			return nil, false
		}
		be = u.Unwrap()
	}
	return nil, false
}

// Options holds credentials and settings needed to open a backend.
type Options struct {
	SFTPPassword string
	SFTPKeyFile  string
	SFTPHostKey  string // pinned host key fingerprint, "SHA256:..."
	SFTPInsecure bool   // skip host key verification (tests only)
	S3AccessKey  string
	S3SecretKey  string
	S3Region     string
	// S3LockDays > 0 writes objects with Object Lock (COMPLIANCE) for that many days.
	S3LockDays  int
	SMBPassword string
	SMBDomain   string
	// AzureKey (storage account key) or AzureSAS authenticate Azure Blob Storage.
	AzureKey string
	AzureSAS string
	// HardenedKey and HardenedFingerprint authenticate a hardened repository.
	HardenedKey         string
	HardenedFingerprint string // pinned TLS certificate, "SHA256:..."
	// Uploads is how many packs go to an object store (S3, Azure) at once
	// and how many blocks a restore reads from it at once; 0 = 4.
	Uploads int
	// AsOf opens a read-only view of the storage as it was at that time
	// (S3 with Object Lock, hardened repository).
	AsOf time.Time
	// Tape targets (storage target kind "tape"): the non-rewinding drive
	// device, the optional SCSI medium changer (empty = standalone drive),
	// the block size in bytes (0 = 262144), the media pool, the folder of
	// the tape sets' local mirrors (empty = /var/lib/backupzit/tape) and
	// the drive's data transfer element number in the changer.
	TapeDrive      string
	TapeChanger    string
	TapeBlockSize  int
	TapePool       string
	TapeMirrorDir  string
	TapeDriveIndex int
	// The folder on a fast disk (empty: memory) and the size of the chunks
	// a copy collects before it writes to tape.
	TapeBufferDir string
	TapeBufferGiB int
}

// Open parses a repository location and opens the matching backend.
//
//	/path/to/repo, C:\repo, local:/path   -> local directory
//	sftp://user@host[:port]/path          -> SFTP
//	s3://endpoint[:port]/bucket[/prefix]   -> S3 (?tls=false for plain HTTP)
//	smb://[domain;]user@host/share[/path]  -> SMB2/3 share
//	hardened://host[:port]/path             -> backupzit hardened repository
//	azure://account/container[/prefix]     -> Azure Blob Storage
//	usb://LABEL[*]/path                     -> removable disk found by its volume label
func Open(ctx context.Context, location string, opts Options) (Backend, error) {
	switch {
	case strings.HasPrefix(location, "sftp://"):
		u, err := url.Parse(location)
		if err != nil {
			return nil, fmt.Errorf("parse sftp url: %w", err)
		}
		return OpenSFTP(ctx, u, opts)
	case strings.HasPrefix(location, "s3://"):
		u, err := url.Parse(location)
		if err != nil {
			return nil, fmt.Errorf("parse s3 url: %w", err)
		}
		return OpenS3(ctx, u, opts)
	case strings.HasPrefix(location, "smb://"):
		u, err := url.Parse(location)
		if err != nil {
			return nil, fmt.Errorf("parse smb url: %w", err)
		}
		return OpenSMB(ctx, u, opts)
	case strings.HasPrefix(location, "usb://"):
		dir, _, err := ResolveUSB(location)
		if err != nil {
			return nil, err
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
		return OpenLocal(dir)
	case strings.HasPrefix(location, "azure://"):
		u, err := url.Parse(location)
		if err != nil {
			return nil, fmt.Errorf("parse azure url: %w", err)
		}
		return OpenAzure(ctx, u, opts)
	case strings.HasPrefix(location, "hardened://"):
		u, err := url.Parse(location)
		if err != nil {
			return nil, fmt.Errorf("parse hardened repository url: %w", err)
		}
		return OpenHardened(ctx, u, opts)
	case strings.HasPrefix(location, "local:"):
		return OpenLocal(strings.TrimPrefix(location, "local:"))
	case strings.Contains(location, "://"):
		return nil, fmt.Errorf("unsupported repository scheme in %q", location)
	default:
		return OpenLocal(location)
	}
}

// validName reports whether a name a storage listed is a plain relative
// object name: no empty parts, no "." or "..", no backslash or NUL and not
// absolute. Listings are filtered with it (S6): a storage (or whoever
// controls it) could otherwise list a name like "data/../../other" that
// makes a later delete reach outside the repository.
func validName(name string) bool {
	if name == "" || strings.ContainsAny(name, "\\\x00") {
		return false
	}
	for _, p := range strings.Split(name, "/") {
		if p == "" || p == "." || p == ".." {
			return false
		}
	}
	return true
}

// validEntry reports whether one name of a folder listing (SFTP, SMB) is
// a plain file or folder name; other entries are skipped, not walked.
func validEntry(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/\\\x00")
}

// validNames keeps the names that pass validName.
func validNames(names []string) []string {
	out := names[:0]
	for _, n := range names {
		if validName(n) {
			out = append(out, n)
		}
	}
	return out
}
