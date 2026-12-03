package server

import (
	"strings"
	"testing"
)

// The audit log shows that a job's commands changed, never their text.
func TestCommandsAuditHidesTheCommands(t *testing.T) {
	got := commandsAudit(JobOptions{PreCommand: "net use Z: nas hunter2"}, JobOptions{PreCommand: "mysqldump -pS3cret", PostCommand: "echo done"})
	if !strings.Contains(got, "commands changed") {
		t.Fatalf("no note: %q", got)
	}
	for _, secret := range []string{"hunter2", "S3cret", "mysqldump", "echo done"} {
		if strings.Contains(got, secret) {
			t.Errorf("audit text contains %q: %s", secret, got)
		}
	}
	if commandsAudit(JobOptions{PreCommand: "a"}, JobOptions{PreCommand: "a"}) != "" {
		t.Error("note without a change")
	}
}
