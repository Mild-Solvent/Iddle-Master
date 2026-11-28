//go:build windows

package main

import "syscall"

// hideConsole lets go of the console window when Ropewalk was double-clicked,
// so only the app window stays on screen. Started from a terminal, the
// terminal simply stays as it was.
func hideConsole() {
	syscall.NewLazyDLL("kernel32.dll").NewProc("FreeConsole").Call()
}
