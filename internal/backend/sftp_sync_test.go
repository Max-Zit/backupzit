package backend

import (
	"errors"
	"fmt"
	"testing"

	"github.com/pkg/sftp"
)

// Only a server without the fsync extension may skip the sync of an
// upload; any other sync error fails it.
func TestSFTPSyncUnsupported(t *testing.T) {
	for _, c := range []struct {
		err  error
		want bool
	}{
		{&sftp.StatusError{Code: 8}, true}, // SSH_FX_OP_UNSUPPORTED, also what the client says without the extension
		{fmt.Errorf("wrapped: %w", &sftp.StatusError{Code: 8}), true},
		{&sftp.StatusError{Code: 4}, false}, // SSH_FX_FAILURE (EIO, a full disk)
		{errors.New("connection lost"), false},
	} {
		if got := syncUnsupported(c.err); got != c.want {
			t.Errorf("%v: %v, want %v", c.err, got, c.want)
		}
	}
}
