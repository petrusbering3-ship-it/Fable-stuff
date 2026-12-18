//go:build windows

package main

// Programs started and closed (with their full command line), commands run
// from Command Prompt, programs hogging CPU or memory, and screen time.
//
// Programs are found by looking at the process list every second, which
// needs no admin rights; a program that starts and ends within a second can
// be missed.

import (
	"encoding/base64"
	"fmt"
	"os"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	procK32GetProcessMemoryInfo = modKernel32.NewProc("K32GetProcessMemoryInfo")
	procGlobalMemoryStatusEx    = modKernel32.NewProc("GlobalMemoryStatusEx")
	procGetTickCount            = modKernel32.NewProc("GetTickCount")
	procGetWindowTextW          = modUser32.NewProc("GetWindowTextW")
	procGetLastInputInfo        = modUser32.NewProc("GetLastInputInfo")
	procGetWindowRect           = modUser32.NewProc("GetWindowRect")
	procMonitorFromWindow       = modUser32.NewProc("MonitorFromWindow")
	procGetMonitorInfoW         = modUser32.NewProc("GetMonitorInfoW")
)

type procInfo struct {
	pid, ppid uint32
	name      string // chrome.exe
	lname     string // lower case
	path      string
	cmd       string
	desc      string // Google Chrome
	parent    string
	start     time.Time
	bg        bool
	logged    bool // its start was logged (or it was running when we started), so log its end
	cpu       uint64
	cpuAt     time.Time
	cpuHigh   int
	cpuNoted  time.Time
	memNoted  time.Time
}

var procs = struct {
	sync.RWMutex
	m map[uint32]*procInfo
}{m: map[uint32]*procInfo{}}

// procRunning reports whether a program with one of these names (lower case,
// prefix match) is running.
func procRunning(names ...string) bool {
	procs.RLock()
	defer procs.RUnlock()
	for _, p := range procs.m {
		for _, n := range names {
			if strings.HasPrefix(p.lname, n) {
				return true
			}
		}
	}
	return false
}

func procByPID(pid uint32) *procInfo {
	procs.RLock()
	defer procs.RUnlock()
	return procs.m[pid]
}

// Windows' own background processes: logged, but hidden by default.
var bgNames = setOf("svchost.exe", "conhost.exe", "runtimebroker.exe", "backgroundtaskhost.exe", "dllhost.exe",
	"searchprotocolhost.exe", "searchfilterhost.exe", "wmiprvse.exe", "taskhostw.exe", "smartscreen.exe", "audiodg.exe",
	"ctfmon.exe", "fontdrvhost.exe", "compattelrunner.exe", "wermgr.exe", "sppsvc.exe", "tiworker.exe", "trustedinstaller.exe",
	"msmpeng.exe", "mpcmdrun.exe", "nissrv.exe", "mpdefendercoreservice.exe", "securityhealthservice.exe", "securityhealthhost.exe", "sihclient.exe",
	"usocoreworker.exe", "musnotification.exe", "musnotifyicon.exe", "wuauclt.exe", "searchindexer.exe", "msedgewebview2.exe",
	"crashpad_handler.exe", "gamebarpresencewriter.exe", "applicationframehost.exe", "systemsettingsbroker.exe", "textinputhost.exe",
	"shellexperiencehost.exe", "startmenuexperiencehost.exe", "searchhost.exe", "searchapp.exe", "widgets.exe", "widgetservice.exe",
	"lockapp.exe", "dwm.exe", "csrss.exe", "winlogon.exe", "logonui.exe", "smss.exe", "wininit.exe", "services.exe", "lsass.exe",
	"sihost.exe", "userinit.exe", "unsecapp.exe", "wudfhost.exe", "dashost.exe", "spoolsv.exe", "useroobebroker.exe", "phoneexperiencehost.exe",
	"backgroundtransferhost.exe", "filecoauth.exe", "speechruntime.exe", "smartscreen.exe", "werfault.exe", "wsqmcons.exe", "devicecensus.exe",
	"microsoft.sharepoint.exe", "aggregatorhost.exe", "rundll32.exe", "msiexec.exe", "consent.exe", "ngciso.exe", "vmcompute.exe", "vmwp.exe",
	"wslservice.exe", "wslhost.exe", "wslrelay.exe", "vmmem", "vmmemwsl", "memory compression", "registry", "secure system", "system", "system idle process")

