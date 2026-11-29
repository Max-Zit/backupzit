//go:build windows

package uilang

import "golang.org/x/sys/windows"

// System is the display language of Windows (PE), e.g. "de-DE", or ""
// when it cannot be read. In Windows PE it is the language the medium was
// built with (build-winpe.ps1 -Language, set by DISM /Set-AllIntl).
func System() string {
	l, err := windows.GetUserPreferredUILanguages(windows.MUI_LANGUAGE_NAME)
	if err != nil || len(l) == 0 {
		return ""
	}
	return l[0]
}
