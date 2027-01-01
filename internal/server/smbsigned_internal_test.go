package server

import (
	"path/filepath"
	"testing"

	"github.com/max-zit/backupzit/internal/backend"
)

func TestKeepSMBSigned(t *testing.T) {
	f, p := backend.SMBSignedFile, backend.SMBSignedProgram
	defer func() { backend.SMBSignedFile, backend.SMBSignedProgram = f, p }()
	dir := t.TempDir()
	KeepSMBSigned(dir)
	if backend.SMBSignedFile != filepath.Join(dir, "smb-signed.json") || backend.SMBSignedProgram != "console" {
		t.Errorf("%q %q", backend.SMBSignedFile, backend.SMBSignedProgram)
	}
}
