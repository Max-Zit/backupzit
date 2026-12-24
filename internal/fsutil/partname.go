package fsutil

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"time"
)

// A restored file is written under a temporary name in its folder and then
// renamed. The name does not contain the file's own: names may be as long
// as the file system allows (255 bytes on Linux, 255 UTF-16 units on
// Windows), and up to 0.80 a file whose name left no room for ".bzpart"
// could not be restored. It is random, so that it is not the name of a
// file of the user, and holds the time it was made: a later restore into
// the folder knows the ones a killed restore left there. (Files named
// "<name>.bzpart", left by 0.80 and older, are not removed: nothing tells
// them from a file of the user.)

// partSuffix ends the names of part files, as before 0.81.
const partSuffix = ".bzpart"

// partAge is when a part file counts as left behind; a restore that runs
// at the same time may still be writing a younger one.
const partAge = 7 * 24 * time.Hour

var partRe = regexp.MustCompile(`^\.bz-([0-9a-f]{8,12})-[0-9a-f]{16}\.bzpart$`)

// PartName returns a new name for a part file.
func PartName() string { return partName(time.Now()) }

func partName(now time.Time) string {
	var b [8]byte
	_, _ = rand.Read(b[:]) // never fails (crypto/rand)
	return fmt.Sprintf(".bz-%08x-%s%s", now.Unix(), hex.EncodeToString(b[:]), partSuffix)
}

// RemoveOldParts removes the part files an interrupted restore left in the
// folder dir of root. Errors do not matter: the restore does not need it.
func RemoveOldParts(root *os.Root, dir string) {
	f, err := root.Open(dir)
	if err != nil {
		return
	}
	defer f.Close()
	var old []string
	for {
		names, err := f.Readdirnames(1024)
		for _, n := range names {
			m := partRe.FindStringSubmatch(n)
			if m == nil {
				continue
			}
			if at, err := strconv.ParseInt(m[1], 16, 64); err == nil && time.Since(time.Unix(at, 0)) > partAge {
				old = append(old, n)
			}
		}
		if err != nil || len(names) == 0 {
			break
		}
	}
	for _, n := range old {
		if dir != "." {
			n = dir + string(os.PathSeparator) + n
		}
		_ = root.Remove(n)
	}
}
