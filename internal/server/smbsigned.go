package server

import (
	"path/filepath"

	"github.com/max-zit/backupzit/internal/backend"
)

// KeepSMBSigned makes the console remember in its data folder which SMB servers
// signed its connections, as the agents do: in memory only, the first answer
// after every restart was trusted again (0.88).
func KeepSMBSigned(dataDir string) {
	backend.SMBSignedFile = filepath.Join(dataDir, "smb-signed.json")
	backend.SMBSignedProgram = "console"
}
