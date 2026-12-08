// Package trayhide keeps whether the Windows tray icon of the agent is
// hidden (#146). The value lives in the machine's registry, where the agent
// service (from the console's setting), the installer (MSI property
// HIDETRAY) and the tray app of every user read or write it. Other systems
// have no such setting: Supported is false there.
package trayhide

// Key and Value name the registry value under HKEY_LOCAL_MACHINE: a DWORD,
// 1 hidden, 0 shown; missing means shown.
const (
	Key   = `SOFTWARE\BackupZit\Agent`
	Value = "HideTray"
)
