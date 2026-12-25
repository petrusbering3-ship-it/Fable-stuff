package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

func dataFolder() string {
	if d, err := windows.KnownFolderPath(windows.FOLDERID_LocalAppData, 0); err == nil {
		return filepath.Join(d, "LegoSetPrinter")
	}
	d, _ := os.UserCacheDir()
	return filepath.Join(d, "LegoSetPrinter")
}

// outputFolder is Documents\LEGO Set Printer. Windows can block apps from writing to
// Documents ("controlled folder access"); then the user's home folder is used.
func outputFolder() string {
	home, _ := os.UserHomeDir()
	docs, err := windows.KnownFolderPath(windows.FOLDERID_Documents, 0)
	if err != nil {
		docs = filepath.Join(home, "Documents")
	}
	dir := filepath.Join(docs, "LEGO Set Printer")
	if os.MkdirAll(dir, 0o755) == nil {
		if f, err := os.CreateTemp(dir, "check"); err == nil {
			f.Close()
			os.Remove(f.Name())
			return dir
		}
	}
	return filepath.Join(home, "LEGO Set Printer")
}

func exists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

func regString(root registry.Key, path, name string) string {
	k, err := registry.OpenKey(root, path, registry.QUERY_VALUE)
	if err != nil {
		return ""
	}
	defer k.Close()
	s, _, _ := k.GetStringValue(name)
	return s
}

// openWindow shows the app in its own window. Microsoft Edge is part of Windows 10 and 11;
// Chrome works too. Otherwise the normal browser is used.
func openWindow(url string) error {
	var tries []string
	for _, exe := range []string{"msedge.exe", "chrome.exe"} {
		for _, root := range []registry.Key{registry.CURRENT_USER, registry.LOCAL_MACHINE} {
			tries = append(tries, regString(root, `SOFTWARE\Microsoft\Windows\CurrentVersion\App Paths\`+exe, ""))
		}
		for _, env := range []string{"ProgramFiles(x86)", "ProgramFiles", "LocalAppData"} {
			sub := `Microsoft\Edge\Application`
			if exe == "chrome.exe" {
				sub = `Google\Chrome\Application`
			}
			tries = append(tries, filepath.Join(os.Getenv(env), sub, exe))
		}
	}
	for _, t := range tries {
		t = strings.Trim(t, `"`)
		if t != "" && exists(t) && startProgram(t, "--app="+url, "--window-size=1120,860") == nil {
			return nil
		}
	}
	return shellOpen(url)
}

func shellOpen(what string) error {
	verb, _ := syscall.UTF16PtrFromString("open")
	p, err := syscall.UTF16PtrFromString(what)
	if err != nil {
		return err
	}
	if err := windows.ShellExecute(0, verb, p, nil, nil, windows.SW_SHOWNORMAL); err != nil {
		return errors.New("Windows could not open " + what)
	}
	return nil
}

func openFolder(dir string) error { return shellOpen(dir) }

func startProgram(exe string, args ...string) error {
	c := exec.Command(exe, args...)
	if err := c.Start(); err != nil {
		return err
	}
	return c.Process.Release()
}

// findBambu looks for Bambu Studio in the usual places and in Windows' list of programs.
func findBambu() string {
	const exe = "bambu-studio.exe"
	var tries []string
	for _, env := range []string{"ProgramFiles", "ProgramW6432", "ProgramFiles(x86)", "LocalAppData"} {
		if d := os.Getenv(env); d != "" {
			tries = append(tries, filepath.Join(d, "Bambu Studio", exe), filepath.Join(d, "Programs", "Bambu Studio", exe))
		}
	}
	for _, t := range tries {
		if exists(t) {
			return t
		}
	}
	const list = `SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall`
	for _, root := range []registry.Key{registry.LOCAL_MACHINE, registry.CURRENT_USER} {
		for _, view := range []uint32{registry.WOW64_64KEY, registry.WOW64_32KEY} {
			k, err := registry.OpenKey(root, list, registry.ENUMERATE_SUB_KEYS|view)
			if err != nil {
				continue
			}
			names, _ := k.ReadSubKeyNames(-1)
			for _, n := range names {
				s, err := registry.OpenKey(k, n, registry.QUERY_VALUE|view)
				if err != nil {
					continue
				}
				title, _, _ := s.GetStringValue("DisplayName")
				if strings.HasPrefix(title, "Bambu Studio") {
					loc, _, _ := s.GetStringValue("InstallLocation")
					icon, _, _ := s.GetStringValue("DisplayIcon")
					un, _, _ := s.GetStringValue("UninstallString")
					for _, p := range []string{filepath.Join(strings.Trim(loc, `"`), exe),
						strings.Trim(strings.SplitN(icon, ",", 2)[0], `"`), filepath.Join(filepath.Dir(strings.Trim(un, `"`)), exe)} {
						if strings.EqualFold(filepath.Base(p), exe) && exists(p) {
							s.Close()
							k.Close()
							return p
						}
					}
				}
				s.Close()
			}
			k.Close()
		}
	}
	return ""
}

func showError(text string) {
	t, _ := syscall.UTF16PtrFromString(text)
	c, _ := syscall.UTF16PtrFromString("LEGO Set Printer")
	windows.MessageBox(0, t, c, windows.MB_OK|windows.MB_ICONERROR)
}
