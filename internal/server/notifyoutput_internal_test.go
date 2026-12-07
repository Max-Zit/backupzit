package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/max-zit/backupzit/internal/api"
)

// S22: the output of a failed command before or after the backup (which
// may print what the command holds, such as a password) is not sent in
// notifications: mail, Slack, Teams and webhooks get one note instead; the
// other errors stay.
func TestNotificationsLeaveOutCommandOutput(t *testing.T) {
	job := "db"
	r := Run{ID: 9, Kind: api.KindBackup, Status: api.StatusFailed, Hostname: "db1", JobName: &job,
		Message: "the command before the backup failed: exit code 1",
		Errors:  []string{"command before the backup: exit code 1", "command output: mysqldump -pS3cretPw: access denied", "command output: line 2 S3cretPw", "C:\\data: access denied"}}
	n := &Notifier{publicURL: func() string { return "https://backup.example" }}

	_, body := n.runMessage(languageByCode("en"), r)
	if strings.Contains(body, "S3cretPw") || !strings.Contains(body, "Errors (3):") || !strings.Contains(body, "  command output: see the run in the console\n") ||
		!strings.Contains(body, "command before the backup: exit code 1") || !strings.Contains(body, `C:\data: access denied`) {
		t.Errorf("mail:\n%s", body)
	}
	if _, body := n.runMessage(languageByCode("de"), r); strings.Contains(body, "S3cretPw") || !strings.Contains(body, "Ausgabe des Befehls: siehe den Lauf in der Konsole") {
		t.Errorf("German mail:\n%s", body)
	}

	var mu sync.Mutex
	var got []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		b, _ := io.ReadAll(req.Body)
		mu.Lock()
		got = append(got, string(b))
		mu.Unlock()
	}))
	defer ts.Close()
	for _, kind := range []string{"slack", "teams", "webhook"} {
		if err := n.sendChat(context.Background(), languageByCode("en"), ChatChannel{Name: kind, Kind: kind, URL: ts.URL}, r); err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 3 {
		t.Fatalf("%d messages", len(got))
	}
	for i, b := range got {
		if strings.Contains(b, "S3cretPw") {
			t.Errorf("message %d holds the command output: %s", i, b)
		}
	}
	if !strings.Contains(got[2], `"command output: see the run in the console"`) || !strings.Contains(got[2], `access denied"`) {
		t.Errorf("webhook: %s", got[2])
	}

	// The run itself keeps the output (the run page shows it to those who
	// may see the commands).
	if len(r.Errors) != 4 {
		t.Errorf("the run's errors changed: %q", r.Errors)
	}
}
