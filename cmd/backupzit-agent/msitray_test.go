package main

import (
	"encoding/xml"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// #146: HIDETRAY=1 / HIDETRAY=0 run "tray-icon hide|show" on installs,
// upgrades and repairs that carry the property, never on uninstall; no
// component owns the registry value, so an upgrade or a repair without the
// property keeps it.
func TestMSIHideTray(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "packaging", "windows", "agent.wxs"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Props []struct {
			ID     string `xml:"Id,attr"`
			Secure string `xml:"Secure,attr"`
		} `xml:"Package>Property"`
		Actions []struct {
			ID  string `xml:"Id,attr"`
			Cmd string `xml:"ExeCommand,attr"`
		} `xml:"Package>CustomAction"`
		Seq []struct {
			Action    string `xml:"Action,attr"`
			Before    string `xml:"Before,attr"`
			Condition string `xml:"Condition,attr"`
		} `xml:"Package>InstallExecuteSequence>Custom"`
	}
	if err := xml.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	secure := false
	for _, p := range doc.Props {
		if p.ID == "HIDETRAY" && p.Secure == "yes" {
			secure = true
		}
	}
	if !secure {
		t.Error("HIDETRAY is not a secure property (it would not reach the deferred action)")
	}
	want := map[string]string{"tray-icon hide": `HIDETRAY="1"`, "tray-icon show": `HIDETRAY="0"`}
	for _, a := range doc.Actions {
		prop, ok := want[a.Cmd]
		if !ok {
			continue
		}
		delete(want, a.Cmd)
		found := false
		for _, c := range doc.Seq {
			if c.Action != a.ID {
				continue
			}
			found = true
			if !strings.Contains(c.Condition, prop) || !strings.Contains(c.Condition, `NOT REMOVE~="ALL"`) || c.Before != "StartServices" {
				t.Errorf("%s scheduled before %s when %s", a.ID, c.Before, c.Condition)
			}
		}
		if !found {
			t.Errorf("%s is not scheduled", a.ID)
		}
	}
	if len(want) > 0 {
		t.Errorf("missing actions: %v", want)
	}
	if strings.Contains(string(b), `Name="HideTray"`) {
		t.Error("a component owns the HideTray value: upgrades would remove it")
	}
}
