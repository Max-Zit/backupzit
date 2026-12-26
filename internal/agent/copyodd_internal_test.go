package agent

import (
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/repo"
)

// A copy names the backups it copied that the console's records do not
// confirm, and only those copied now.
func TestOddCopies(t *testing.T) {
	now := time.Now()
	snap := func(id byte, age time.Duration) *repo.Snapshot {
		return &repo.Snapshot{ID: repo.ID{id}, Time: now.Add(-age)}
	}
	good, moved, unknown, fresh, old := snap(1, 50*time.Hour), snap(2, 500*time.Hour), snap(3, 60*time.Hour), snap(4, time.Minute), snap(5, 500*time.Hour)
	at := func(sn *repo.Snapshot, d time.Duration) repo.Origin {
		return repo.Origin{ID: sn.ID.String(), From: sn.Time.Add(d).Unix(), To: sn.Time.Add(d + time.Minute).Unix()}
	}
	o := repo.NewOrigins([]repo.Origin{at(good, 0), at(moved, 400*time.Hour), at(old, 400*time.Hour)})
	sns := []*repo.Snapshot{good, moved, unknown, fresh, old}
	var copied []*repo.Snapshot
	for _, sn := range sns[:4] {
		copied = append(copied, &repo.Snapshot{Tags: []string{"job:9", repo.CopyOfTag + sn.ID.String()}})
	}
	note := oddCopies(sns, copied, o, false, now)
	for sn, want := range map[*repo.Snapshot]bool{good: false, moved: true, unknown: true, fresh: false, old: false} {
		if strings.Contains(note, sn.ID.Short()) != want {
			t.Errorf("%s named: %v, want %v: %s", sn.ID.Short(), !want, want, note)
		}
	}
	if note := oddCopies(sns, copied, o, true, now); strings.Contains(note, unknown.ID.Short()) || !strings.Contains(note, moved.ID.Short()) {
		t.Errorf("with incomplete records: %s", note)
	}
	if note := oddCopies(sns, copied, nil, false, now); note != "" {
		t.Errorf("without records: %s", note)
	}
}
