//go:build windows

package main

// The notification-area icon, plus the hidden window that receives Windows'
// broadcasts: lock/unlock and sign-in (session changes), sleep/wake, power
// source and battery, screen on/off, and devices plugged in or removed.

import (
	"fmt"
	"math"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

var (
	procRegisterClassExW                = modUser32.NewProc("RegisterClassExW")
	procCreateWindowExW                 = modUser32.NewProc("CreateWindowExW")
	procDefWindowProcW                  = modUser32.NewProc("DefWindowProcW")
	procGetMessageW                     = modUser32.NewProc("GetMessageW")
	procTranslateMessage                = modUser32.NewProc("TranslateMessage")
	procDispatchMessageW                = modUser32.NewProc("DispatchMessageW")
	procPostMessageW                    = modUser32.NewProc("PostMessageW")
	procPostQuitMessage                 = modUser32.NewProc("PostQuitMessage")
	procDestroyWindow                   = modUser32.NewProc("DestroyWindow")
	procRegisterWindowMessageW          = modUser32.NewProc("RegisterWindowMessageW")
	procCreatePopupMenu                 = modUser32.NewProc("CreatePopupMenu")
	procAppendMenuW                     = modUser32.NewProc("AppendMenuW")
	procTrackPopupMenu                  = modUser32.NewProc("TrackPopupMenu")
	procDestroyMenu                     = modUser32.NewProc("DestroyMenu")
	procSetMenuDefaultItem              = modUser32.NewProc("SetMenuDefaultItem")
	procSetForegroundWindow             = modUser32.NewProc("SetForegroundWindow")
	procGetCursorPos                    = modUser32.NewProc("GetCursorPos")
	procCreateIcon                      = modUser32.NewProc("CreateIcon")
	procDestroyIcon                     = modUser32.NewProc("DestroyIcon")
	procGetSystemMetrics                = modUser32.NewProc("GetSystemMetrics")
	procRegisterDeviceNotificationW     = modUser32.NewProc("RegisterDeviceNotificationW")
	procRegisterPowerSettingNotif       = modUser32.NewProc("RegisterPowerSettingNotification")
	procShellNotifyIconW                = modShell32.NewProc("Shell_NotifyIconW")
	procGetModuleHandleW                = modKernel32.NewProc("GetModuleHandleW")
	procGetSystemPowerStatus            = modKernel32.NewProc("GetSystemPowerStatus")
	procWTSRegisterSessionNotification  = modWtsapi32.NewProc("WTSRegisterSessionNotification")
	procWTSUnRegisterSessionNotificaton = modWtsapi32.NewProc("WTSUnRegisterSessionNotification")
)

const (
	wmDestroy            = 0x0002
	wmClose              = 0x0010
	wmNull               = 0x0000
	wmPowerBroadcast     = 0x0218
	wmDeviceChange       = 0x0219
	wmWTSSessionChange   = 0x02B1
	wmApp                = 0x8000
	wmTray               = wmApp + 1
	wmLButtonUp          = 0x0202
	wmRButtonUp          = 0x0205
	wmContextMenu        = 0x007B
	nimAdd               = 0
	nimModify            = 1
	nimDelete            = 2
	nifMessage           = 1
	nifIcon              = 2
	nifTip               = 4
	mfString             = 0
	mfChecked            = 8
	mfSeparator          = 0x800
	tpmReturnCmd         = 0x100
	tpmRightButton       = 2
	tpmBottomAlign       = 0x20
	menuOpen             = 1
	menuPause            = 2
	menuQuit             = 3
	pbtSuspend           = 0x4
	pbtResumeSuspend     = 0x7
	pbtPowerStatusChange = 0xA
	pbtResumeAutomatic   = 0x12
	pbtPowerSettingChg   = 0x8013
	dbtArrival           = 0x8000
	dbtRemoveComplete    = 0x8004
	dbtTypVolume         = 2
	dbtTypInterface      = 5
)

type notifyIconData struct {
	CbSize           uint32
	HWnd             uintptr
	UID              uint32
	UFlags           uint32
	UCallbackMessage uint32
	HIcon            uintptr
	SzTip            [128]uint16
	DwState          uint32
	DwStateMask      uint32
	SzInfo           [256]uint16
	UVersion         uint32
	SzInfoTitle      [64]uint16
	DwInfoFlags      uint32
	GuidItem         windows.GUID
	HBalloonIcon     uintptr
}

type wndClassEx struct {
	CbSize        uint32
	Style         uint32
	LpfnWndProc   uintptr
	CbClsExtra    int32
	CbWndExtra    int32
	HInstance     uintptr
	HIcon         uintptr
	HCursor       uintptr
	HbrBackground uintptr
	LpszMenuName  *uint16
	LpszClassName *uint16
	HIconSm       uintptr
}

type winMsg struct {
	HWnd    uintptr
	Message uint32
	WParam  uintptr
	LParam  uintptr
	Time    uint32
	Pt      struct{ X, Y int32 }
	private uint32
}

type devFilter struct {
	Size       uint32
	DeviceType uint32
	Reserved   uint32
	ClassGUID  windows.GUID
	Name       [1]uint16
}

var (
	guidUSBDevice    = windows.GUID{Data1: 0xA5DCBF10, Data2: 0x6530, Data3: 0x11D2, Data4: [8]byte{0x90, 0x1F, 0x00, 0xC0, 0x4F, 0xB9, 0x51, 0xED}}
	guidMonitor      = windows.GUID{Data1: 0xE6F07B5F, Data2: 0xEE97, Data3: 0x4A90, Data4: [8]byte{0xB0, 0x76, 0x33, 0xF5, 0x7B, 0xF4, 0xEA, 0xA7}}
	guidAudio        = windows.GUID{Data1: 0x6994AD04, Data2: 0x93EF, Data3: 0x11D0, Data4: [8]byte{0xA3, 0xCC, 0x00, 0xA0, 0xC9, 0x22, 0x31, 0x96}}
	guidDisplayState = windows.GUID{Data1: 0x6FE69556, Data2: 0x704A, Data3: 0x47A0, Data4: [8]byte{0x8F, 0x24, 0xC2, 0x8D, 0x93, 0x6F, 0xDA, 0x47}}
)

// sessionLocked is read by the screen-time monitor.
var sessionLocked atomic.Bool

type tray struct {
	a        *agent
	hwnd     uintptr
	icon     uintptr
	iconOff  uintptr
	tbMsg    uint32
	nid      notifyIconData
	lastWake time.Time
	lastAC   int
	lowWarn  int
	devNames sync.Map // device path -> name, remembered for removal
	recent   sync.Map // dedupe key -> time
}

var theTray *tray

// runTray creates the hidden window and icon and runs its message loop until
// the agent quits. It returns false if the window could not be created.
func runTray(a *agent) bool {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	t := &tray{a: a, lastAC: -1}
	theTray = t
	hinst, _, _ := procGetModuleHandleW.Call(0)
	cls, _ := windows.UTF16PtrFromString("PCActivityAgentWindow")
	wc := wndClassEx{LpfnWndProc: windows.NewCallback(wndProc), HInstance: hinst, LpszClassName: cls}
	wc.CbSize = uint32(unsafe.Sizeof(wc))
	if r, _, _ := procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc))); r == 0 {
		return false
	}
	title, _ := windows.UTF16PtrFromString(appTitle)
	hwnd, _, _ := procCreateWindowExW.Call(0, uintptr(unsafe.Pointer(cls)), uintptr(unsafe.Pointer(title)), 0, 0, 0, 0, 0, 0, 0, hinst, 0)
	if hwnd == 0 {
		return false
	}
	t.hwnd = hwnd
	tb, _ := windows.UTF16PtrFromString("TaskbarCreated")
	r, _, _ := procRegisterWindowMessageW.Call(uintptr(unsafe.Pointer(tb)))
	t.tbMsg = uint32(r)

	size, _, _ := procGetSystemMetrics.Call(49) // SM_CXSMICON
	if size < 16 {
		size = 16
	}
	t.icon = makeIcon(int(size), false)
	t.iconOff = makeIcon(int(size), true)
	t.addIcon()

	procWTSRegisterSessionNotification.Call(hwnd, 0)
	procRegisterPowerSettingNotif.Call(hwnd, uintptr(unsafe.Pointer(&guidDisplayState)), 0)
	for _, g := range []windows.GUID{guidUSBDevice, guidMonitor, guidAudio} {
		f := devFilter{DeviceType: dbtTypInterface, ClassGUID: g}
		f.Size = uint32(unsafe.Sizeof(f))
		procRegisterDeviceNotificationW.Call(hwnd, uintptr(unsafe.Pointer(&f)), 0)
	}
	t.powerStatus(false)

	a.onConfigChange(func() { procPostMessageW.Call(hwnd, wmApp+2, 0, 0) }) // refresh icon
	go func() {
		<-a.quitCh
		procPostMessageW.Call(hwnd, wmClose, 0, 0)
	}()

	var m winMsg
	for {
		r, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(r) <= 0 {
			break
		}
		procTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		procDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
	}
	return true
}

