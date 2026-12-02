// Package units formats sizes the same way everywhere in BackupZit's
// user-facing texts (agent messages, console pages, the recovery
// program): binary units, one decimal place, the same unit letters.
package units

import (
	"fmt"
	"strings"
)

// Bytes formats a size in binary units, e.g. "39.7 GiB" — the units of
// the size fields, so a size reads the same everywhere. The unit stays
// GiB in every language because the size fields say GiB. comma writes
// the decimal comma that the German, French and most other translations
// use (English, Japanese and Chinese keep the point).
func Bytes(b uint64, comma bool) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := uint64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	s := fmt.Sprintf("%.1f %ciB", float64(b)/float64(div), "KMGTPE"[exp])
	if comma {
		s = strings.Replace(s, ".", ",", 1)
	}
	return s
}
