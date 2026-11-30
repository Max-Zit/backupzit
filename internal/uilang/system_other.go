//go:build !windows

package uilang

// System is the display language; outside Windows the recovery
// environment follows BACKUPZIT_LANG or --lang only, so it is "" here
// (English).
func System() string { return "" }
