//go:build !windows

package agent

func driveMissing(error) bool { return false }