func (t *tray) tip() string {
	if t.a.config().Paused {
		return appTitle + " — paused"
	}
	if t.a.elevated {
		return appTitle + " — logging (admin)"
	}
	return appTitle + " — logging"
}

func (t *tray) addIcon() {
	t.nid = notifyIconData{HWnd: t.hwnd, UID: 1, UFlags: nifMessage | nifIcon | nifTip, UCallbackMessage: wmTray}
	t.nid.CbSize = uint32(unsafe.Sizeof(t.nid))
	t.nid.HIcon = t.icon
	if t.a.config().Paused {
		t.nid.HIcon = t.iconOff
	}
	copy(t.nid.SzTip[:127], windows.StringToUTF16(t.tip()))
	procShellNotifyIconW.Call(nimAdd, uintptr(unsafe.Pointer(&t.nid)))
}

func (t *tray) refreshIcon() {
	t.nid.HIcon = t.icon
	if t.a.config().Paused {
		t.nid.HIcon = t.iconOff
	}
	t.nid.SzTip = [128]uint16{}
	copy(t.nid.SzTip[:127], windows.StringToUTF16(t.tip()))
	procShellNotifyIconW.Call(nimModify, uintptr(unsafe.Pointer(&t.nid)))
}

func (t *tray) menu() {
	h, _, _ := procCreatePopupMenu.Call()
	add := func(flags uintptr, id int, text string) {
		p, _ := windows.UTF16PtrFromString(text)
		procAppendMenuW.Call(h, flags, uintptr(id), uintptr(unsafe.Pointer(p)))
	}
	add(mfString, menuOpen, "Open dashboard")
	var f uintptr = mfString
	if t.a.config().Paused {
		f |= mfChecked
	}
	add(f, menuPause, "Pause logging")
	procAppendMenuW.Call(h, mfSeparator, 0, 0)
	add(mfString, menuQuit, "Quit "+appTitle)
	procSetMenuDefaultItem.Call(h, menuOpen, 0)
	var pt struct{ X, Y int32 }
	procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	procSetForegroundWindow.Call(t.hwnd)
	cmd, _, _ := procTrackPopupMenu.Call(h, tpmReturnCmd|tpmRightButton|tpmBottomAlign, uintptr(pt.X), uintptr(pt.Y), 0, t.hwnd, 0)
	procPostMessageW.Call(t.hwnd, wmNull, 0, 0)
	procDestroyMenu.Call(h)
	switch cmd {
	case menuOpen:
		go t.a.openDashboard()
	case menuPause:
		paused := !t.a.config().Paused
		t.a.update(func(c *pcConfig) { c.Paused = paused })
		what := "Logging resumed"
		if paused {
			what = "Logging paused"
		}
		t.a.w.write(time.Now(), map[string]any{"src": "pc", "event": "Paused", "cat": "app", "text": what, "app": appTitle})
	case menuQuit:
		t.a.quit()
	}
}

