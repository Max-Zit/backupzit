package main

import (
	"errors"
	"fmt"

	"github.com/max-zit/backupzit/internal/trayhide"
)

// cmdTrayIcon hides or shows the tray icon on this Windows computer (#146).
// The installer runs it for HIDETRAY=1 or HIDETRAY=0; a choice made in the
// console wins at the agent's next poll.
func cmdTrayIcon(args []string) error {
	if len(args) != 1 || (args[0] != "hide" && args[0] != "show") {
		return errors.New("usage: backupzit-agent tray-icon hide|show")
	}
	hidden := args[0] == "hide"
	if err := trayhide.Set(hidden); err != nil {
		return fmt.Errorf("tray icon: %w", err)
	}
	if hidden {
		fmt.Println("tray icon hidden; a running one closes within a minute")
	} else {
		fmt.Println("tray icon shown from the next sign-in or agent start")
	}
	return nil
}
