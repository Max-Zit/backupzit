package server

import (
	"context"
	"time"
)

// SetListLimits changes the limits of lists and report emails for a test.
func SetListLimits(list, attachments int) func() {
	a, b := maxListBytes, maxReportAttachments
	maxListBytes, maxReportAttachments = list, attachments
	return func() { maxListBytes, maxReportAttachments = a, b }
}

// ReportRetry is reportRetry.
func ReportRetry(n int) time.Duration { return reportRetry(n) }

// OrphanMessage is orphanMessage.
const OrphanMessage = orphanMessage

// SchedulerQueries are the queries of every scheduler pass and of the dashboard
// that look through the history of runs, by name.
func (s *Server) SchedulerQueries() map[string]func(ctx context.Context, now time.Time) error {
	l := languageByCode("en")
	return map[string]func(context.Context, time.Time) error{
		"due data checks": func(ctx context.Context, now time.Time) error {
			_, err := s.store.queueDueRepoChecks(ctx, now)
			return err
		},
		"due restore tests": func(ctx context.Context, now time.Time) error {
			_, err := s.store.queueDueRestoreTests(ctx, now)
			return err
		},
		"expired checks": func(ctx context.Context, now time.Time) error {
			_, err := s.store.expireRepoChecks(ctx, now)
			return err
		},
		"overdue checks":   func(ctx context.Context, now time.Time) error { s.overdueCheckAttention(ctx, l, now, nil); return nil },
		"cancelled checks": func(ctx context.Context, now time.Time) error { s.cancelledCheckAttention(ctx, l, now); return nil },
		"report retries":   func(ctx context.Context, now time.Time) error { s.reportAttention(ctx, l, now); return nil },
		"leftovers":        func(ctx context.Context, now time.Time) error { s.store.listLeftovers(ctx, now); return nil },
	}
}