func wndProc(hwnd uintptr, msg uint32, wparam, lparam uintptr) uintptr {
	t := theTray
	if t == nil {
		r, _, _ := procDefWindowProcW.Call(hwnd, uintptr(msg), wparam, lparam)
		return r
	}
	defer func() {
		if r := recover(); r != nil {
			t.a.setStatus("devices", "error", fmt.Sprintf("stopped after an internal error: %v", r))
		}
	}()
	switch msg {
	case wmTray:
		switch uint32(lparam) & 0xFFFF {
		case wmLButtonUp:
			go t.a.openDashboard()
		case wmRButtonUp, wmContextMenu:
			t.menu()
		}
		return 0
	case wmApp + 2:
		t.refreshIcon()
		return 0
	case wmWTSSessionChange:
		t.session(wparam)
	case wmPowerBroadcast:
		t.power(wparam, lparam)
		return 1
	case wmDeviceChange:
		t.device(wparam, lparam)
		return 1
	case wmClose:
		procDestroyWindow.Call(hwnd)
		return 0
	case wmDestroy:
		procShellNotifyIconW.Call(nimDelete, uintptr(unsafe.Pointer(&t.nid)))
		procWTSUnRegisterSessionNotificaton.Call(hwnd)
		procPostQuitMessage.Call(0)
		return 0
	default:
		if t.tbMsg != 0 && msg == t.tbMsg { // Explorer restarted: put the icon back
			t.addIcon()
			return 0
		}
	}
	r, _, _ := procDefWindowProcW.Call(hwnd, uintptr(msg), wparam, lparam)
	return r
}

