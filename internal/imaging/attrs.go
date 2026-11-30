package imaging

import (
	"fmt"
	"io/fs"
	"os"
	"runtime"
	"strings"
)

// DOSAttrs are the attributes a restore of NTFS files sets on Windows:
// read-only, hidden and system. (Sparse is decided by the data, see
// vmfs.copySparse; archive and the others are left as Windows sets them.)
const DOSAttrs = AttrReadOnly | AttrHidden | AttrSystem

// KeyOf returns the FileKey of the open file f (Windows; zero elsewhere).
func KeyOf(f *os.File) FileKey { return keyOf(f) }

// Written is a file or folder a restore wrote whose DOS attributes it sets
// once the file's streams are written: a read-only file refuses them.
type Written struct {
	Path   string // inside the backed up volume, for messages
	Target string // where it was written
	Attrs  uint32 // the Entry's Attrs
	Key    FileKey
}

// SetAttrs sets w's attributes (Target.SetAttrs).
func (w Written) SetAttrs(tg *Target) error {
	if w.Attrs&DOSAttrs == 0 {
		return nil
	}
	return tg.SetAttrs(w.Target, w.Attrs, w.Key)
}

// SetAttrs adds the DOS attributes read-only, hidden and system in attrs
// (an Entry's Attrs) to the restored file or folder p. The entry is opened
// through the folder p is in and as it is: a link put at the name gets them
// itself, nothing it points to. With a key (a file), they are set only
// while the entry is still the file the restore wrote: by name, a hard link
// to another file put there meanwhile would get them. Attributes are only
// added, never removed: an existing folder keeps its own.
//
// Only Windows has these attributes; elsewhere it does nothing (a read-only
// file loses its write permission through its handle instead, see
// ReadOnlyPerm).
func (t *Target) SetAttrs(p string, attrs uint32, key FileKey) error {
	if runtime.GOOS != "windows" || attrs&DOSAttrs == 0 {
		return nil
	}
	root, rel, err := t.at(p)
	if err != nil {
		return err
	}
	return setAttrs(root, rel, attrs&DOSAttrs, key)
}

// ReadOnlyPerm returns the permissions for a restored file that would get
// perm: outside Windows a read-only file (attrs, an Entry's Attrs) loses
// the write permission. On Windows SetAttrs sets the attribute itself.
func ReadOnlyPerm(perm fs.FileMode, attrs uint32) fs.FileMode {
	if runtime.GOOS == "windows" || attrs&AttrReadOnly == 0 {
		return perm
	}
	return perm &^ 0o222
}

// maxLinkPaths limits the paths LinksMessage names.
const maxLinkPaths = 10

// LinksMessage is how a restore reports the symbolic links and junctions
// (Entry.IsLink) it wrote as empty files or folders.
func LinksMessage(paths []string) string {
	var b strings.Builder
	if len(paths) == 1 {
		b.WriteString("1 symbolic link or junction was restored as an empty file or folder (links themselves are not restored): ")
	} else {
		fmt.Fprintf(&b, "%d symbolic links and junctions were restored as empty files or folders (links themselves are not restored): ", len(paths))
	}
	shown := paths[:min(len(paths), maxLinkPaths)]
	b.WriteString(strings.Join(shown, ", "))
	if len(paths) > len(shown) {
		fmt.Fprintf(&b, " and %d more", len(paths)-len(shown))
	}
	return b.String()
}
