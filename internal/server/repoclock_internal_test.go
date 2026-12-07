package server

import (
	"testing"
	"time"
)

// S29: the console judges a writing agent's repository locks by the clock
// offset of its last poll within the hour.
func TestClockOffset(t *testing.T) {
	var c clockTracker
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	c.seen(1, now.Add(-20*time.Minute).UnixMilli(), now)
	c.seen(2, now.Add(time.Minute).UnixMilli(), now.Add(-2*time.Hour)) // an old report
	if off, ok := c.offset(1, now.Add(30*time.Minute)); !ok || off != -20*time.Minute {
		t.Errorf("agent 1: %v %v", off, ok)
	}
	if _, ok := c.offset(2, now); ok {
		t.Error("a report older than an hour counts")
	}
	if _, ok := c.offset(3, now); ok {
		t.Error("an agent without a report counts")
	}
}
