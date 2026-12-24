package gws

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

// What the backup writes, the restore reads: the names of messages, the
// folders of an account and the calendar files.
func TestBackupThenRestore(t *testing.T) {
	src := anaDomain()
	at := func(s string) obj { return obj{"dateTime": s, "timeZone": "Europe/Belgrade"} }
	ana := src.accounts["ana@x.com"]
	ana.calendars = []obj{{"id": "c1", "summary": "Ana", "accessRole": "owner", "defaultReminders": []obj{{"method": "popup", "minutes": 10}}}}
	ana.events = map[string][]obj{"c1": {
		{"id": "e1", "iCalUID": "u1@google.com", "status": "confirmed", "updated": "2026-01-01T00:00:00Z", "summary": "Weekly", "start": at("2026-03-02T09:00:00+01:00"), "end": at("2026-03-02T10:00:00+01:00"),
			"recurrence": []string{"RRULE:FREQ=WEEKLY;BYDAY=MO"}, "reminders": obj{"useDefault": true}, "attendees": []obj{{"email": "bo@x.com", "responseStatus": "accepted"}}},
		{"id": "e1_1", "status": "cancelled", "recurringEventId": "e1", "originalStartTime": at("2026-04-06T09:00:00+02:00"), "updated": "2026-01-02T00:00:00Z"},
		{"id": "e1_2", "iCalUID": "u1@google.com", "status": "confirmed", "recurringEventId": "e1", "originalStartTime": at("2026-04-13T09:00:00+02:00"), "updated": "2026-01-03T00:00:00Z",
			"summary": "Weekly moved", "start": at("2026-04-13T11:00:00+02:00"), "end": at("2026-04-13T12:00:00+02:00")},
		{"id": "e2", "status": "confirmed", "updated": "2026-01-01T00:00:00Z", "summary": "Holiday", "start": obj{"date": "2026-05-01"}, "end": obj{"date": "2026-05-02"}},
	}}
	src.drives = []fakeDrive{{id: "sd1", name: "Team", members: []obj{{"type": "user", "role": "organizer", "emailAddress": "ana@x.com"}},
		readers: []string{"ana@x.com"}, files: []obj{file("t1", "team.txt", "text/plain", "sd1", "size", "4")}}}
	ana.content["t1"] = "team"
	r, c := setup(t, src)
	res, err := Backup(context.Background(), r, c, Options{Admin: "ana@x.com", Gmail: true, Drive: true, Calendar: true, SharedDrives: true, SpamTrash: true, Users: []string{"ana@x.com"}})
	if err != nil {
		t.Fatal(err)
	}

	dst := newRstGoogle(t)
	out, err := Restore(context.Background(), r, res.Snapshot, rstClient(t), RestoreOptions{
		Paths:       []string{"ana@x.com/Gmail", "ana@x.com/Drive", "ana@x.com/Calendar", "Shared drives/Team"},
		Destination: "bo@x.com", Now: rstTestTime})
	rstClean(t, out, err)

	subjects := map[string][]string{}
	for _, m := range dst.mails {
		if m.user != "bo@x.com" {
			t.Errorf("a message went to %s", m.user)
		}
		subjects[m.raw] = m.labels
	}
	// Six messages, one of them a chat; the one in the trash is there once.
	if len(dst.mails) != 5 || len(subjects) != 5 {
		t.Errorf("%d messages, %d different", len(dst.mails), len(subjects))
	}
	two := subjects["From: a\r\n\r\nSubject: body"] // Inbox, Work and Work/2026
	if len(two) != 4 || !slices.ContainsFunc(two, func(l string) bool { return strings.HasSuffix(l, "/Work/2026") }) {
		t.Errorf("labels of a message with three labels: %q", two)
	}
	got := map[string]string{}
	for p, f := range dst.paths() {
		if f.MimeType != folderType {
			got[p[strings.LastIndex(p, "/")+1:]] = string(f.data)
		}
	}
	for name, content := range map[string]string{"a.txt": "hello", "Plan.docx": "docx", "lost.bin": "lost", "team.txt": "team"} {
		if got[name] != content {
			t.Errorf("%s: %q in %v", name, got[name], got)
		}
	}
	n := 0
	for _, evs := range dst.events {
		for _, ev := range evs {
			n++
			b, _ := json.Marshal(ev)
			switch ev["summary"] {
			case "Weekly":
				for _, s := range []string{`"dateTime":"2026-03-02T09:00:00","timeZone":"Europe/Belgrade"`, "RRULE:FREQ=WEEKLY;BYDAY=MO", "20260406T090000", "20260413T090000", `"minutes":10`, "bo@x.com"} {
					if !strings.Contains(string(b), s) {
						t.Errorf("the series lost %s: %s", s, b)
					}
				}
			case "Weekly moved":
				if !strings.Contains(string(b), `"dateTime":"2026-04-13T11:00:00","timeZone":"Europe/Belgrade"`) {
					t.Errorf("moved occurrence: %s", b)
				}
			case "Holiday":
				if !strings.Contains(string(b), `"date":"2026-05-01"`) {
					t.Errorf("all-day: %s", b)
				}
			default:
				t.Errorf("unknown event %s", b)
			}
		}
	}
	if n != 3 {
		t.Errorf("%d events", n)
	}
}
