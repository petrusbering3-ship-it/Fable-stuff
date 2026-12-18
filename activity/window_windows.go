//go:build windows

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
	"unsafe"
)

// openWindow shows the dashboard as its own app window (Edge or Chrome in app
// mode, with a private profile so the window is its own process). It returns
// true after that window closes, or false at once if it had to hand the page
// to an already-running browser.
func openWindow(url string) bool {
	var candidates []string
	for _, env := range []string{"ProgramFiles(x86)", "ProgramFiles", "LocalAppData"} {
		base := os.Getenv(env)
		if base == "" {
			continue
		}
		candidates = append(candidates,
			filepath.Join(base, "Microsoft", "Edge", "Application", "msedge.exe"),
			filepath.Join(base, "Google", "Chrome", "Application", "chrome.exe"))
	}
	profile := filepath.Join(os.Getenv("LocalAppData"), appName, "window")
	for _, b := range candidates {
		if !fileExists(b) {
			continue
		}
		cmd := exec.Command(b,
			"--app="+url,
			"--user-data-dir="+profile,
			"--window-size=1440,960",
			"--no-first-run", "--no-default-browser-check",
			"--disable-features=Translate")
		if cmd.Start() != nil {
			continue
		}
		start := time.Now()
		cmd.Wait()
		return time.Since(start) > 5*time.Second
	}
	exec.Command("rundll32", "url.dll,FileProtocolHandler", url).Start()
	return false
}

func fatal(msg string) {
	user32 := syscall.NewLazyDLL("user32.dll")
	t, _ := syscall.UTF16PtrFromString("Claude Activity")
	m, _ := syscall.UTF16PtrFromString(msg)
	user32.NewProc("MessageBoxW").Call(0, uintptr(unsafe.Pointer(m)), uintptr(unsafe.Pointer(t)), 0x10)
	os.Exit(1)
}