// User-facing programs that live in the Windows folder.
var userWinApps = setOf("explorer.exe", "cmd.exe", "powershell.exe", "pwsh.exe", "notepad.exe", "mspaint.exe", "regedit.exe",
	"taskmgr.exe", "mmc.exe", "control.exe", "calc.exe", "snippingtool.exe", "systemsettings.exe", "wt.exe", "windowsterminal.exe",
	"msinfo32.exe", "eventvwr.exe", "write.exe", "magnify.exe", "osk.exe", "mstsc.exe", "wsl.exe", "winver.exe", "charmap.exe", "resmon.exe", "perfmon.exe")

// Programs that legitimately run copies of themselves (browsers, Electron
// apps): their helper processes aren't logged at all.
var shells = setOf("cmd.exe", "powershell.exe", "pwsh.exe", "bash.exe", "sh.exe", "zsh.exe", "wsl.exe", "python.exe", "python3.exe",
	"node.exe", "git.exe", "go.exe", "cargo.exe", "java.exe", "dotnet.exe", "ruby.exe", "perl.exe", "php.exe", "deno.exe", "bun.exe")

// Programs a person types commands into. A command whose parent is one of
// these was typed; otherwise another program ran it, and the log says which.
var terminals = setOf("explorer.exe", "cmd.exe", "powershell.exe", "pwsh.exe", "windowsterminal.exe", "wt.exe", "openconsole.exe",
	"conhost.exe", "code.exe", "cursor.exe", "bash.exe", "mintty.exe", "wsl.exe", "alacritty.exe", "wezterm-gui.exe")

var ownPID = uint32(os.Getpid())

func setOf(xs ...string) map[string]bool {
	m := map[string]bool{}
	for _, x := range xs {
		m[x] = true
	}
	return m
}

type procMon struct {
	a        *agent
	first    bool
	tick     int
	descs    map[string]string
	memNoted time.Time
	diskNote map[string]time.Time
	totalRAM uint64
}

func startProcessMon(a *agent) {
	m := &procMon{a: a, descs: map[string]string{}, diskNote: map[string]time.Time{}}
	a.every("programs", time.Second, m.poll)
	a.every("screen", time.Second, newScreenMon(a).poll)
	a.ok("programs")
	a.ok("resources")
	a.ok("screen")
}

func (m *procMon) poll() {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		m.a.setStatus("programs", "error", "Could not read the list of programs: "+err.Error())
		return
	}
	defer windows.CloseHandle(snap)
	var e windows.ProcessEntry32
	e.Size = uint32(unsafe.Sizeof(e))
	type entry struct {
		pid, ppid uint32
		name      string
	}
	var list []entry
	for err = windows.Process32First(snap, &e); err == nil; err = windows.Process32Next(snap, &e) {
		list = append(list, entry{e.ProcessID, e.ParentProcessID, windows.UTF16ToString(e.ExeFile[:])})
	}

	seen := make(map[uint32]bool, len(list))
	var started, ended []*procInfo
	batch := map[uint32]*procInfo{}
	procs.RLock()
	for _, en := range list {
		seen[en.pid] = true
		if p, ok := procs.m[en.pid]; ok && p.name == en.name && p.ppid == en.ppid {
			continue
		} else if ok {
			ended = append(ended, p) // the id was reused
		}
		p := &procInfo{pid: en.pid, ppid: en.ppid, name: en.name, lname: strings.ToLower(en.name)}
		batch[en.pid] = p
		started = append(started, p)
	}
	for pid, p := range procs.m {
		if !seen[pid] {
			ended = append(ended, p)
		}
	}
	for _, p := range started {
		if par, ok := batch[p.ppid]; ok {
			p.parent = par.name
		} else if par, ok := procs.m[p.ppid]; ok {
			p.parent = par.name
		}
	}
	procs.RUnlock()
	// Look new processes up before anyone else can see them.
	for _, p := range started {
		m.fill(p)
	}
	procs.Lock()
	for _, p := range ended {
		if cur, ok := procs.m[p.pid]; ok && cur == p {
			delete(procs.m, p.pid)
		}
	}
	for _, p := range started {
		procs.m[p.pid] = p
	}
	procs.Unlock()

	baseline := !m.first
	m.first = true
	for _, p := range started {
		if baseline {
			p.logged = !p.bg && !m.isHelper(p)
			continue
		}
		m.started(p)
	}
	for _, p := range ended {
		if p.logged && m.a.on("programs") {
			ev := pcEv{Event: "ProcessEnd", Cat: "program", App: p.label(), Path: p.path,
				Text: "Closed " + p.label(), Data: map[string]any{"pid": p.pid, "exe": p.name}}
			if !p.start.IsZero() {
				ev.Dur = time.Since(p.start).Milliseconds()
				ev.Text += " after " + humanDur(time.Since(p.start))
			}
			m.a.emit("programs", ev)
		}
	}

	m.tick++
	if m.tick%5 == 0 {
		m.a.safely("resources", m.resources)
	}
}

