package main

import (
	"encoding/xml"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// X4: in the MSI every enroll action that may replace an enrollment
// (--force, or --if-not-enrolled, where a code for another console wins)
// runs only outside maintenance mode ("NOT Installed": first installation or
// upgrade); in maintenance mode (repair, reinstall of the same version) only
// "enroll --keep-enrolled" runs, and only for an agent the installer does
// not see as enrolled.
func TestMSIEnrollOnlyOutsideRepair(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "packaging", "windows", "agent.wxs"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Actions []struct {
			ID  string `xml:"Id,attr"`
			Cmd string `xml:"ExeCommand,attr"`
			Imp string `xml:"Impersonate,attr"`
		} `xml:"Package>CustomAction"`
		Seq []struct {
			Action    string `xml:"Action,attr"`
			Condition string `xml:"Condition,attr"`
		} `xml:"Package>InstallExecuteSequence>Custom"`
	}
	if err := xml.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	cond := map[string]string{}
	for _, c := range doc.Seq {
		cond[c.Action] = c.Condition
	}
	enrolls, repairs := 0, 0
	for _, a := range doc.Actions {
		if !strings.HasPrefix(a.Cmd, "enroll ") {
			continue
		}
		enrolls++
		c, ok := cond[a.ID]
		if !ok {
			t.Errorf("%s is not scheduled", a.ID)
			continue
		}
		if !strings.Contains(c, "NOT REMOVE~=\"ALL\"") {
			t.Errorf("%s runs on uninstall: %s", a.ID, c)
		}
		switch {
		case strings.Contains(a.Cmd, "--keep-enrolled"):
			repairs++
			// A standard user can start a repair: the action has only the
			// rights of whoever started it (0.80 S8).
			if a.Imp != "yes" {
				t.Errorf("repair action %s runs as SYSTEM", a.ID)
			}
			if strings.Contains(a.Cmd, "--force") || strings.Contains(c, "NOT Installed") || !strings.Contains(c, "Installed") || !strings.Contains(c, "NOT ALREADYENROLLED") {
				t.Errorf("repair action %s: %q when %s", a.ID, a.Cmd, c)
			}
		default:
			if !strings.Contains(c, "NOT Installed") {
				t.Errorf("%s (%s) also runs on a repair: %s", a.ID, a.Cmd, c)
			}
		}
	}
	if enrolls < 4 || repairs != 2 {
		t.Errorf("%d enroll actions, %d repair actions", enrolls, repairs)
	}
}
