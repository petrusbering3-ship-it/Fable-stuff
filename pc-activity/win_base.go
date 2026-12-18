//go:build windows

package main

import (
	"errors"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

var (
	modUser32   = windows.NewLazySystemDLL("user32.dll")
	modKernel32 = windows.NewLazySystemDLL("kernel32.dll")
	modShell32  = windows.NewLazySystemDLL("shell32.dll")
	modIphlpapi = windows.NewLazySystemDLL("iphlpapi.dll")
	modWevtapi  = windows.NewLazySystemDLL("wevtapi.dll")
	modWlanapi  = windows.NewLazySystemDLL("wlanapi.dll")
	modWtsapi32 = windows.NewLazySystemDLL("wtsapi32.dll")
)

// hidden runs a console tool without flashing a window.
func hidden(name string, args ...string) *exec.Cmd {
	cmd := exec.Command(name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000} // CREATE_NO_WINDOW
	return cmd
}

// osPtr points into memory Windows owns (a message's lParam, a buffer an API
// returned), offset by off bytes.
func osPtr(base uintptr, off uintptr) unsafe.Pointer {
	return unsafe.Add(*(*unsafe.Pointer)(unsafe.Pointer(&base)), off)
}

func utf16At(p unsafe.Pointer, maxChars int) string {
	if p == nil {
		return ""
	}
	s := unsafe.Slice((*uint16)(p), maxChars)
	return windows.UTF16ToString(s)
}

// ---------------------------------------------------------------- single instance

func singleInstance() (func(), bool) {
	name, _ := windows.UTF16PtrFromString(`Local\PCActivityAgent`)
	h, err := windows.CreateMutex(nil, false, name)
	if errors.Is(err, windows.ERROR_ALREADY_EXISTS) || errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		if h != 0 {
			windows.CloseHandle(h)
		}
		return nil, false
	}
	if err != nil {
		return func() {}, true // can't tell; run anyway
	}
	return func() { windows.CloseHandle(h) }, true
}

func isElevated() bool { return windows.GetCurrentProcessToken().IsElevated() }

// elevate restarts the agent as administrator. Windows shows its usual prompt.
func elevate() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	verb, _ := windows.UTF16PtrFromString("runas")
	file, _ := windows.UTF16PtrFromString(exe)
	args, _ := windows.UTF16PtrFromString("--background --takeover")
	dir, _ := windows.UTF16PtrFromString(filepath.Dir(exe))
	err = windows.ShellExecute(0, verb, file, args, dir, windows.SW_HIDE)
	if errors.Is(err, windows.ERROR_CANCELLED) {
		return errors.New("You said no to the administrator prompt, so nothing changed.")
	}
	return err
}

// ---------------------------------------------------------------- window

func showDashboard(url string) { openWindow(url) }

func (a *agent) openDashboard() {
	if a.elevated {
		// A browser started from an administrator process would run as
		// administrator too. Let Explorer start a normal copy of this exe
		// instead; it finds this agent and opens the window itself.
		if exe, err := os.Executable(); err == nil {
			if exec.Command(filepath.Join(os.Getenv("SystemRoot"), "explorer.exe"), exe).Start() == nil {
				return
			}
		}
	}
	openWindow(a.url)
}

// ---------------------------------------------------------------- start with Windows

const runKey = `Software\Microsoft\Windows\CurrentVersion\Run`

func startCommand() string {
	exe, _ := os.Executable()
	return `"` + exe + `" --background`
}

var taskCache struct {
	sync.Mutex
	at     time.Time
	exists bool
}

func startupTaskExists() bool {
	taskCache.Lock()
	defer taskCache.Unlock()
	if time.Since(taskCache.at) < 30*time.Second {
		return taskCache.exists
	}
	taskCache.exists = hidden("schtasks", "/Query", "/TN", appName).Run() == nil
	taskCache.at = time.Now()
	return taskCache.exists
}

func startupState() (bool, string) {
	if k, err := registry.OpenKey(registry.CURRENT_USER, runKey, registry.QUERY_VALUE); err == nil {
		_, _, err := k.GetStringValue(appName)
		k.Close()
		if err == nil {
			return true, "run"
		}
	}
	if startupTaskExists() {
		return true, "task"
	}
	return false, ""
}