func (p *procInfo) label() string {
	if p.desc != "" {
		return p.desc
	}
	return strings.TrimSuffix(p.name, ".exe")
}

func (m *procMon) isHelper(p *procInfo) bool {
	return p.parent != "" && strings.EqualFold(p.parent, p.name) && !shells[p.lname]
}

// fill looks up a new process's path, start time and command line.
func (m *procMon) fill(p *procInfo) {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, p.pid)
	if err == nil {
		defer windows.CloseHandle(h)
		var buf [1024]uint16
		n := uint32(len(buf))
		if windows.QueryFullProcessImageName(h, 0, &buf[0], &n) == nil {
			p.path = windows.UTF16ToString(buf[:n])
		}
		var c, x, k, u windows.Filetime
		if windows.GetProcessTimes(h, &c, &x, &k, &u) == nil {
			p.start = time.Unix(0, c.Nanoseconds())
		}
		p.cmd = processCommandLine(h)
	}
	if p.path != "" {
		d, ok := m.descs[p.path]
		if !ok {
			d = fileDescription(p.path)
			m.descs[p.path] = d
		}
		p.desc = d
	}
	lpath := strings.ToLower(p.path)
	win := strings.ToLower(os.Getenv("SystemRoot"))
	if win == "" {
		win = `c:\windows`
	}
	parent := strings.ToLower(p.parent)
	switch {
	case bgNames[p.lname]:
		p.bg = true
	case userWinApps[p.lname]:
	case (parent == "svchost.exe" || parent == "services.exe" || parent == "wmiprvse.exe") && (lpath == "" || strings.HasPrefix(lpath, win)):
		p.bg = true
	case p.pid <= 4:
		p.bg = true
	}
}

func (m *procMon) started(p *procInfo) {
	if m.isHelper(p) || p.ppid == ownPID || !m.a.on("programs") {
		return // PC Activity's own checks (like schtasks) aren't logged
	}
	p.logged = !p.bg
	data := map[string]any{"pid": p.pid, "ppid": p.ppid, "exe": p.name, "parent": p.parent, "cmdline": p.cmd}
	ev := pcEv{Event: "ProcessStart", Cat: "program", App: p.label(), Path: p.path, Bg: p.bg, Data: data}
	text := p.cmd
	if text == "" {
		text = p.path
	}
	if text == "" {
		text = p.name
	}
	ev.Text = text
	if elevatedProcess(p.pid) {
		data["admin"] = true
		ev.Text += "   (as administrator)"
	}
	// Commands typed in Command Prompt (it keeps no history file), and
	// commands other programs hand to cmd /c or powershell -Command.
	parent := strings.ToLower(p.parent)
	par := procByPID(p.ppid)
	// who ran a cmd /c or powershell -Command line, when it wasn't typed
	runBy := ""
	if par != nil && !terminals[par.lname] {
		runBy = par.label()
	}
	switch {
	case parent == "cmd.exe" && p.lname != "conhost.exe" && p.lname != "cmd.exe":
		// Typed in an open Command Prompt window. When the window was opened
		// with cmd /c, its command line is already logged, so this is just
		// the program it runs. Without a readable command line (an admin
		// program, while PC Activity isn't admin) there is nothing to show.
		if par != nil && afterFlag(par.cmd, "/c", "/k") == "" && p.cmd != "" {
			ev.Cat, ev.Event, data["shell"] = "command", "ShellCommand", "Command Prompt"
			ev.App = "Command Prompt"
		}
	case p.lname == "cmd.exe":
		if c := afterFlag(p.cmd, "/c", "/k"); c != "" {
			ev.Cat, ev.Event, ev.App, ev.Text = "command", "ShellCommand", "Command Prompt", c
			data["shell"] = "Command Prompt"
		}
	case p.lname == "powershell.exe" || p.lname == "pwsh.exe":
		if enc := afterFlag(p.cmd, "-encodedcommand", "-enc", "-e", "-ec"); enc != "" {
			if dec := decodePSCommand(enc); dec != "" {
				ev.Cat, ev.Event, ev.App, ev.Text = "command", "ShellCommand", "PowerShell", dec
				ev.Risk = "hidden (encoded) PowerShell command"
				data["encoded"] = true
			}
		} else if c := afterFlag(p.cmd, "-command", "-c"); c != "" {
			ev.Cat, ev.Event, ev.App, ev.Text = "command", "ShellCommand", "PowerShell", c
		}
	}
	if ev.Cat == "command" {
		ev.Bg = false
		if runBy != "" && ev.Event == "ShellCommand" && p.lname != parent {
			ev.Text += "   (run by " + runBy + ")"
			data["by"] = runBy
		}
	}
	m.a.emit("programs", ev)
}

