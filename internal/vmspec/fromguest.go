package vmspec

import (
	"errors"

	"github.com/max-zit/backupzit/internal/repo"
)

// ErrNotConvertible is returned for guests that cannot go to another
// platform (Proxmox containers, guests without disk images).
var ErrNotConvertible = errors.New("this guest cannot be restored to another hypervisor")

// FromGuest reads the configuration stored with the backup of g into a
// Spec. The disks keep their order of boot on the source.
func FromGuest(g repo.Guest) (Spec, error) {
	return Spec{}, errors.New("vmspec.FromGuest: not implemented yet")
}
