//go:build !windows

package main

// Outside Windows only the portable monitors run (shell history, config
// files). This keeps the dashboard testable on other systems; the real
// product is the Windows exe.

import (
	"errors"
	"path/filepath"
)

func singleInstance() (func(), bool) { return func() {}, true }

func isElevated() bool { return false }

func platformStart(a *agent) {}

func platformRun(a *agent) { <-a.quitCh }

func showDashboard(url string) { openWindow(url) }

func (a *agent) openDashboard() { openWindow(a.url) }

func elevate() error { return errors.New("only on Windows") }

func setStartup(a *agent, on bool) error { return errors.New("only on Windows") }

func startupState() (bool, string) { return false, "" }

func defaultFolders() []string {
	h := homeDir()
	return []string{filepath.Join(h, "Desktop"), filepath.Join(h, "Documents"), filepath.Join(h, "Downloads")}
}

func historySources() []histSource {
	h := homeDir()
	return []histSource{
		{filepath.Join(h, ".bash_history"), "Bash", "bash"},
		{filepath.Join(h, ".zsh_history"), "Zsh", "zsh"},
		{filepath.Join(h, ".local", "share", "powershell", "PSReadLine", "ConsoleHost_history.txt"), "PowerShell", "ps"},
	}
}

func configCandidates() []cfgCandidate {
	h := homeDir()
	return append(homeConfigCandidates(), []cfgCandidate{
		{filepath.Join(h, ".config", "Code", "User", "settings.json"), "VS Code settings", ""},
		{filepath.Join(h, ".config", "Code", "User", "keybindings.json"), "VS Code keybindings", ""},
		{"/etc/hosts", "hosts file", "the hosts file decides which server a website name goes to"},
	}...)
}
