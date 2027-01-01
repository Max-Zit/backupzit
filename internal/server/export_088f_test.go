package server

import "time"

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