func setStartup(a *agent, on bool) error {
	defer func() { taskCache.Lock(); taskCache.at = time.Time{}; taskCache.Unlock() }()
	k, _, err := registry.CreateKey(registry.CURRENT_USER, runKey, registry.SET_VALUE|registry.QUERY_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	if !on {
		k.DeleteValue(appName)
		if startupTaskExists() {
			if out, err := hidden("schtasks", "/Delete", "/F", "/TN", appName).CombinedOutput(); err != nil {
				return errors.New("The startup task was made as administrator, so it can only be removed as administrator: click \"Run as admin\" first, or delete the \"" + appName + "\" task in Task Scheduler. (" + strings.TrimSpace(string(out)) + ")")
			}
		}
		return nil
	}
	if a.elevated {
		// As administrator: a logon task with the highest rights, so the
		// admin-only monitors keep working after a restart.
		u, _ := user.Current()
		args := []string{"/Create", "/F", "/TN", appName, "/SC", "ONLOGON", "/RL", "HIGHEST", "/TR", startCommand()}
		if u != nil {
			args = append(args, "/RU", u.Username, "/IT")
		}
		if out, err := hidden("schtasks", args...).CombinedOutput(); err != nil {
			return errors.New("Could not create the startup task: " + strings.TrimSpace(string(out)))
		}
		k.DeleteValue(appName)
		return nil
	}
	return k.SetStringValue(appName, startCommand())
}

// keepStartupPath updates the startup entry if the exe was moved.
func keepStartupPath() {
	k, err := registry.OpenKey(registry.CURRENT_USER, runKey, registry.QUERY_VALUE|registry.SET_VALUE)
	if err != nil {
		return
	}
	defer k.Close()
	if v, _, err := k.GetStringValue(appName); err == nil && !strings.EqualFold(v, startCommand()) {
		k.SetStringValue(appName, startCommand())
	}
}

// ---------------------------------------------------------------- folders & paths

const downloadsGUID = "{374DE290-123F-4565-9164-39C4925E467B}"

// shellFolder reads a user folder's real location (it may be moved, e.g. to OneDrive).
func shellFolder(name, fallback string) string {
	k, err := registry.OpenKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Explorer\User Shell Folders`, registry.QUERY_VALUE)
	if err == nil {
		defer k.Close()
		if v, _, err := k.GetStringValue(name); err == nil && v != "" {
			if x, err := registry.ExpandString(v); err == nil {
				return x
			}
			return v
		}
	}
	return filepath.Join(homeDir(), fallback)
}

func defaultFolders() []string {
	return []string{shellFolder("Desktop", "Desktop"), shellFolder("Personal", "Documents"), downloadsFolder()}
}

func downloadsFolder() string { return shellFolder(downloadsGUID, "Downloads") }

func documentsFolder() string { return shellFolder("Personal", "Documents") }

func historySources() []histSource {
	var out []histSource
	ps := filepath.Join(os.Getenv("APPDATA"), "Microsoft", "Windows", "PowerShell", "PSReadLine")
	files, _ := filepath.Glob(filepath.Join(ps, "*_history.txt"))
	for _, f := range files {
		host := strings.TrimSuffix(filepath.Base(f), "_history.txt")
		label := "PowerShell"
		switch {
		case strings.EqualFold(host, "ConsoleHost"):
		case strings.Contains(strings.ToLower(host), "visual studio code"):
			label = "PowerShell (VS Code)"
		default:
			label = "PowerShell (" + host + ")"
		}
		out = append(out, histSource{f, label, "ps"})
	}
	out = append(out, histSource{filepath.Join(homeDir(), ".bash_history"), "Git Bash", "bash"})
	// WSL: only while it is running, so we never start it just by looking.
	if procRunning("vmmemwsl", "vmmem", "wslhost.exe") {
		for _, d := range wslDistros() {
			root := `\\wsl.localhost\` + d
			homes, _ := os.ReadDir(root + `\home`)
			dirs := []string{root + `\root`}
			for _, h := range homes {
				if h.IsDir() {
					dirs = append(dirs, root+`\home\`+h.Name())
				}
			}
			for _, dir := range dirs {
				out = append(out,
					histSource{dir + `\.bash_history`, "WSL " + d, "bash"},
					histSource{dir + `\.zsh_history`, "WSL " + d, "zsh"})
			}
		}
	}
	return out
}

// wslDistros returns the default WSL distribution (the one a plain "wsl" opens).
func wslDistros() []string {
	k, err := registry.OpenKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Lxss`, registry.READ)
	if err != nil {
		return nil
	}
	defer k.Close()
	def, _, err := k.GetStringValue("DefaultDistribution")
	if err != nil {
		return nil
	}
	sk, err := registry.OpenKey(k, def, registry.QUERY_VALUE)
	if err != nil {
		return nil
	}
	defer sk.Close()
	if name, _, err := sk.GetStringValue("DistributionName"); err == nil && name != "" {
		return []string{name}
	}
	return nil
}

func configCandidates() []cfgCandidate {
	app := os.Getenv("APPDATA")
	local := os.Getenv("LOCALAPPDATA")
	docs := documentsFolder()
	const profile = "runs every time PowerShell starts"
	list := append(homeConfigCandidates(), []cfgCandidate{
		{filepath.Join(app, "Code", "User", "settings.json"), "VS Code settings", ""},
		{filepath.Join(app, "Code", "User", "keybindings.json"), "VS Code keybindings", ""},
		{filepath.Join(app, "Cursor", "User", "settings.json"), "Cursor settings", ""},
		{filepath.Join(local, "Packages", "Microsoft.WindowsTerminal_8wekyb3d8bbwe", "LocalState", "settings.json"), "Windows Terminal settings", ""},
		{filepath.Join(local, "Packages", "Microsoft.WindowsTerminalPreview_8wekyb3d8bbwe", "LocalState", "settings.json"), "Windows Terminal Preview settings", ""},
		{filepath.Join(docs, "PowerShell", "Microsoft.PowerShell_profile.ps1"), "PowerShell profile", profile},
		{filepath.Join(docs, "PowerShell", "profile.ps1"), "PowerShell profile (all hosts)", profile},
		{filepath.Join(docs, "WindowsPowerShell", "Microsoft.PowerShell_profile.ps1"), "Windows PowerShell profile", profile},
		{filepath.Join(homeDir(), ".wslconfig"), "WSL config", ""},
		{filepath.Join(os.Getenv("SystemRoot"), "System32", "drivers", "etc", "hosts"), "hosts file", "the hosts file decides which server a website name goes to"},
	}...)
	return list
}

// ---------------------------------------------------------------- start & run

func platformStart(a *agent) {
	keepStartupPath()
	startProcessMon(a)
	startRegistryMons(a)
	startFileMon(a)
	startStartupFolderMon(a)
	startNetMon(a)
	startEventLogMons(a)
	a.ok("devices")
}

func platformRun(a *agent) {
	if !runTray(a) {
		<-a.quitCh
	}
}
