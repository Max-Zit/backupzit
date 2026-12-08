package agent

import (
	"errors"
	"log/slog"
	"path/filepath"
	"testing"
)

type fakeTray struct {
	supported, hidden bool
	sets              int
	err               error
}

func (f *fakeTray) Supported() bool { return f.supported }
func (f *fakeTray) Hidden() bool    { return f.hidden }
func (f *fakeTray) Set(h bool) error {
	if f.err != nil {
		return f.err
	}
	f.sets++
	f.hidden = h
	return nil
}

// The console's choice for the tray icon (#146) goes to the setting the
// tray apps read and to the agent's configuration, once; no choice keeps
// what the installation set; systems without a tray setting report and
// change nothing.
func TestApplyHideTray(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.json")
	cfg := &Config{ServerURL: "https://console:8443", AgentUUID: "u", Secret: "s"}
	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}
	tr := &fakeTray{supported: true, hidden: true} // HIDETRAY=1 at install
	a := &Agent{log: slog.New(slog.DiscardHandler), client: &Client{cfg: cfg}, ConfigPath: path, tray: tr}

	if r := a.trayReport(); r == nil || !*r {
		t.Fatalf("report %v, want hidden", r)
	}
	a.applyHideTray(nil) // no choice in the console
	if !tr.hidden || tr.sets != 0 {
		t.Fatalf("no choice changed the setting: %+v", tr)
	}
	if c, _ := LoadConfig(path); c.HideTray != nil {
		t.Fatal("no choice written to the configuration")
	}

	show := false
	a.applyHideTray(&show)
	if tr.hidden || tr.sets != 1 {
		t.Fatalf("show: %+v", tr)
	}
	c, err := LoadConfig(path)
	if err != nil || c.HideTray == nil || *c.HideTray || c.ServerURL != cfg.ServerURL || c.Secret != "s" {
		t.Fatalf("configuration after show: %+v %v", c, err)
	}
	// The same choice again changes nothing.
	a.applyHideTray(&show)
	if tr.sets != 1 {
		t.Fatalf("set again: %+v", tr)
	}
	// Someone set the value back (an installation with HIDETRAY=1): the
	// console's choice wins at the next poll.
	tr.hidden = true
	a.applyHideTray(&show)
	if tr.hidden || tr.sets != 2 {
		t.Fatalf("not set back: %+v", tr)
	}
	// A failed change is not recorded as done.
	hide := true
	tr.err = errors.New("access denied")
	a.applyHideTray(&hide)
	if c, _ := LoadConfig(path); c.HideTray == nil || *c.HideTray {
		t.Fatal("a failed change recorded in the configuration")
	}

	// No tray setting on this system (Linux, macOS).
	none := &fakeTray{}
	b := &Agent{log: slog.New(slog.DiscardHandler), client: &Client{cfg: &Config{}}, ConfigPath: path, tray: none}
	if b.trayReport() != nil {
		t.Error("reported on a system without the setting")
	}
	b.applyHideTray(&hide)
	if none.sets != 0 {
		t.Error("changed on a system without the setting")
	}
}
