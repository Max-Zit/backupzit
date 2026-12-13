package agent

// UseUserSocket: user mode is for Linux only.
func UseUserSocket() (string, func()) { return "", func() {} }
