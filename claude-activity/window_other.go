//go:build !windows

package main

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
)

// openWindow opens the dashboard in the default browser (dev use on
// macOS/Linux; the shipped build is the Windows exe). It never owns the
// window, so the heartbeat decides when to exit.
func openWindow(url string) bool {
	fmt.Println("Claude Activity dashboard:", url)
	opener := "xdg-open"
	if runtime.GOOS == "darwin" {
		opener = "open"
	}
	exec.Command(opener, url).Start()
	return false
}

func fatal(msg string) {
	fmt.Fprintln(os.Stderr, msg)
	os.Exit(1)
}
