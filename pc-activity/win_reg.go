//go:build windows

package main

// Registry-backed monitors. Windows keeps most settings, startup entries,
// installed apps, firewall rules and known networks in the registry, and can
// tell us the moment a key changes (RegNotifyChangeKeyValue). We keep a
// snapshot of each watched key and log what differs after each change.

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// regSnap: key path relative to the watched key ("" is the key itself) ->
// value name -> value as text.
type regSnap map[string]map[string]string

type regWatch struct {
	id      string // stable name, used for saved state
	mon     string
	what    string // for messages, e.g. "startup programs"
	root    registry.Key
	rootStr string
	path    string
	depth   int             // how many levels of subkeys to read
	only    map[string]bool // only these value names (nil: all)
	persist bool            // remember between runs, to catch changes made while off
	handle  func(a *agent, w *regWatch, old, cur regSnap, late bool)
}

func (w *regWatch) full() string { return w.rootStr + `\` + w.path }

func startRegistryMons(a *agent) {
	quit, _ := windows.CreateEvent(nil, 1, 0, nil)
	go func() {
		<-a.quitCh
		windows.SetEvent(quit)
	}()
	for _, w := range regWatches() {
		w := w
		go a.watchReg(w, quit)
	}
	for _, m := range []string{"settings", "startup", "installs", "security", "network"} {
		a.ok(m)
	}
}

func hk(name string) registry.Key {
	if name == "HKLM" {
		return registry.LOCAL_MACHINE
	}
	return registry.CURRENT_USER
}

func watch(mon, id, what, root, path string, depth int, handle func(*agent, *regWatch, regSnap, regSnap, bool), only ...string) regWatch {
	w := regWatch{id: id, mon: mon, what: what, root: hk(root), rootStr: root, path: path, depth: depth, handle: handle}
	if len(only) > 0 {
		w.only = setOf(only...)
	}
	return w
}

func regWatches() []regWatch {
	const cv = `Software\Microsoft\Windows\CurrentVersion`
	persist := func(w regWatch) regWatch { w.persist = true; return w }
	return []regWatch{
		// Windows settings
		watch("settings", "cpl", "Control Panel settings", "HKCU", `Control Panel`, 3, settingsHandler),
		watch("settings", "themes", "theme settings", "HKCU", cv+`\Themes`, 2, settingsHandler),
		watch("settings", "dwm", "accent color", "HKCU", `Software\Microsoft\Windows\DWM`, 0, settingsHandler),
		watch("settings", "explorer", "File Explorer and taskbar settings", "HKCU", cv+`\Explorer\Advanced`, 0, settingsHandler),
		watch("settings", "env", "your environment variables", "HKCU", `Environment`, 0, settingsHandler),
		watch("settings", "envsys", "system environment variables", "HKLM", `SYSTEM\CurrentControlSet\Control\Session Manager\Environment`, 0, settingsHandler),
		watch("settings", "defaults", "default apps", "HKCU", `Software\Microsoft\Windows\Shell\Associations\UrlAssociations`, 2, settingsHandler, "ProgId"),
		watch("settings", "proxy", "proxy settings", "HKCU", cv+`\Internet Settings`, 0, settingsHandler, "ProxyEnable", "ProxyServer", "ProxyOverride", "AutoConfigURL"),
		watch("settings", "notif", "notification settings", "HKCU", cv+`\Notifications\Settings`, 1, settingsHandler, "Enabled", "NOC_GLOBAL_SETTING_TOASTS_ENABLED"),
		watch("settings", "kbd", "keyboard layouts", "HKCU", `Keyboard Layout`, 1, settingsHandler),
		watch("settings", "power", "power plan", "HKLM", `SYSTEM\CurrentControlSet\Control\Power\User\PowerSchemes`, 0, settingsHandler, "ActivePowerScheme"),
		watch("settings", "tz", "time zone", "HKLM", `SYSTEM\CurrentControlSet\Control\TimeZoneInformation`, 0, settingsHandler, "TimeZoneKeyName", "DynamicDaylightTimeDisabled"),
		watch("settings", "display", "display settings", "HKLM", `SYSTEM\CurrentControlSet\Control\GraphicsDrivers\Configuration`, 3, settingsHandler, "PrimSurfSize.cx", "PrimSurfSize.cy", "Rotation", "Scaling"),
		watch("devices", "consent", "camera, microphone and location use", "HKCU", cv+`\CapabilityAccessManager\ConsentStore`, 3, consentHandler),

		// Security-related settings
		watch("security", "uac", "User Account Control", "HKLM", cv+`\Policies\System`, 0, settingsHandler, "EnableLUA", "ConsentPromptBehaviorAdmin", "PromptOnSecureDesktop"),
		watch("security", "firewall", "firewall rules", "HKLM", `SYSTEM\CurrentControlSet\Services\SharedAccess\Parameters\FirewallPolicy`, 1, firewallHandler),

		// Startup
		persist(watch("startup", "run-hkcu", "startup programs", "HKCU", cv+`\Run`, 0, startupHandler)),
		persist(watch("startup", "runonce-hkcu", "startup programs", "HKCU", cv+`\RunOnce`, 0, startupHandler)),
		persist(watch("startup", "run-hklm", "startup programs", "HKLM", `SOFTWARE\Microsoft\Windows\CurrentVersion\Run`, 0, startupHandler)),
		persist(watch("startup", "runonce-hklm", "startup programs", "HKLM", `SOFTWARE\Microsoft\Windows\CurrentVersion\RunOnce`, 0, startupHandler)),
		persist(watch("startup", "run-wow", "startup programs", "HKLM", `SOFTWARE\WOW6432Node\Microsoft\Windows\CurrentVersion\Run`, 0, startupHandler)),
		watch("startup", "approved-hkcu", "startup on/off switches", "HKCU", cv+`\Explorer\StartupApproved`, 1, approvedHandler),
		watch("startup", "approved-hklm", "startup on/off switches", "HKLM", `SOFTWARE\Microsoft\Windows\CurrentVersion\Explorer\StartupApproved`, 1, approvedHandler),
		persist(watch("startup", "tasks", "scheduled tasks", "HKLM", `SOFTWARE\Microsoft\Windows NT\CurrentVersion\Schedule\TaskCache\Tree`, 8, tasksHandler, "Id")),
		watch("startup", "winlogon", "sign-in programs", "HKLM", `SOFTWARE\Microsoft\Windows NT\CurrentVersion\Winlogon`, 0, startupHandler, "Shell", "Userinit"),
		watch("startup", "ifeo", "program redirects", "HKLM", `SOFTWARE\Microsoft\Windows NT\CurrentVersion\Image File Execution Options`, 1, startupHandler, "Debugger"),

		// Installed apps
		persist(watch("installs", "apps-hklm", "installed apps", "HKLM", `SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall`, 1, installsHandler, "DisplayName", "DisplayVersion", "Publisher", "SystemComponent")),
		persist(watch("installs", "apps-wow", "installed apps", "HKLM", `SOFTWARE\WOW6432Node\Microsoft\Windows\CurrentVersion\Uninstall`, 1, installsHandler, "DisplayName", "DisplayVersion", "Publisher", "SystemComponent")),
		persist(watch("installs", "apps-hkcu", "installed apps", "HKCU", cv+`\Uninstall`, 1, installsHandler, "DisplayName", "DisplayVersion", "Publisher", "SystemComponent")),
		persist(watch("installs", "store", "Store apps", "HKCU", `Software\Classes\Local Settings\Software\Microsoft\Windows\CurrentVersion\AppModel\Repository\Packages`, 1, storeHandler, "-")),

		// Networks
		watch("network", "netprofiles", "known networks", "HKLM", `SOFTWARE\Microsoft\Windows NT\CurrentVersion\NetworkList\Profiles`, 1, networksHandler, "ProfileName", "DateLastConnected", "Category"),
	}
}

func (a *agent) watchReg(w regWatch, quit windows.Handle) {
	runtime.LockOSThread() // a registry notification is tied to the thread that asked for it
	defer runtime.UnlockOSThread()
	defer func() {
		if r := recover(); r != nil {
			a.setStatus(w.mon, "error", fmt.Sprintf("watching %s stopped after an internal error: %v", w.what, r))
		}
	}()
	first := true
	for {
		k, err := registry.OpenKey(w.root, w.path, registry.READ)
		if err != nil {
			if err == windows.ERROR_ACCESS_DENIED {
				a.limit(w.mon, "Watching "+w.what+" needs admin.")
			}
			// Not there yet (or no access): look again later.
			if r, _ := windows.WaitForSingleObject(quit, 120000); r == windows.WAIT_OBJECT_0 {
				return
			}
			continue
		}
		ev, _ := windows.CreateEvent(nil, 0, 0, nil)
		arm := func() error {
			return windows.RegNotifyChangeKeyValue(windows.Handle(k), w.depth > 0, windows.REG_NOTIFY_CHANGE_NAME|windows.REG_NOTIFY_CHANGE_LAST_SET, ev, true)
		}
		err = arm()
		snap := takeSnap(k, w.depth, w.only)
		if first {
			first = false
			if w.persist {
				a.compareSaved(&w, snap)
			}
		}
		for err == nil {
			r, _ := windows.WaitForMultipleObjects([]windows.Handle{ev, quit}, false, windows.INFINITE)
			if r == windows.WAIT_OBJECT_0+1 {
				windows.CloseHandle(ev)
				k.Close()
				return
			}
			time.Sleep(600 * time.Millisecond) // let a burst of changes finish
			err = arm()
			cur := takeSnap(k, w.depth, w.only)
			if cur == nil { // the key itself was deleted
				break
			}
			a.safely(w.mon, func() { w.handle(a, &w, snap, cur, false) })
			snap = cur
			if w.persist {
				a.saveSnap(&w, cur)
			}
		}
		windows.CloseHandle(ev)
		k.Close()
		if r, _ := windows.WaitForSingleObject(quit, 5000); r == windows.WAIT_OBJECT_0 {
			return
		}
	}
}

// compareSaved logs what changed while PC Activity was not running.
func (a *agent) compareSaved(w *regWatch, cur regSnap) {
	key := "reg:" + w.id
	a.state.mu.Lock()
	saved, ok := a.state.Seen[key]
	a.state.mu.Unlock()
	if ok {
		var old regSnap
		if json.Unmarshal([]byte(saved), &old) == nil && old != nil {
			a.safely(w.mon, func() { w.handle(a, w, old, cur, true) })
		}
	}
	a.saveSnap(w, cur)
}

func (a *agent) saveSnap(w *regWatch, cur regSnap) {
	b, _ := json.Marshal(cur)
	a.state.mu.Lock()
	a.state.Seen["reg:"+w.id] = string(b)
	a.state.mu.Unlock()
}

const maxSnapKeys = 20000

func takeSnap(k registry.Key, depth int, only map[string]bool) regSnap {
	s := regSnap{}
	if !snapKey(k, "", depth, only, s) {
		return nil
	}
	return s
}

func snapKey(k registry.Key, rel string, depth int, only map[string]bool, s regSnap) bool {
	if len(s) >= maxSnapKeys {
		return true
	}
	vals := map[string]string{}
	names, err := k.ReadValueNames(0)
	if err != nil && rel == "" {
		if _, serr := k.Stat(); serr != nil {
			return false
		}
	}
	if only == nil || !only["-"] {
		for _, n := range names {
			if only != nil && !only[n] {
				continue
			}
			if v, ok := regValue(k, n); ok {
				if n == "" {
					n = "(default)"
				}
				vals[n] = v
			}
		}
	}
	s[rel] = vals
	if depth <= 0 {
		return true
	}
	subs, _ := k.ReadSubKeyNames(0)
	for _, sub := range subs {
		sk, err := registry.OpenKey(k, sub, registry.READ)
		if err != nil {
			continue
		}
		p := sub
		if rel != "" {
			p = rel + `\` + sub
		}
		snapKey(sk, p, depth-1, only, s)
		sk.Close()
	}
	return true
}

func regValue(k registry.Key, name string) (string, bool) {
	buf := make([]byte, 512)
	n, typ, err := k.GetValue(name, buf)
	if err == registry.ErrShortBuffer && n <= 1<<20 {
		buf = make([]byte, n)
		n, typ, err = k.GetValue(name, buf)
	}
	if err != nil {
		return "", false
	}
	if n > len(buf) {
		n = len(buf)
	}
	b := buf[:n]
	switch typ {
	case registry.SZ, registry.EXPAND_SZ:
		return utf16Bytes(b), true
	case registry.MULTI_SZ:
		parts := strings.Split(strings.TrimRight(utf16BytesRaw(b), "\x00"), "\x00")
		return strings.Join(parts, "; "), true
	case registry.DWORD:
		if len(b) >= 4 {
			return strconv.FormatUint(uint64(binary.LittleEndian.Uint32(b)), 10), true
		}
	case registry.QWORD:
		if len(b) >= 8 {
			return strconv.FormatUint(binary.LittleEndian.Uint64(b), 10), true
		}
	}
	if len(b) <= 32 {
		return fmt.Sprintf("hex:%x", b), true
	}
	h := fnv.New32a()
	h.Write(b)
	return fmt.Sprintf("binary %d bytes #%08x", len(b), h.Sum32()), true
}

func utf16BytesRaw(b []byte) string {
	u := make([]uint16, len(b)/2)
	for i := range u {
		u[i] = binary.LittleEndian.Uint16(b[2*i:])
	}
	return string(utf16.Decode(u))
}

func utf16Bytes(b []byte) string {
	s := utf16BytesRaw(b)
	if i := strings.IndexByte(s, 0); i >= 0 {
		s = s[:i]
	}
	return s
}

type regChange struct {
	Key, Name, Old, New string
}

// diffSnaps lists keys added and removed and every value that changed.
func diffSnaps(old, cur regSnap) (added, removed []string, changes []regChange) {
	for k := range cur {
		if _, ok := old[k]; !ok {
			added = append(added, k)
		}
	}
	for k := range old {
		if _, ok := cur[k]; !ok {
			removed = append(removed, k)
		}
	}
	for k, nv := range cur {
		ov := old[k]
		for n, v := range nv {
			if o, ok := ov[n]; !ok || o != v {
				changes = append(changes, regChange{k, n, ov[n], v})
			}
		}
		for n, o := range ov {
			if _, ok := nv[n]; !ok {
				changes = append(changes, regChange{k, n, o, ""})
			}
		}
	}
	sort.Strings(added)
	sort.Strings(removed)
	sort.Slice(changes, func(i, j int) bool {
		if changes[i].Key != changes[j].Key {
			return changes[i].Key < changes[j].Key
		}
		return changes[i].Name < changes[j].Name
	})
	return
}

// ---------------------------------------------------------------- settings

var (
	noisyValue = regexp.MustCompile(`(?i)(mru|lastused|lasttime|timestamp|cache|time$|^time|count$|lastrun|position|placement|session|windowpos|telemetry|usage|history|recent|^last|checkpoint|state$|^startup|lastupdate|token|crc|hash|seed)`)
	noisyKey   = regexp.MustCompile(`(?i)(mru|recent|cache|bags|streams|traynotify|featureusage|userassist|sessioninfo|lastvisited|taskband|\\ink|history|feeds)`)
	secretName = regexp.MustCompile(`(?i)(token|secret|password|passwd|api_?key|auth|credential)`)
)

type friendly struct {
	name  string
	value func(string) string
}

func onOff(v string) string {
	switch v {
	case "1":
		return "on"
	case "0":
		return "off"
	}
	return v
}

func lightDark(v string) string {
	switch v {
	case "1":
		return "light"
	case "0":
		return "dark"
	}
	return v
}

var powerPlans = map[string]string{
	"381b4222-f694-41f0-9685-ff5bb260df2e": "Balanced",
	"8c5e7fda-e8bf-4a96-9a85-a6e23a8c635c": "High performance",
	"a1841308-3541-4fab-bc81-f71556f20b4a": "Power saver",
	"e9a42b02-d5df-448d-aa00-03f14749eb61": "Ultimate performance",
}

var progIDs = map[string]string{
	"chromehtml": "Google Chrome", "msedgehtm": "Microsoft Edge", "bravehtml": "Brave", "operastable": "Opera",
	"ie.http": "Internet Explorer", "appxq0fevzme2pys62n3e0fbqa7peapykr8v": "Microsoft Edge", "vivaldihtm": "Vivaldi",
}

var friendlyNames = map[string]friendly{
	"AppsUseLightTheme":    {"App mode (light/dark)", lightDark},
	"SystemUsesLightTheme": {"Windows mode (light/dark)", lightDark},
	"EnableTransparency":   {"Transparency effects", onOff},
	"ColorPrevalence":      {"Accent color on title bars and taskbar", onOff},
	"AccentColor":          {"Accent color", nil},
	"Wallpaper":            {"Desktop background", nil},
	"HideFileExt":          {"Hide file extensions", onOff},
	"Hidden":               {"Show hidden files", func(v string) string { return map[string]string{"1": "on", "2": "off"}[v] }},
	"ShowSuperHidden":      {"Show protected system files", onOff},
	"TaskbarAl":            {"Taskbar alignment", func(v string) string { return map[string]string{"0": "left", "1": "center"}[v] }},
	"TaskbarDa":            {"Widgets button", onOff},
	"TaskbarMn":            {"Chat button", onOff},
	"ShowTaskViewButton":   {"Task view button", onOff},
	"TaskbarSmallIcons":    {"Small taskbar buttons", onOff},
	"LaunchTo": {"File Explorer opens to", func(v string) string {
		return map[string]string{"1": "This PC", "2": "Home/Quick access", "3": "Downloads"}[v]
	}},
	"MouseSensitivity":            {"Mouse pointer speed", nil},
	"MouseSpeed":                  {"Enhance pointer precision", func(v string) string { return map[string]string{"0": "off", "1": "on"}[v] }},
	"SwapMouseButtons":            {"Swap left and right mouse buttons", onOff},
	"DoubleClickSpeed":            {"Double-click speed", nil},
	"WheelScrollLines":            {"Lines to scroll per wheel notch", nil},
	"KeyboardDelay":               {"Keyboard repeat delay", nil},
	"KeyboardSpeed":               {"Keyboard repeat rate", nil},
	"InitialKeyboardIndicators":   {"Num Lock at startup", nil},
	"LocaleName":                  {"Region format", nil},
	"sShortDate":                  {"Short date format", nil},
	"sLongDate":                   {"Long date format", nil},
	"sShortTime":                  {"Time format", nil},
	"sCurrency":                   {"Currency symbol", nil},
	"iFirstDayOfWeek":             {"First day of the week", nil},
	"Path":                        {"PATH", nil},
	"ScreenSaveActive":            {"Screen saver", onOff},
	"ScreenSaveTimeOut":           {"Screen saver wait (seconds)", nil},
	"SCRNSAVE.EXE":                {"Screen saver program", nil},
	"LogPixels":                   {"Display scaling (DPI)", nil},
	"Win8DpiScaling":              {"Custom display scaling", onOff},
	"DpiValue":                    {"Display scaling step", nil},
	"ProxyEnable":                 {"Use a proxy server", onOff},
	"ProxyServer":                 {"Proxy server", nil},
	"ProxyOverride":               {"Proxy exceptions", nil},
	"AutoConfigURL":               {"Proxy setup script", nil},
	"ActivePowerScheme":           {"Power plan", func(v string) string { return firstNonEmpty(powerPlans[strings.ToLower(v)], v) }},
	"TimeZoneKeyName":             {"Time zone", nil},
	"DynamicDaylightTimeDisabled": {"Adjust for daylight saving time", func(v string) string { return map[string]string{"0": "on", "1": "off"}[v] }},
	"EnableLUA":                   {"User Account Control", onOff},
	"ConsentPromptBehaviorAdmin": {"Admin prompt level", func(v string) string {
		return map[string]string{"0": "never ask", "5": "ask (default)", "2": "always ask on secure desktop"}[v]
	}},
	"PromptOnSecureDesktop":             {"Dim the screen for admin prompts", onOff},
	"NOC_GLOBAL_SETTING_TOASTS_ENABLED": {"Notifications", onOff},
	"PrimSurfSize.cx":                   {"Screen width (pixels)", nil},
	"PrimSurfSize.cy":                   {"Screen height (pixels)", nil},
	"Rotation": {"Screen rotation", func(v string) string {
		return map[string]string{"1": "landscape", "2": "portrait", "3": "landscape (flipped)", "4": "portrait (flipped)"}[v]
	}},
}

func firstNonEmpty(xs ...string) string {
	for _, x := range xs {
		if x != "" {
			return x
		}
	}
	return ""
}

var areaNames = map[string]string{
	"desktop": "Desktop", "mouse": "Mouse", "keyboard": "Keyboard", "international": "Region & language", "colors": "Colors",
	"accessibility": "Accessibility", "cursors": "Mouse pointer", "sound": "Sound", "personalization": "Personalization",
}

func settingArea(w *regWatch, key string) string {
	switch w.id {
	case "cpl":
		first := strings.ToLower(strings.SplitN(key, `\`, 2)[0])
		if n, ok := areaNames[first]; ok {
			return n
		}
		if first == "" {
			return "Control Panel"
		}
		return strings.SplitN(key, `\`, 2)[0]
	case "themes", "dwm":
		return "Colors & theme"
	case "explorer":
		return "File Explorer & taskbar"
	case "env", "envsys":
		return "Environment variables"
	case "defaults":
		return "Default apps"
	case "proxy":
		return "Proxy"
	case "notif":
		return "Notifications"
	case "kbd":
		return "Keyboard layouts"
	case "power":
		return "Power plan"
	case "tz":
		return "Date & time"
	case "display":
		return "Display"
	case "uac":
		return "User Account Control"
	}
	return w.what
}

func showValue(v string) string {
	if v == "" {
		return "(none)"
	}
	return oneLine(v, 140)
}

func settingsHandler(a *agent, w *regWatch, old, cur regSnap, late bool) {
	_, _, changes := diffSnaps(old, cur)
	var evs []pcEv
	for _, c := range changes {
		if noisyKey.MatchString(c.Key) || (w.only == nil && noisyValue.MatchString(c.Name)) {
			continue
		}
		if strings.HasPrefix(c.Old, "binary ") && strings.HasPrefix(c.New, "binary ") && w.id != "cpl" {
			continue
		}
		area := settingArea(w, c.Key)
		name := c.Name
		ov, nv := c.Old, c.New
		if f, ok := friendlyNames[c.Name]; ok {
			name = f.name
			if f.value != nil {
				ov, nv = firstNonEmpty(f.value(ov), ov), firstNonEmpty(f.value(nv), nv)
			}
		}
		risk := ""
		switch {
		case w.id == "defaults":
			scheme := strings.SplitN(c.Key, `\`, 2)[0]
			name = "Default app for " + scheme
			ov, nv = progName(ov), progName(nv)
		case w.id == "notif" && c.Name == "Enabled":
			name = "Notifications from " + appFromKey(c.Key)
			ov, nv = onOff(ov), onOff(nv)
		case w.id == "env" || w.id == "envsys":
			name = c.Name
			if secretName.MatchString(c.Name) {
				ov, nv = hideIf(ov), hideIf(nv)
			}
		case w.id == "proxy" && (c.Name == "ProxyServer" || c.Name == "AutoConfigURL") && c.New != "":
			risk = "traffic can be sent through a proxy"
		case w.id == "uac" && ((c.Name == "EnableLUA" && c.New == "0") || (c.Name == "ConsentPromptBehaviorAdmin" && c.New == "0")):
			risk = "admin prompts turned off"
		case w.id == "kbd":
			name = "Keyboard layout " + c.Name
		}
		text := fmt.Sprintf("%s: %s changed from %s to %s", area, name, showValue(ov), showValue(nv))
		switch {
		case c.Old == "":
			text = fmt.Sprintf("%s: %s set to %s", area, name, showValue(nv))
		case c.New == "":
			text = fmt.Sprintf("%s: %s removed (was %s)", area, name, showValue(ov))
		}
		if w.id == "env" || w.id == "envsys" {
			if c.Name == "Path" || c.Name == "PATH" {
				text = area + ": PATH changed" + pathDiff(c.Old, c.New)
			}
		}
		evs = append(evs, pcEv{
			Event: "SettingChanged", Cat: "setting", App: area, Text: text, Risk: risk, Late: late,
			Data: map[string]any{"key": w.full() + joinKey(c.Key), "name": c.Name, "old": hideIfSecret(c.Name, c.Old), "new": hideIfSecret(c.Name, c.New)},
		})
	}
	mon := w.mon
	if len(evs) > 12 {
		var lines []string
		for _, e := range evs {
			lines = append(lines, e.Text)
		}
		a.emit(mon, pcEv{Event: "SettingsChanged", Cat: "setting", App: settingArea(w, ""), Late: late,
			Text: fmt.Sprintf("%d %s changed", len(evs), w.what), Data: map[string]any{"changes": lines}})
		return
	}
	for _, e := range evs {
		a.emit(mon, e)
	}
}

func hideIf(v string) string {
	if v == "" {
		return ""
	}
	return "•••••• (hidden)"
}

func hideIfSecret(name, v string) string {
	if secretName.MatchString(name) {
		return hideIf(v)
	}
	return v
}

func joinKey(k string) string {
	if k == "" {
		return ""
	}
	return `\` + k
}

func pathDiff(old, cur string) string {
	split := func(s string) map[string]bool {
		m := map[string]bool{}
		for _, p := range strings.Split(s, ";") {
			if p = strings.TrimSpace(p); p != "" {
				m[strings.ToLower(p)] = true
			}
		}
		return m
	}
	o, n := split(old), split(cur)
	var add, rem []string
	for _, p := range strings.Split(cur, ";") {
		if p = strings.TrimSpace(p); p != "" && !o[strings.ToLower(p)] {
			add = append(add, p)
		}
	}
	for _, p := range strings.Split(old, ";") {
		if p = strings.TrimSpace(p); p != "" && !n[strings.ToLower(p)] {
			rem = append(rem, p)
		}
	}
	s := ""
	if len(add) > 0 {
		s += " — added " + strings.Join(add, ", ")
	}
	if len(rem) > 0 {
		s += " — removed " + strings.Join(rem, ", ")
	}
	return s
}

func progName(v string) string {
	if v == "" {
		return ""
	}
	l := strings.ToLower(v)
	if n, ok := progIDs[l]; ok {
		return n
	}
	if strings.HasPrefix(l, "firefoxurl") || strings.HasPrefix(l, "firefoxhtml") {
		return "Firefox"
	}
	return v
}

func appFromKey(k string) string {
	k = strings.SplitN(k, `\`, 2)[0]
	if i := strings.Index(k, "_"); i > 0 && strings.Contains(k, "!") {
		k = k[:i]
	}
	if i := strings.LastIndex(k, "!"); i > 0 {
		k = k[:i]
	}
	return k
}

// ---------------------------------------------------------------- camera, microphone, location

var capabilityNames = map[string]string{
	"webcam": "Camera", "microphone": "Microphone", "location": "Location", "graphicscaptureprogrammatic": "Screen capture",
	"contacts": "Contacts", "appointments": "Calendar", "phonecall": "Phone calls", "chat": "Messages", "email": "Email",
	"userAccountInformation": "Account info", "bluetoothsync": "Bluetooth", "radios": "Radios", "broadfilesystemaccess": "File system",
	"documentslibrary": "Documents", "pictureslibrary": "Pictures", "videoslibrary": "Videos", "userdatatasks": "Tasks",
	"usernotificationlistener": "Notifications", "activity": "Activity history", "cellulardata": "Cellular data", "wifidata": "Wi-Fi data",
	"humaninterfacedevice": "Human interface devices", "gazeinput": "Eye tracker", "graphicscapturewithoutborder": "Borderless screen capture",
}

var usedCaps = setOf("webcam", "microphone", "location", "graphicscaptureprogrammatic")

func capName(c string) string {
	if n, ok := capabilityNames[strings.ToLower(c)]; ok {
		return n
	}
	return c
}

// consentApp turns a ConsentStore key into an app name:
// "NonPackaged\C:#Program Files#Zoom#bin#Zoom.exe" -> Zoom.exe,
// "Microsoft.WindowsCamera_8wekyb3d8bbwe" -> Microsoft.WindowsCamera.
func consentApp(rest string) (string, string) {
	if strings.HasPrefix(strings.ToLower(rest), `nonpackaged\`) {
		p := strings.ReplaceAll(rest[len(`NonPackaged\`):], "#", `\`)
		return filepath.Base(p), p
	}
	name := rest
	if i := strings.Index(name, "_"); i > 0 {
		name = name[:i]
	}
	return name, rest
}

func filetimeOf(v string) time.Time {
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n <= 0 {
		return time.Time{}
	}
	ft := windows.Filetime{LowDateTime: uint32(n), HighDateTime: uint32(n >> 32)}
	return time.Unix(0, ft.Nanoseconds())
}

func consentHandler(a *agent, w *regWatch, old, cur regSnap, late bool) {
	_, _, changes := diffSnaps(old, cur)
	for _, c := range changes {
		parts := strings.SplitN(c.Key, `\`, 2)
		capability := capName(parts[0])
		app, appPath := "all apps", ""
		if len(parts) == 2 {
			app, appPath = consentApp(parts[1])
		}
		switch c.Name {
		case "LastUsedTimeStart":
			if !usedCaps[strings.ToLower(parts[0])] || c.New == "" || len(parts) < 2 {
				continue
			}
			when := filetimeOf(c.New)
			a.emit("devices", pcEv{Event: "SensorOn", Cat: "device", App: capability, Path: appPath, When: when,
				Text: fmt.Sprintf("%s turned on by %s", capability, app), Data: map[string]any{"capability": parts[0], "by": app}})
		case "LastUsedTimeStop":
			if !usedCaps[strings.ToLower(parts[0])] || c.New == "" || len(parts) < 2 {
				continue
			}
			stop := filetimeOf(c.New)
			start := filetimeOf(cur[c.Key]["LastUsedTimeStart"])
			ev := pcEv{Event: "SensorOff", Cat: "device", App: capability, Path: appPath, When: stop,
				Text: fmt.Sprintf("%s turned off by %s", capability, app), Data: map[string]any{"capability": parts[0], "by": app}}
			if !start.IsZero() && stop.After(start) {
				ev.Dur = stop.Sub(start).Milliseconds()
				ev.Text += " (on for " + humanDur(stop.Sub(start)) + ")"
			}
			a.emit("devices", ev)
		case "Value":
			if c.New == "" {
				continue
			}
			verb := "can now use"
			if strings.EqualFold(c.New, "Deny") {
				verb = "can no longer use"
			}
			a.emit("settings", pcEv{Event: "PermissionChanged", Cat: "setting", App: "Privacy", Late: late,
				Text: fmt.Sprintf("Privacy: %s %s the %s", app, verb, strings.ToLower(capability)),
				Data: map[string]any{"capability": parts[0], "app": app, "old": c.Old, "new": c.New}})
		}
	}
}

// ---------------------------------------------------------------- startup

func startupHandler(a *agent, w *regWatch, old, cur regSnap, late bool) {
	_, _, changes := diffSnaps(old, cur)
	for _, c := range changes {
		where := w.full() + joinKey(c.Key)
		name := c.Name
		ev := pcEv{Cat: "startup", App: "Startup", Late: late, Data: map[string]any{"key": where, "name": c.Name, "old": c.Old, "new": c.New}}
		switch w.id {
		case "winlogon":
			ev.Event, ev.Text, ev.Risk = "SignInProgramChanged", fmt.Sprintf("Sign-in %s program changed from %s to %s", name, showValue(c.Old), showValue(c.New)), "changes what runs when you sign in"
		case "ifeo":
			prog := c.Key
			if c.New == "" {
				ev.Event, ev.Text = "RedirectRemoved", "Program redirect removed for "+prog
			} else {
				ev.Event, ev.Text, ev.Risk = "RedirectAdded", fmt.Sprintf("Starting %s now runs %s instead", prog, c.New), "a program is redirected to another"
			}
		default:
			once := ""
			if strings.Contains(w.id, "runonce") {
				once = " (once)"
			}
			switch {
			case c.Old == "":
				ev.Event, ev.Text, ev.Risk = "StartupAdded", fmt.Sprintf("New startup program%s: %s → %s", once, name, c.New), "starts automatically with Windows"
			case c.New == "":
				ev.Event, ev.Text = "StartupRemoved", fmt.Sprintf("Removed from startup%s: %s", once, name)
			default:
				ev.Event, ev.Text = "StartupChanged", fmt.Sprintf("Startup program %s changed to %s", name, c.New)
			}
			if strings.HasPrefix(strings.ToLower(name), "pcactivity") {
				ev.Risk = ""
			}
		}
		a.emit("startup", ev)
	}
}

// approvedHandler reads Task Manager's startup on/off switches: the first
// byte of each value is 2 (on) or 3 (off).
func approvedHandler(a *agent, w *regWatch, old, cur regSnap, late bool) {
	_, _, changes := diffSnaps(old, cur)
	state := func(v string) string {
		if !strings.HasPrefix(v, "hex:") || len(v) < 6 {
			return ""
		}
		switch v[4:6] {
		case "02", "06":
			return "on"
		case "03", "07":
			return "off"
		}
		return ""
	}
	for _, c := range changes {
		o, n := state(c.Old), state(c.New)
		if n == "" || o == n {
			continue
		}
		text := "Startup app turned " + n + ": " + c.Name
		a.emit("startup", pcEv{Event: "StartupToggled", Cat: "startup", App: "Startup", Text: text, Late: late,
			Data: map[string]any{"name": c.Name, "on": n == "on"}})
	}
}

func tasksHandler(a *agent, w *regWatch, old, cur regSnap, late bool) {
	added, removed, _ := diffSnaps(old, cur)
	isTask := func(s regSnap, k string) bool { _, ok := s[k]["Id"]; return ok }
	for _, k := range added {
		if !isTask(cur, k) {
			continue
		}
		path := `\` + k
		ev := pcEv{Event: "TaskAdded", Cat: "startup", App: "Scheduled tasks", Text: "New scheduled task: " + path, Late: late,
			Data: map[string]any{"task": path}}
		if !strings.HasPrefix(strings.ToLower(path), `\microsoft\`) && !strings.EqualFold(path, `\`+appName) {
			ev.Risk = "runs automatically on a schedule"
		}
		a.emit("startup", ev)
	}
	for _, k := range removed {
		if !isTask(old, k) {
			continue
		}
		a.emit("startup", pcEv{Event: "TaskRemoved", Cat: "startup", App: "Scheduled tasks", Text: `Scheduled task removed: \` + k, Late: late,
			Data: map[string]any{"task": `\` + k}})
	}
}

// ---------------------------------------------------------------- installs

func installsHandler(a *agent, w *regWatch, old, cur regSnap, late bool) {
	added, removed, changes := diffSnaps(old, cur)
	describe := func(v map[string]string) (string, bool) {
		name := v["DisplayName"]
		if name == "" {
			return "", false
		}
		s := name
		if ver := v["DisplayVersion"]; ver != "" && !strings.Contains(name, ver) {
			s += " " + ver
		}
		if p := v["Publisher"]; p != "" {
			s += " (" + p + ")"
		}
		return s, true
	}
	isAdded := map[string]bool{}
	for _, k := range added {
		isAdded[k] = true
		if k == "" {
			continue
		}
		if d, ok := describe(cur[k]); ok {
			a.emit("installs", pcEv{Event: "Installed", Cat: "install", App: cur[k]["DisplayName"], Text: "Installed " + d, Late: late,
				Bg: cur[k]["SystemComponent"] == "1", Data: map[string]any{"name": cur[k]["DisplayName"], "version": cur[k]["DisplayVersion"], "publisher": cur[k]["Publisher"]}})
		}
	}
	for _, k := range removed {
		if k == "" {
			continue
		}
		if d, ok := describe(old[k]); ok {
			a.emit("installs", pcEv{Event: "Uninstalled", Cat: "install", App: old[k]["DisplayName"], Text: "Uninstalled " + d, Late: late,
				Bg: old[k]["SystemComponent"] == "1", Data: map[string]any{"name": old[k]["DisplayName"], "version": old[k]["DisplayVersion"]}})
		}
	}
	for _, c := range changes {
		if isAdded[c.Key] || c.Name != "DisplayVersion" || c.Old == "" || c.New == "" {
			continue
		}
		name := firstNonEmpty(cur[c.Key]["DisplayName"], c.Key)
		a.emit("installs", pcEv{Event: "Updated", Cat: "install", App: name, Text: fmt.Sprintf("Updated %s from %s to %s", name, c.Old, c.New), Late: late,
			Bg: cur[c.Key]["SystemComponent"] == "1", Data: map[string]any{"name": name, "old": c.Old, "new": c.New}})
	}
}

// storeHandler compares Store app package names:
// Name_Version_Architecture_ResourceId_PublisherId.
func storeHandler(a *agent, w *regWatch, old, cur regSnap, late bool) {
	added, removed, _ := diffSnaps(old, cur)
	type pkg struct{ name, ver, res string }
	parse := func(full string) pkg {
		p := strings.Split(full, "_")
		if len(p) < 5 {
			return pkg{name: full}
		}
		return pkg{p[0], p[1], p[3]}
	}
	noise := func(p pkg) bool {
		n := strings.ToLower(p.name)
		return p.res != "" || strings.Contains(n, "vclibs") || strings.Contains(n, ".net.native") || strings.Contains(n, "ui.xaml") ||
			strings.Contains(n, "windowsappruntime") || strings.Contains(n, "services.store.engagement") || strings.Contains(n, "directxruntime")
	}
	gone := map[string]pkg{}
	for _, k := range removed {
		if k != "" {
			p := parse(k)
			gone[p.name] = p
		}
	}
	for _, k := range added {
		if k == "" {
			continue
		}
		p := parse(k)
		if o, ok := gone[p.name]; ok {
			delete(gone, p.name)
			if o.ver == p.ver {
				continue
			}
			a.emit("installs", pcEv{Event: "Updated", Cat: "install", App: p.name, Bg: noise(p), Late: late,
				Text: fmt.Sprintf("Updated Store app %s from %s to %s", p.name, o.ver, p.ver), Data: map[string]any{"package": k}})
			continue
		}
		a.emit("installs", pcEv{Event: "Installed", Cat: "install", App: p.name, Bg: noise(p), Late: late,
			Text: fmt.Sprintf("Installed Store app %s %s", p.name, p.ver), Data: map[string]any{"package": k}})
	}
	for _, p := range gone {
		a.emit("installs", pcEv{Event: "Uninstalled", Cat: "install", App: p.name, Bg: noise(p), Late: late,
			Text: fmt.Sprintf("Uninstalled Store app %s %s", p.name, p.ver)})
	}
}

// ---------------------------------------------------------------- firewall

func parseRule(s string) map[string]string {
	m := map[string]string{}
	for _, f := range strings.Split(s, "|") {
		if i := strings.Index(f, "="); i > 0 {
			m[f[:i]] = f[i+1:]
		}
	}
	return m
}

func firewallHandler(a *agent, w *regWatch, old, cur regSnap, late bool) {
	_, _, changes := diffSnaps(old, cur)
	profiles := map[string]string{"DomainProfile": "work networks", "StandardProfile": "private networks", "PublicProfile": "public networks"}
	for _, c := range changes {
		if p, ok := profiles[c.Key]; ok {
			if c.Name == "EnableFirewall" && c.New != "" && c.Old != "" {
				ev := pcEv{Event: "FirewallChanged", Cat: "security", App: "Firewall", Text: "Firewall turned on for " + p, Late: late}
				if c.New == "0" {
					ev.Text, ev.Risk = "Firewall turned OFF for "+p, "firewall turned off"
				}
				a.emit("security", ev)
			}
			continue
		}
		if !strings.EqualFold(c.Key, "FirewallRules") {
			continue
		}
		r := parseRule(firstNonEmpty(c.New, c.Old))
		name := firstNonEmpty(r["Name"], c.Name)
		dir := map[string]string{"In": "incoming", "Out": "outgoing"}[r["Dir"]]
		app := r["App"]
		bg := strings.HasPrefix(name, "@") // Store apps update their own rules
		ev := pcEv{Cat: "security", App: "Firewall", Bg: bg, Late: late, Data: map[string]any{"rule": name, "app": app, "action": r["Action"], "dir": r["Dir"], "port": r["LPort"]}}
		switch {
		case c.Old == "":
			ev.Event = "FirewallRuleAdded"
			ev.Text = fmt.Sprintf("Firewall rule added: %s %s — %s", strings.ToLower(r["Action"]), dir, name)
			if app != "" {
				ev.Text += " (" + app + ")"
			}
			if r["Action"] == "Allow" && r["Dir"] == "In" && !bg {
				ev.Risk = "lets other computers connect in"
			}
		case c.New == "":
			ev.Event, ev.Text = "FirewallRuleRemoved", "Firewall rule removed: "+name
		default:
			ev.Event, ev.Text = "FirewallRuleChanged", "Firewall rule changed: "+name
			if strings.EqualFold(r["Active"], "FALSE") {
				ev.Text += " (now off)"
			}
		}
		a.emit("security", ev)
	}
}

// ---------------------------------------------------------------- networks

func networksHandler(a *agent, w *regWatch, old, cur regSnap, late bool) {
	added, _, changes := diffSnaps(old, cur)
	isNew := map[string]bool{}
	for _, k := range added {
		if k == "" {
			continue
		}
		isNew[k] = true
		name := cur[k]["ProfileName"]
		a.emit("network", pcEv{Event: "NetworkJoined", Cat: "network", App: name, Text: "Joined a new network: " + name, Late: late})
	}
	cats := map[string]string{"0": "Public", "1": "Private", "2": "Domain (work)"}
	for _, c := range changes {
		name := cur[c.Key]["ProfileName"]
		switch c.Name {
		case "DateLastConnected":
			if c.Old == "" || isNew[c.Key] {
				continue
			}
			a.emit("network", pcEv{Event: "NetworkConnected", Cat: "network", App: name, Text: "Connected to network " + name})
		case "Category":
			if c.Old == "" {
				continue
			}
			a.emit("network", pcEv{Event: "NetworkTypeChanged", Cat: "network", App: name, Late: late,
				Text: fmt.Sprintf("Network %s set to %s", name, firstNonEmpty(cats[c.New], c.New))})
		}
	}
}
