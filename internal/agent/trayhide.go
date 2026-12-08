package agent

import "github.com/max-zit/backupzit/internal/trayhide"

// trayStore is where the Windows tray icon setting lives (#146).
type trayStore interface {
	Supported() bool
	Hidden() bool
	Set(hidden bool) error
}

// systemTray is the machine's own setting (the registry on Windows).
type systemTray struct{}

func (systemTray) Supported() bool       { return trayhide.Supported }
func (systemTray) Hidden() bool          { return trayhide.Hidden() }
func (systemTray) Set(hidden bool) error { return trayhide.Set(hidden) }

func (a *Agent) trayStore() trayStore {
	if a.tray != nil {
		return a.tray
	}
	return systemTray{}
}

// trayReport is the tray icon state for the console (nil where there is
// no tray setting).
func (a *Agent) trayReport() *bool {
	t := a.trayStore()
	if !t.Supported() {
		return nil
	}
	h := t.Hidden()
	return &h
}

// applyHideTray follows the console's choice for the tray icon: the
// registry value the tray apps read (a running one closes within a minute,
// a hidden one does not start) and the agent's configuration. nil (no
// choice in the console, or a console before 0.72) keeps what the
// installation set.
func (a *Agent) applyHideTray(want *bool) {
	t := a.trayStore()
	if want == nil || !t.Supported() {
		return
	}
	if t.Hidden() != *want {
		if err := t.Set(*want); err != nil {
			a.log.Warn("change the tray icon setting", "err", err)
			return
		}
		if *want {
			a.log.Info("tray icon hidden as set in the console")
		} else {
			a.log.Info("tray icon shown as set in the console")
			if _, ok := t.(systemTray); ok {
				StartTrayInSessions(a.log) // in the open sessions now, not at the next sign-in
			}
		}
	}
	a.saveHideTray(*want)
}

// saveHideTray records the console's choice in the configuration file when
// it changed. The file is read again first, so a change made meanwhile
// (set-server) is kept.
func (a *Agent) saveHideTray(want bool) {
	cur := a.client.cfg.HideTray
	if a.ConfigPath == "" || (cur != nil && *cur == want) {
		return
	}
	c, err := LoadConfig(a.ConfigPath)
	if err == nil {
		c.HideTray = &want
		err = c.Save(a.ConfigPath)
	}
	if err != nil {
		a.log.Warn("save the tray icon setting in the configuration", "err", err)
		return
	}
	a.client.cfg.HideTray = &want
}