// once reports whether key was not seen in the last d (dedupes repeated broadcasts).
func (t *tray) once(key string, d time.Duration) bool {
	now := time.Now()
	if v, ok := t.recent.Load(key); ok && now.Sub(v.(time.Time)) < d {
		return false
	}
	t.recent.Store(key, now)
	return true
}

// ---------------------------------------------------------------- session & power

func (t *tray) session(w uintptr) {
	ev := pcEv{Cat: "power", App: "Windows"}
	switch w {
	case 7:
		sessionLocked.Store(true)
		ev.Event, ev.Text = "Locked", "PC locked"
	case 8:
		sessionLocked.Store(false)
		ev.Event, ev.Text = "Unlocked", "PC unlocked"
	case 5:
		ev.Event, ev.Text = "SignedIn", "Signed in"
	case 6:
		ev.Event, ev.Text = "SignedOut", "Signing out"
	case 3:
		ev.Event, ev.Text, ev.Risk = "RemoteConnect", "Someone connected with Remote Desktop", "remote desktop session"
	case 4:
		ev.Event, ev.Text = "RemoteDisconnect", "Remote Desktop session ended"
	default:
		return
	}
	t.a.emit("devices", ev)
}

type powerStatus struct {
	ACLineStatus        byte
	BatteryFlag         byte
	BatteryLifePercent  byte
	SystemStatusFlag    byte
	BatteryLifeTime     uint32
	BatteryFullLifeTime uint32
}

func (t *tray) power(w, l uintptr) {
	switch w {
	case pbtSuspend:
		t.a.emit("devices", pcEv{Event: "Sleep", Cat: "power", App: "Windows", Text: "Going to sleep"})
	case pbtResumeAutomatic, pbtResumeSuspend:
		if time.Since(t.lastWake) > 30*time.Second {
			t.lastWake = time.Now()
			t.a.emit("devices", pcEv{Event: "Wake", Cat: "power", App: "Windows", Text: "Woke up from sleep"})
		}
	case pbtPowerStatusChange:
		t.powerStatus(true)
	case pbtPowerSettingChg:
		if l == 0 {
			return
		}
		g := *(*windows.GUID)(osPtr(l, 0))
		data := *(*uint32)(osPtr(l, 20))
		if g == guidDisplayState {
			text := map[uint32]string{0: "Screen turned off", 1: "Screen turned on", 2: "Screen dimmed"}[data]
			if text != "" && t.once("display", 2*time.Second) {
				t.a.emit("devices", pcEv{Event: "Display", Cat: "power", App: "Screen", Text: text, Bg: data == 2})
			}
		}
	}
}

func (t *tray) powerStatus(report bool) {
	var ps powerStatus
	if r, _, _ := procGetSystemPowerStatus.Call(uintptr(unsafe.Pointer(&ps))); r == 0 || ps.BatteryFlag == 128 || ps.BatteryFlag == 255 {
		return // no battery
	}
	pct := int(ps.BatteryLifePercent)
	ac := int(ps.ACLineStatus)
	if report && t.lastAC >= 0 && ac != t.lastAC && ac != 255 {
		text := fmt.Sprintf("Unplugged — on battery (%d%%)", pct)
		ev := "OnBattery"
		if ac == 1 {
			text, ev = fmt.Sprintf("Plugged in (battery %d%%)", pct), "PluggedIn"
			t.lowWarn = 0
		}
		t.a.emit("devices", pcEv{Event: ev, Cat: "power", App: "Battery", Text: text, Data: map[string]any{"battery": pct}})
	}
	if ac == 0 && pct <= 100 {
		for _, lvl := range []int{20, 10, 5} {
			if pct <= lvl && (t.lowWarn == 0 || t.lowWarn > lvl) {
				t.lowWarn = lvl
				if report {
					t.a.emit("devices", pcEv{Event: "BatteryLow", Cat: "power", App: "Battery", Text: fmt.Sprintf("Battery low: %d%%", pct), Data: map[string]any{"battery": pct}})
				}
				break
			}
		}
	}
	t.lastAC = ac
}

