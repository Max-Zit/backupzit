package m365

import (
	"slices"
	"strings"
)

// A backup only reads. An app that was given more could be used by whoever
// takes over the agent or the console, who hold its secret, to change or
// delete data in the tenant: BackupZit refuses it for new jobs and warns about
// it on existing ones (0.88).

// ExtraRights are the granted application permissions that are not known to
// only read, sorted. Microsoft names a permission <what>.<operation>[.<which>]
// (Mail.Read, Files.Read.All, Mail.ReadBasic.All): only the operations Read and
// ReadBasic count as reading. Everything else is named, also one that is not
// known here (Sites.Selected, which can hold the right to write to a site).
func ExtraRights(roles []string) []string {
	var out []string
	for _, r := range roles {
		if p := strings.Split(r, "."); len(p) < 2 || len(p) > 3 || p[1] != "Read" && p[1] != "ReadBasic" {
			out = append(out, r)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}