// afterFlag returns what follows one of the flags in a command line.
func afterFlag(cmd string, flags ...string) string {
	fields := splitArgs(cmd)
	for i, f := range fields {
		lf := strings.ToLower(f)
		for _, fl := range flags {
			if lf == fl || (strings.HasPrefix(fl, "-") && lf == "/"+fl[1:]) {
				rest := strings.Join(fields[i+1:], " ")
				return strings.Trim(strings.TrimSpace(rest), `"`)
			}
		}
	}
	return ""
}

func splitArgs(s string) []string {
	var out []string
	var cur strings.Builder
	quoted := false
	for _, r := range s {
		switch {
		case r == '"':
			quoted = !quoted
			cur.WriteRune(r)
		case (r == ' ' || r == '\t') && !quoted:
			if cur.Len() > 0 {
				out = append(out, cur.String())
				cur.Reset()
			}
		default:
			cur.WriteRune(r)
		}
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

func decodePSCommand(enc string) string {
	enc = strings.Fields(enc + " ")[0]
	b, err := base64.StdEncoding.DecodeString(enc)
	if err != nil || len(b) < 2 {
		return ""
	}
	u := make([]uint16, len(b)/2)
	for i := range u {
		u[i] = uint16(b[2*i]) | uint16(b[2*i+1])<<8
	}
	return string(utf16.Decode(u))
}

func processCommandLine(h windows.Handle) string {
	var need uint32
	windows.NtQueryInformationProcess(h, windows.ProcessCommandLineInformation, nil, 0, &need)
	if need == 0 || need > 1<<20 {
		return ""
	}
	buf := make([]byte, need)
	if windows.NtQueryInformationProcess(h, windows.ProcessCommandLineInformation, unsafe.Pointer(&buf[0]), need, &need) != nil {
		return ""
	}
	us := (*windows.NTUnicodeString)(unsafe.Pointer(&buf[0]))
	if us.Buffer == nil || us.Length == 0 {
		return ""
	}
	return string(utf16.Decode(unsafe.Slice(us.Buffer, us.Length/2)))
}

func elevatedProcess(pid uint32) bool {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	var tok windows.Token
	if windows.OpenProcessToken(h, windows.TOKEN_QUERY, &tok) != nil {
		return false
	}
	defer tok.Close()
	return tok.IsElevated()
}

// fileDescription reads the "File description" from a program's version
// info (e.g. "Google Chrome" for chrome.exe).
func fileDescription(path string) string {
	size, err := windows.GetFileVersionInfoSize(path, nil)
	if err != nil || size == 0 || size > 4<<20 {
		return ""
	}
	buf := make([]byte, size)
	if windows.GetFileVersionInfo(path, 0, size, unsafe.Pointer(&buf[0])) != nil {
		return ""
	}
	var tp unsafe.Pointer
	var tl uint32
	langs := []string{"040904b0", "040904e4", "000004b0"}
	if windows.VerQueryValue(unsafe.Pointer(&buf[0]), `\VarFileInfo\Translation`, unsafe.Pointer(&tp), &tl) == nil && tl >= 4 {
		t := unsafe.Slice((*uint16)(tp), 2)
		langs = append([]string{fmt.Sprintf("%04x%04x", t[0], t[1])}, langs...)
	}
	for _, l := range langs {
		var vp unsafe.Pointer
		var vl uint32
		if windows.VerQueryValue(unsafe.Pointer(&buf[0]), `\StringFileInfo\`+l+`\FileDescription`, unsafe.Pointer(&vp), &vl) == nil && vl > 0 {
			if s := strings.TrimSpace(windows.UTF16ToString(unsafe.Slice((*uint16)(vp), vl))); s != "" {
				return s
			}
		}
	}
	return ""
}

func humanDur(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh %dm", int(d.Hours()), int(d.Minutes())%60)
	default:
		return fmt.Sprintf("%dd %dh", int(d.Hours())/24, int(d.Hours())%24)
	}
}

// ---------------------------------------------------------------- resource hogs

type memCounters struct {
	Cb                         uint32
	PageFaultCount             uint32
	PeakWorkingSetSize         uintptr
	WorkingSetSize             uintptr
	QuotaPeakPagedPoolUsage    uintptr
	QuotaPagedPoolUsage        uintptr
	QuotaPeakNonPagedPoolUsage uintptr
	QuotaNonPagedPoolUsage     uintptr
	PagefileUsage              uintptr
	PeakPagefileUsage          uintptr
}

type memStatusEx struct {
	Length               uint32
	MemoryLoad           uint32
	TotalPhys            uint64
	AvailPhys            uint64
	TotalPageFile        uint64
	AvailPageFile        uint64
	TotalVirtual         uint64
	AvailVirtual         uint64
	AvailExtendedVirtual uint64
}

func (m *procMon) resources() {
	if !m.a.on("resources") {
		return
	}
	var ms memStatusEx
	ms.Length = uint32(unsafe.Sizeof(ms))
	procGlobalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&ms)))
	m.totalRAM = ms.TotalPhys
	ncpu := float64(runtime.NumCPU())
	memLimit := uint64(3 << 30)
	if m.totalRAM/10*3 > memLimit {
		memLimit = m.totalRAM / 10 * 3
	}
	type usage struct {
		p   *procInfo
		mem uint64
	}
	var top []usage
	procs.RLock()
	list := make([]*procInfo, 0, len(procs.m))
	for _, p := range procs.m {
		list = append(list, p)
	}
	procs.RUnlock()
	now := time.Now()
	for _, p := range list {
		if p.pid <= 4 {
			continue
		}
		h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, p.pid)
		if err != nil {
			continue
		}
		var c, x, k, u windows.Filetime
		var mc memCounters
		mc.Cb = uint32(unsafe.Sizeof(mc))
		okT := windows.GetProcessTimes(h, &c, &x, &k, &u) == nil
		r, _, _ := procK32GetProcessMemoryInfo.Call(uintptr(h), uintptr(unsafe.Pointer(&mc)), uintptr(mc.Cb))
		windows.CloseHandle(h)
		if okT {
			total := uint64(k.Nanoseconds()+u.Nanoseconds()) / 100
			if !p.cpuAt.IsZero() && total >= p.cpu {
				pct := float64(total-p.cpu) * 100 / (float64(now.Sub(p.cpuAt).Nanoseconds()) / 100) / ncpu
				if pct >= 60 {
					p.cpuHigh++
				} else {
					p.cpuHigh = 0
				}
				if p.cpuHigh >= 3 && now.Sub(p.cpuNoted) > 15*time.Minute {
					p.cpuNoted = now
					m.a.emit("resources", pcEv{Event: "HighCPU", Cat: "resource", App: p.label(), Path: p.path,
						Text: fmt.Sprintf("%s is using %.0f%% of the CPU", p.label(), pct), Data: map[string]any{"pid": p.pid, "cpu": int(pct), "exe": p.name}})
				}
			}
			p.cpu, p.cpuAt = total, now
		}
		if r != 0 {
			mem := uint64(mc.WorkingSetSize)
			top = append(top, usage{p, mem})
			if mem > memLimit && now.Sub(p.memNoted) > 30*time.Minute {
				p.memNoted = now
				m.a.emit("resources", pcEv{Event: "HighMemory", Cat: "resource", App: p.label(), Path: p.path,
					Text: fmt.Sprintf("%s is using %s of memory", p.label(), humanBytes(mem)), Data: map[string]any{"pid": p.pid, "bytes": mem, "exe": p.name}})
			}
		}
	}
	if ms.MemoryLoad >= 92 && now.Sub(m.memNoted) > 30*time.Minute {
		m.memNoted = now
		sort.Slice(top, func(i, j int) bool { return top[i].mem > top[j].mem })
		var names []string
		for i := 0; i < len(top) && i < 3; i++ {
			names = append(names, top[i].p.label()+" "+humanBytes(top[i].mem))
		}
		m.a.emit("resources", pcEv{Event: "LowMemory", Cat: "resource", App: "Memory",
			Text: fmt.Sprintf("Memory is %d%% full — biggest: %s", ms.MemoryLoad, strings.Join(names, ", ")), Data: map[string]any{"load": ms.MemoryLoad}})
	}
	if m.tick%300 == 0 { // every 5 minutes
		m.disks()
	}
}

func (m *procMon) disks() {
	mask, err := windows.GetLogicalDrives()
	if err != nil {
		return
	}
	for i := 0; i < 26; i++ {
		if mask&(1<<i) == 0 {
			continue
		}
		root := string(rune('A'+i)) + `:\`
		p, _ := windows.UTF16PtrFromString(root)
		if windows.GetDriveType(p) != windows.DRIVE_FIXED {
			continue
		}
		var free, total uint64
		if windows.GetDiskFreeSpaceEx(p, &free, &total, nil) != nil || total == 0 {
			continue
		}
		low := free < 2<<30 || (free*10 < total && free < 20<<30)
		if low && time.Since(m.diskNote[root]) > 6*time.Hour {
			m.diskNote[root] = time.Now()
			m.a.emit("resources", pcEv{Event: "DiskAlmostFull", Cat: "resource", App: "Drive " + root[:2],
				Text: fmt.Sprintf("Drive %s is almost full: %s free of %s", root[:2], humanBytes(free), humanBytes(total)),
				Data: map[string]any{"free": free, "total": total}})
		}
	}
}

// ---------------------------------------------------------------- screen time

type screenMon struct {
	a         *agent
	cur       *focusSeg
	awaySince time.Time
	lastTick  time.Time
	descs     map[string]string
}

type focusSeg struct {
	pid     uint32
	exe     string
	app     string
	path    string
	start   time.Time
	titles  map[string]time.Duration
	lastAct time.Time
}

func newScreenMon(a *agent) *screenMon { return &screenMon{a: a, descs: map[string]string{}} }

type lastInputInfo struct {
	Size uint32
	Time uint32
}

const idleAfter = 3 * time.Minute

func (s *screenMon) poll() {
	now := time.Now()
	dt := now.Sub(s.lastTick)
	if s.lastTick.IsZero() || dt > 5*time.Second {
		dt = time.Second
	}
	s.lastTick = now
	if !s.a.on("screen") {
		s.cur = nil
		return
	}
	hwnd := windows.GetForegroundWindow()
	var pid uint32
	if hwnd != 0 {
		windows.GetWindowThreadProcessId(hwnd, &pid)
	}
	idle := idleTime()
	p := procByPID(pid)
	exe := ""
	if p != nil {
		exe = p.lname
	}
	away := sessionLocked.Load() || exe == "lockapp.exe" || hwnd == 0
	if !away && idle >= idleAfter && !isFullscreen(hwnd) {
		away = true
	}
	if away {
		if s.awaySince.IsZero() {
			since := now
			if idle >= idleAfter {
				since = now.Add(-idle)
			}
			s.awaySince = since
			s.end(since, false)
		}
		return
	}
	if !s.awaySince.IsZero() {
		if d := now.Sub(s.awaySince); d >= time.Minute {
			s.a.emit("screen", pcEv{Event: "Away", Cat: "screen", App: "Away", Text: "Away from the PC for " + humanDur(d), Dur: d.Milliseconds(), When: now})
		}
		s.awaySince = time.Time{}
	}
	if p == nil {
		return
	}
	if s.cur != nil && s.cur.pid != pid {
		s.end(now, false)
	}
	if s.cur == nil {
		s.cur = &focusSeg{pid: pid, exe: p.name, app: p.label(), path: p.path, start: now, titles: map[string]time.Duration{}}
	}
	if !s.a.config().NoTitles {
		t := windowTitle(hwnd)
		if t != "" {
			s.cur.titles[t] += dt
		}
	}
	if now.Sub(s.cur.start) >= 10*time.Minute {
		s.end(now, true)
		s.cur = &focusSeg{pid: pid, exe: p.name, app: p.label(), path: p.path, start: now, titles: map[string]time.Duration{}}
	}
}

// end logs the current stretch of using one app.
func (s *screenMon) end(at time.Time, ongoing bool) {
	c := s.cur
	s.cur = nil
	if c == nil {
		return
	}
	d := at.Sub(c.start)
	if d < 3*time.Second {
		return
	}
	type tt struct {
		T string `json:"t"`
		S int    `json:"s"`
	}
	var titles []tt
	for t, td := range c.titles {
		titles = append(titles, tt{t, int(td.Seconds())})
	}
	sort.Slice(titles, func(i, j int) bool { return titles[i].S > titles[j].S })
	if len(titles) > 10 {
		titles = titles[:10]
	}
	text := "Used " + c.app + " for " + humanDur(d)
	var names []string
	for i := 0; i < len(titles) && i < 3; i++ {
		names = append(names, titles[i].T)
	}
	if len(names) > 0 {
		text += " — " + strings.Join(names, " · ")
	}
	data := map[string]any{"exe": c.exe, "from": c.start.UTC().Format(time.RFC3339)}
	if len(titles) > 0 {
		data["titles"] = titles
	}
	if ongoing {
		data["ongoing"] = true
	}
	s.a.emit("screen", pcEv{Event: "AppUsed", Cat: "screen", App: c.app, Path: c.path, Text: text, Dur: d.Milliseconds(), When: at, Data: data})
}

func idleTime() time.Duration {
	li := lastInputInfo{Size: 8}
	if r, _, _ := procGetLastInputInfo.Call(uintptr(unsafe.Pointer(&li))); r == 0 {
		return 0
	}
	now, _, _ := procGetTickCount.Call()
	return time.Duration(uint32(now)-li.Time) * time.Millisecond
}

func windowTitle(hwnd windows.HWND) string {
	var buf [512]uint16
	n, _, _ := procGetWindowTextW.Call(uintptr(hwnd), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	t := strings.TrimSpace(windows.UTF16ToString(buf[:n]))
	lt := strings.ToLower(t)
	if strings.Contains(lt, "inprivate") || strings.Contains(lt, "incognito") || strings.Contains(lt, "private browsing") {
		return "(private window)"
	}
	return t
}

type rect struct{ Left, Top, Right, Bottom int32 }

type monitorInfo struct {
	Size    uint32
	Monitor rect
	Work    rect
	Flags   uint32
}

// isFullscreen: watching a video full screen isn't being away.
func isFullscreen(hwnd windows.HWND) bool {
	if hwnd == 0 {
		return false
	}
	var r rect
	if ok, _, _ := procGetWindowRect.Call(uintptr(hwnd), uintptr(unsafe.Pointer(&r))); ok == 0 {
		return false
	}
	mon, _, _ := procMonitorFromWindow.Call(uintptr(hwnd), 2)
	mi := monitorInfo{Size: uint32(unsafe.Sizeof(monitorInfo{}))}
	if ok, _, _ := procGetMonitorInfoW.Call(mon, uintptr(unsafe.Pointer(&mi))); ok == 0 {
		return false
	}
	return r.Left <= mi.Monitor.Left && r.Top <= mi.Monitor.Top && r.Right >= mi.Monitor.Right && r.Bottom >= mi.Monitor.Bottom
}