// ---------------------------------------------------------------- devices

func (t *tray) device(w, l uintptr) {
	if (w != dbtArrival && w != dbtRemoveComplete) || l == 0 {
		return
	}
	arrived := w == dbtArrival
	devType := *(*uint32)(osPtr(l, 4))
	switch devType {
	case dbtTypVolume:
		mask := *(*uint32)(osPtr(l, 12))
		flags := *(*uint16)(osPtr(l, 16))
		for i := 0; i < 26; i++ {
			if mask&(1<<i) == 0 {
				continue
			}
			t.drive(string(rune('A'+i)), arrived, flags)
		}
	case dbtTypInterface:
		class := *(*windows.GUID)(osPtr(l, 12))
		path := utf16At(osPtr(l, 28), 1024)
		t.iface(class, path, arrived)
	}
}

func (t *tray) drive(letter string, arrived bool, flags uint16) {
	root := letter + `:\`
	ev := pcEv{Cat: "device", App: "Drive " + letter + ":", Data: map[string]any{"drive": letter}}
	kind := "Drive"
	if flags&2 != 0 {
		kind = "Network drive"
	} else if flags&1 != 0 {
		kind = "Disc"
	}
	if arrived {
		label, fs := volumeInfo(root)
		var total uint64
		p, _ := windows.UTF16PtrFromString(root)
		windows.GetDiskFreeSpaceEx(p, nil, &total, nil)
		desc := strings.TrimSpace(strings.Join(nonEmpty(label, fs, humanBytes(total)), ", "))
		ev.Event, ev.Text = "DriveAdded", fmt.Sprintf("%s %s: connected", kind, letter)
		if desc != "" {
			ev.Text += " (" + desc + ")"
		}
		ev.Data["label"], ev.Data["filesystem"], ev.Data["bytes"] = label, fs, total
	} else {
		ev.Event, ev.Text = "DriveRemoved", fmt.Sprintf("%s %s: removed", kind, letter)
	}
	t.a.emit("devices", ev)
}

func volumeInfo(root string) (label, fs string) {
	var name, fsName [261]uint16
	p, _ := windows.UTF16PtrFromString(root)
	if windows.GetVolumeInformation(p, &name[0], 261, nil, nil, nil, &fsName[0], 261) == nil {
		return windows.UTF16ToString(name[:]), windows.UTF16ToString(fsName[:])
	}
	return "", ""
}

func (t *tray) iface(class windows.GUID, path string, arrived bool) {
	kind, ev := "USB device", "USBDevice"
	switch class {
	case guidMonitor:
		kind, ev = "Screen", "Screen"
	case guidAudio:
		kind, ev = "Audio device", "AudioDevice"
	}
	name := ""
	if v, ok := t.devNames.Load(path); ok {
		name = v.(string)
	} else {
		name = deviceName(path)
		t.devNames.Store(path, name)
	}
	if class == guidAudio && name == "" {
		return // internal audio endpoints without a name are noise
	}
	if !t.once(fmt.Sprint(ev, arrived, name), 5*time.Second) {
		return
	}
	verb := "connected"
	if !arrived {
		verb = "disconnected"
		ev += "Removed"
	} else {
		ev += "Added"
	}
	text := kind + " " + verb
	if name != "" {
		text += ": " + name
	}
	data := map[string]any{"device": path}
	if vid, pid := usbIDs(path); vid != "" {
		data["vid"], data["pid"] = vid, pid
	}
	t.a.emit("devices", pcEv{Event: ev, Cat: "device", App: kind, Text: text, Data: data})
}

// deviceName looks a device up in the registry from its interface path, e.g.
// \\?\USB#VID_046D&PID_C52B#5&2b0e3e2c&0&2#{a5dcbf10-...}
func deviceName(path string) string {
	p := strings.TrimPrefix(path, `\\?\`)
	if i := strings.LastIndex(p, "#{"); i > 0 {
		p = p[:i]
	}
	id := strings.ReplaceAll(p, "#", `\`)
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Enum\`+id, registry.QUERY_VALUE)
	if err != nil {
		return ""
	}
	defer k.Close()
	for _, v := range []string{"FriendlyName", "DeviceDesc"} {
		if s, _, err := k.GetStringValue(v); err == nil && s != "" {
			if i := strings.LastIndex(s, ";"); i >= 0 {
				s = s[i+1:]
			}
			return s
		}
	}
	return ""
}

func usbIDs(path string) (string, string) {
	u := strings.ToUpper(path)
	i := strings.Index(u, "VID_")
	j := strings.Index(u, "PID_")
	if i < 0 || j < 0 || i+8 > len(u) || j+8 > len(u) {
		return "", ""
	}
	return u[i+4 : i+8], u[j+4 : j+8]
}

func nonEmpty(xs ...string) []string {
	var out []string
	for _, x := range xs {
		if strings.TrimSpace(x) != "" {
			out = append(out, x)
		}
	}
	return out
}

func humanBytes(n uint64) string {
	if n == 0 {
		return ""
	}
	units := []string{"B", "KB", "MB", "GB", "TB"}
	f := float64(n)
	i := 0
	for f >= 1000 && i < len(units)-1 {
		f /= 1024
		i++
	}
	if f >= 100 || i == 0 {
		return fmt.Sprintf("%.0f %s", f, units[i])
	}
	return fmt.Sprintf("%.1f %s", f, units[i])
}

// ---------------------------------------------------------------- icon

// makeIcon draws the app's ">_" mark: a dark rounded square with a green
// (or grey, when paused) prompt.
func makeIcon(size int, paused bool) uintptr {
	s := float64(size)
	px := make([]byte, size*size*4)
	fg := [3]float64{0x53, 0xc5, 0x56}
	if paused {
		fg = [3]float64{0x8a, 0x8a, 0x8a}
	}
	bg := [3]float64{0x24, 0x24, 0x24}
	segs := [][4]float64{
		{0.24, 0.30, 0.46, 0.50}, {0.46, 0.50, 0.24, 0.70}, // >
		{0.54, 0.72, 0.78, 0.72}, // _
	}
	thick := 0.075
	const ss = 4
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			var cover, fgCover float64
			for sy := 0; sy < ss; sy++ {
				for sx := 0; sx < ss; sx++ {
					u := (float64(x) + (float64(sx)+0.5)/ss) / s
					v := (float64(y) + (float64(sy)+0.5)/ss) / s
					if !inRoundRect(u, v, 0.04, 0.96, 0.2) {
						continue
					}
					cover++
					for _, g := range segs {
						if segDist(u, v, g[0], g[1], g[2], g[3]) <= thick {
							fgCover++
							break
						}
					}
				}
			}
			n := float64(ss * ss)
			alpha := cover / n
			mix := 0.0
			if cover > 0 {
				mix = fgCover / cover
			}
			i := (y*size + x) * 4
			for c := 0; c < 3; c++ {
				col := bg[c]*(1-mix) + fg[c]*mix
				px[i+2-c] = byte(col * alpha) // BGRA, premultiplied
			}
			px[i+3] = byte(math.Round(alpha * 255))
		}
	}
	mask := make([]byte, ((size+15)/16*2)*size) // all zero: use the alpha channel
	hinst, _, _ := procGetModuleHandleW.Call(0)
	h, _, _ := procCreateIcon.Call(hinst, uintptr(size), uintptr(size), 1, 32, uintptr(unsafe.Pointer(&mask[0])), uintptr(unsafe.Pointer(&px[0])))
	return h
}

func inRoundRect(u, v, lo, hi, r float64) bool {
	if u < lo || u > hi || v < lo || v > hi {
		return false
	}
	cx := math.Max(lo+r, math.Min(u, hi-r))
	cy := math.Max(lo+r, math.Min(v, hi-r))
	return (u-cx)*(u-cx)+(v-cy)*(v-cy) <= r*r
}

func segDist(px, py, ax, ay, bx, by float64) float64 {
	dx, dy := bx-ax, by-ay
	t := ((px-ax)*dx + (py-ay)*dy) / (dx*dx + dy*dy)
	t = math.Max(0, math.Min(1, t))
	ex, ey := ax+t*dx-px, ay+t*dy-py
	return math.Sqrt(ex*ex + ey*ey)
}
