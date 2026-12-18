//go:build windows

package main

// Events from Windows' own event logs: Windows Update and driver installs,
// services installed, program crashes and hangs, restarts and shutdowns,
// sleep and wake reasons, Windows Defender detections and setting changes,
// and (with admin rights) failed sign-ins and account changes.
//
// Events that happened while PC Activity was not running (for example the
// last shutdown and this boot) are picked up when it starts.

import (
	"encoding/xml"
	"errors"
	"fmt"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	procEvtSubscribe             = modWevtapi.NewProc("EvtSubscribe")
	procEvtNext                  = modWevtapi.NewProc("EvtNext")
	procEvtRender                = modWevtapi.NewProc("EvtRender")
	procEvtClose                 = modWevtapi.NewProc("EvtClose")
	procEvtOpenPublisherMetadata = modWevtapi.NewProc("EvtOpenPublisherMetadata")
	procEvtFormatMessage         = modWevtapi.NewProc("EvtFormatMessage")
)

type evtRecord struct {
	Provider string
	ID       int
	Time     time.Time
	Record   uint64
	Channel  string
	Data     map[string]string // EventData by name ("0", "1", ... when unnamed)
	Message  string            // the event's text as Event Viewer shows it
}

type evtSub struct {
	mon       string
	channel   string
	providers map[string][]int // provider -> event ids
	what      string
	handle    func(r evtRecord) *pcEv
}

func startEventLogMons(a *agent) {
	quit, _ := windows.CreateEvent(nil, 1, 0, nil)
	go func() {
		<-a.quitCh
		windows.SetEvent(quit)
	}()
	for _, s := range evtSubs() {
		s := s
		go a.subscribe(s, quit)
	}
}

func evtSubs() []evtSub {
	return []evtSub{
		{mon: "devices", channel: "System", what: "restarts and sleep", providers: map[string][]int{
			"EventLog": {6005, 6006, 6008}, "Microsoft-Windows-Kernel-Power": {41, 42}, "User32": {1074},
			"Microsoft-Windows-Power-Troubleshooter": {1}, "Microsoft-Windows-Kernel-General": {12, 13},
		}, handle: powerEvent},
		{mon: "installs", channel: "System", what: "updates and drivers", providers: map[string][]int{
			"Microsoft-Windows-WindowsUpdateClient": {19, 20}, "Microsoft-Windows-UserPnp": {20001, 20003},
		}, handle: installEvent},
		{mon: "startup", channel: "System", what: "services", providers: map[string][]int{
			"Service Control Manager": {7045, 7040},
		}, handle: serviceEvent},
		{mon: "security", channel: "System", what: "event log clearing", providers: map[string][]int{
			"Microsoft-Windows-Eventlog": {104},
		}, handle: securityEvent},
		{mon: "programs", channel: "Application", what: "crashes", providers: map[string][]int{
			"Application Error": {1000}, "Application Hang": {1002},
		}, handle: crashEvent},
		{mon: "security", channel: "Microsoft-Windows-Windows Defender/Operational", what: "Windows Defender", providers: map[string][]int{
			"Microsoft-Windows-Windows Defender": {1006, 1015, 1116, 1117, 1118, 1119, 5001, 5007, 5010, 5012},
		}, handle: defenderEvent},
		{mon: "security", channel: "Security", what: "sign-ins and accounts", providers: map[string][]int{
			"Microsoft-Windows-Security-Auditing": {4625, 4720, 4726, 4732, 4740}, "Microsoft-Windows-Eventlog": {1102},
		}, handle: securityEvent},
		{mon: "startup", channel: "Microsoft-Windows-TaskScheduler/Operational", what: "scheduled tasks", providers: map[string][]int{
			"Microsoft-Windows-TaskScheduler": {106, 140, 141},
		}, handle: taskEvent},
	}
}

func (s evtSub) query(since time.Time, minRecord uint64) string {
	var parts []string
	for p, ids := range s.providers {
		var idq []string
		for _, id := range ids {
			idq = append(idq, "EventID="+strconv.Itoa(id))
		}
		parts = append(parts, fmt.Sprintf("(Provider[@Name='%s'] and (%s))", p, strings.Join(idq, " or ")))
	}
	q := "(" + strings.Join(parts, " or ") + ")"
	if !since.IsZero() {
		q += fmt.Sprintf(" and TimeCreated[@SystemTime>='%s']", since.UTC().Format("2006-01-02T15:04:05.000Z"))
	}
	return "*[System[" + q + "]]"
}

const (
	evtSubscribeToFutureEvents      = 1
	evtSubscribeStartAtOldestRecord = 2
	errNoMoreItems                  = 259
	errInsufficientBuffer           = 122
	errEvtChannelNotFound           = 15007
	errEvtInvalidQuery              = 15001
)

func (a *agent) subscribe(s evtSub, quit windows.Handle) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer func() {
		if r := recover(); r != nil {
			a.setStatus(s.mon, "error", fmt.Sprintf("reading %s stopped after an internal error: %v", s.what, r))
		}
	}()
	if procEvtSubscribe.Find() != nil {
		return
	}
	// Catch up on what happened since we last ran (at most a week back).
	key := s.channel + "|" + s.what
	a.state.mu.Lock()
	since := a.state.LastAlive
	lastRec := a.state.EvtRecord[key]
	a.state.mu.Unlock()
	if since.IsZero() || time.Since(since) > 7*24*time.Hour {
		since = time.Now().Add(-6 * time.Hour)
	}
	signal, _ := windows.CreateEvent(nil, 1, 1, nil)
	defer windows.CloseHandle(signal)
	ch, _ := windows.UTF16PtrFromString(s.channel)
	q, _ := windows.UTF16PtrFromString(s.query(since.Add(-time.Minute), lastRec))
	sub, _, err := procEvtSubscribe.Call(0, uintptr(signal), uintptr(unsafe.Pointer(ch)), uintptr(unsafe.Pointer(q)), 0, 0, 0, evtSubscribeStartAtOldestRecord)
	if sub == 0 {
		var en windows.Errno
		if errors.As(err, &en) {
			switch en {
			case windows.ERROR_ACCESS_DENIED:
				a.limit(s.mon, "Reading "+s.what+" needs admin.")
				return
			case errEvtChannelNotFound:
				return // this log doesn't exist on this PC (or is turned off)
			}
		}
		a.limit(s.mon, fmt.Sprintf("Can't read %s (%v).", s.what, err))
		return
	}
	defer procEvtClose.Call(sub)
	startedAt := time.Now()
	handles := make([]uintptr, 16)
	for {
		r, _ := windows.WaitForMultipleObjects([]windows.Handle{signal, quit}, false, windows.INFINITE)
		if r == windows.WAIT_OBJECT_0+1 {
			return
		}
		for {
			var got uint32
			ok, _, err := procEvtNext.Call(sub, uintptr(len(handles)), uintptr(unsafe.Pointer(&handles[0])), 0, 0, uintptr(unsafe.Pointer(&got)))
			if ok == 0 {
				if en, isErrno := err.(windows.Errno); isErrno && en != errNoMoreItems && en != 0 {
					a.limit(s.mon, fmt.Sprintf("Reading %s failed (%v).", s.what, err))
				}
				break
			}
			for i := uint32(0); i < got; i++ {
				rec, rerr := renderEvent(handles[i])
				procEvtClose.Call(handles[i])
				if rerr != nil || (lastRec != 0 && rec.Record <= lastRec) {
					continue
				}
				lastRec = rec.Record
				a.state.mu.Lock()
				a.state.EvtRecord[key] = rec.Record
				a.state.mu.Unlock()
				if ev := s.handle(rec); ev != nil {
					ev.When = rec.Time
					ev.Late = rec.Time.Before(startedAt.Add(-time.Minute))
					ev.Data = withField(ev.Data, "eventId", rec.ID)
					ev.Data["provider"] = rec.Provider
					if rec.Message != "" {
						ev.Data["message"] = oneLine(rec.Message, 2000)
					}
					a.emit(s.mon, *ev)
				}
			}
		}
		windows.ResetEvent(signal)
	}
}

type evtXML struct {
	System struct {
		Provider struct {
			Name string `xml:"Name,attr"`
		} `xml:"Provider"`
		EventID     int `xml:"EventID"`
		TimeCreated struct {
			SystemTime string `xml:"SystemTime,attr"`
		} `xml:"TimeCreated"`
		EventRecordID uint64 `xml:"EventRecordID"`
		Channel       string `xml:"Channel"`
	} `xml:"System"`
	EventData struct {
		Data []struct {
			Name  string `xml:"Name,attr"`
			Value string `xml:",chardata"`
		} `xml:"Data"`
	} `xml:"EventData"`
}

func renderEvent(h uintptr) (evtRecord, error) {
	var used, props uint32
	procEvtRender.Call(0, h, 1, 0, 0, uintptr(unsafe.Pointer(&used)), uintptr(unsafe.Pointer(&props))) // EvtRenderEventXml
	if used == 0 {
		return evtRecord{}, errors.New("empty event")
	}
	buf := make([]uint16, used/2+1)
	if ok, _, err := procEvtRender.Call(0, h, 1, uintptr(used), uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&used)), uintptr(unsafe.Pointer(&props))); ok == 0 {
		return evtRecord{}, err
	}
	var x evtXML
	if err := xml.Unmarshal([]byte(windows.UTF16ToString(buf)), &x); err != nil {
		return evtRecord{}, err
	}
	rec := evtRecord{Provider: x.System.Provider.Name, ID: x.System.EventID, Record: x.System.EventRecordID, Channel: x.System.Channel, Data: map[string]string{}}
	rec.Time, _ = time.Parse(time.RFC3339Nano, x.System.TimeCreated.SystemTime)
	if rec.Time.IsZero() {
		rec.Time = time.Now()
	}
	for i, d := range x.EventData.Data {
		k := d.Name
		if k == "" {
			k = strconv.Itoa(i)
		}
		rec.Data[k] = strings.TrimSpace(d.Value)
	}
	rec.Message = formatMessage(rec.Provider, h)
	return rec, nil
}

var publishers = struct {
	sync.Mutex
	m map[string]uintptr
}{m: map[string]uintptr{}}

// formatMessage gets the event's full text in the PC's language.
func formatMessage(provider string, h uintptr) string {
	publishers.Lock()
	md, ok := publishers.m[provider]
	if !ok {
		p, _ := windows.UTF16PtrFromString(provider)
		md, _, _ = procEvtOpenPublisherMetadata.Call(0, uintptr(unsafe.Pointer(p)), 0, 0, 0)
		publishers.m[provider] = md
	}
	publishers.Unlock()
	if md == 0 {
		return ""
	}
	var used uint32
	procEvtFormatMessage.Call(md, h, 0, 0, 0, 1, 0, 0, uintptr(unsafe.Pointer(&used))) // EvtFormatMessageEvent
	if used == 0 || used > 1<<16 {
		return ""
	}
	buf := make([]uint16, used)
	if ok, _, _ := procEvtFormatMessage.Call(md, h, 0, 0, 0, 1, uintptr(used), uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&used))); ok == 0 {
		return ""
	}
	return strings.TrimSpace(windows.UTF16ToString(buf))
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexAny(s, "\r\n"); i > 0 {
		s = s[:i]
	}
	return oneLine(s, 300)
}

// ---------------------------------------------------------------- handlers

func powerEvent(r evtRecord) *pcEv {
	ev := &pcEv{Cat: "power", App: "Windows"}
	switch {
	case r.Provider == "EventLog" && r.ID == 6005:
		ev.Event, ev.Text = "Boot", "Windows started"
	case r.Provider == "EventLog" && r.ID == 6006:
		ev.Event, ev.Text = "Shutdown", "Windows shut down"
	case r.Provider == "EventLog" && r.ID == 6008:
		ev.Event, ev.Text, ev.Risk = "UnexpectedShutdown", "The last shutdown was unexpected (crash or power loss)", "unexpected shutdown"
	case r.ID == 41:
		ev.Event, ev.Text, ev.Risk = "UnexpectedRestart", "Restarted without shutting down cleanly (crash, freeze or power loss)", "unexpected restart"
	case r.ID == 42:
		return nil // sleep is logged live from Windows' broadcast
	case r.Provider == "User32" && r.ID == 1074:
		proc := firstNonEmpty(r.Data["param1"], r.Data["0"])
		kind := firstNonEmpty(r.Data["param5"], r.Data["4"])
		reason := firstNonEmpty(r.Data["param3"], r.Data["2"])
		ev.Event, ev.Text = "ShutdownRequested", fmt.Sprintf("%s requested by %s", firstNonEmpty(kind, "Shutdown"), shortProc(proc))
		if reason != "" {
			ev.Text += ": " + reason
		}
	case r.ID == 1 && strings.Contains(r.Provider, "Power-Troubleshooter"):
		src := r.Data["WakeSourceText"]
		ev.Event, ev.Text = "WakeReason", "Woke from sleep"
		if src != "" && src != "Unknown" {
			ev.Text += " — woken by " + src
		}
	case r.Provider == "Microsoft-Windows-Kernel-General" && r.ID == 12:
		ev.Event, ev.Text, ev.Bg = "OSStart", "Windows is starting", true
	case r.Provider == "Microsoft-Windows-Kernel-General" && r.ID == 13:
		ev.Event, ev.Text, ev.Bg = "OSStop", "Windows is shutting down", true
	default:
		return nil
	}
	return ev
}

func shortProc(p string) string {
	if p == "" {
		return "Windows"
	}
	if i := strings.Index(p, " ("); i > 0 {
		p = p[:i]
	}
	if i := strings.LastIndexAny(p, `\/`); i >= 0 {
		p = p[i+1:]
	}
	return p
}

func installEvent(r evtRecord) *pcEv {
	switch r.ID {
	case 19:
		t := firstNonEmpty(r.Data["updateTitle"], firstLine(r.Message))
		return &pcEv{Event: "WindowsUpdate", Cat: "install", App: "Windows Update", Text: "Windows Update installed: " + t}
	case 20:
		t := firstNonEmpty(r.Data["updateTitle"], firstLine(r.Message))
		return &pcEv{Event: "WindowsUpdateFailed", Cat: "install", App: "Windows Update", Text: "Windows Update failed: " + t, Data: map[string]any{"error": r.Data["errorCode"]}}
	case 20001, 20003:
		dev := firstNonEmpty(r.Data["DeviceInstanceID"], r.Data["0"])
		drv := firstNonEmpty(r.Data["DriverDescription"], r.Data["2"], r.Data["1"])
		text := "Driver installed"
		if r.ID == 20003 {
			text = "Driver service added"
		}
		if drv != "" {
			text += ": " + drv
		} else if m := firstLine(r.Message); m != "" {
			text = m
		}
		return &pcEv{Event: "DriverInstalled", Cat: "install", App: "Drivers", Text: text, Data: map[string]any{"device": dev}}
	}
	return nil
}

func serviceEvent(r evtRecord) *pcEv {
	switch r.ID {
	case 7045:
		name := firstNonEmpty(r.Data["ServiceName"], r.Data["0"])
		path := firstNonEmpty(r.Data["ImagePath"], r.Data["1"])
		ev := &pcEv{Event: "ServiceInstalled", Cat: "startup", App: "Services", Text: fmt.Sprintf("New service installed: %s → %s", name, path),
			Risk: "a new background service", Data: map[string]any{"service": name, "image": path, "startType": firstNonEmpty(r.Data["StartType"], r.Data["3"]), "account": firstNonEmpty(r.Data["AccountName"], r.Data["4"])}}
		if strings.Contains(strings.ToLower(firstNonEmpty(r.Data["ServiceType"], r.Data["2"])), "driver") {
			ev.Text = fmt.Sprintf("New driver installed: %s → %s", name, path)
		}
		return ev
	case 7040:
		name := firstNonEmpty(r.Data["param1"], r.Data["0"])
		from := firstNonEmpty(r.Data["param2"], r.Data["1"])
		to := firstNonEmpty(r.Data["param3"], r.Data["2"])
		if strings.Contains(strings.ToLower(name), "background intelligent transfer") {
			return nil // Windows flips this one all the time
		}
		return &pcEv{Event: "ServiceStartChanged", Cat: "startup", App: "Services", Text: fmt.Sprintf("Service %s changed from %s to %s", name, from, to), Bg: true}
	}
	return nil
}

func crashEvent(r evtRecord) *pcEv {
	app := firstNonEmpty(r.Data["AppName"], r.Data["0"])
	switch r.ID {
	case 1000:
		mod := firstNonEmpty(r.Data["ModuleName"], r.Data["3"])
		text := app + " crashed"
		if mod != "" && !strings.EqualFold(mod, app) {
			text += " (in " + mod + ")"
		}
		return &pcEv{Event: "Crashed", Cat: "error", App: strings.TrimSuffix(app, ".exe"), Text: text, Data: map[string]any{"exe": app, "module": mod, "code": firstNonEmpty(r.Data["ExceptionCode"], r.Data["6"])}}
	case 1002:
		return &pcEv{Event: "Hung", Cat: "error", App: strings.TrimSuffix(app, ".exe"), Text: app + " stopped responding and was closed", Data: map[string]any{"exe": app}}
	}
	return nil
}

func defenderEvent(r evtRecord) *pcEv {
	threat := r.Data["Threat Name"]
	path := r.Data["Path"]
	action := r.Data["Action Name"]
	ev := &pcEv{Cat: "security", App: "Windows Defender", Data: map[string]any{"threat": threat, "path": path, "action": action, "severity": r.Data["Severity Name"]}}
	switch r.ID {
	case 1116, 1006, 1015:
		ev.Event, ev.Text, ev.Risk = "ThreatFound", fmt.Sprintf("Defender found %s in %s", firstNonEmpty(threat, "a threat"), firstNonEmpty(path, "a file")), "malware detected"
	case 1117:
		ev.Event, ev.Text = "ThreatHandled", fmt.Sprintf("Defender handled %s: %s", firstNonEmpty(threat, "a threat"), firstNonEmpty(action, "action taken"))
	case 1118, 1119:
		ev.Event, ev.Text, ev.Risk = "ThreatActionFailed", fmt.Sprintf("Defender could not remove %s", firstNonEmpty(threat, "a threat")), "malware not removed"
	case 5001:
		ev.Event, ev.Text, ev.Risk = "RealtimeOff", "Defender real-time protection was turned off", "antivirus turned off"
	case 5010, 5012:
		ev.Event, ev.Text, ev.Risk = "ScanningOff", "Defender scanning was turned off", "antivirus scanning turned off"
	case 5007:
		oldV, newV := r.Data["Old Value"], r.Data["New Value"]
		ev.Event, ev.Text = "DefenderSettingChanged", "Defender setting changed: "+oneLine(firstNonEmpty(newV, oldV), 200)
		if strings.Contains(strings.ToLower(newV), `\exclusions\`) {
			ev.Risk = "something was excluded from virus scans"
		}
		ev.Data["old"], ev.Data["new"] = oldV, newV
	default:
		return nil
	}
	return ev
}

func securityEvent(r evtRecord) *pcEv {
	ev := &pcEv{Cat: "security", App: "Accounts"}
	user := firstNonEmpty(r.Data["TargetUserName"], r.Data["SubjectUserName"])
	switch {
	case r.ID == 4625:
		ev.Event = "SignInFailed"
		ev.Text = "Failed sign-in for " + firstNonEmpty(user, "an account")
		if ip := r.Data["IpAddress"]; ip != "" && ip != "-" && ip != "127.0.0.1" && ip != "::1" {
			ev.Text += " from " + ip
			ev.Risk = "failed sign-in from the network"
		}
		ev.Data = map[string]any{"user": user, "ip": r.Data["IpAddress"], "logonType": r.Data["LogonType"]}
	case r.ID == 4720:
		ev.Event, ev.Text, ev.Risk = "AccountCreated", "New user account created: "+user, "new user account"
	case r.ID == 4726:
		ev.Event, ev.Text = "AccountDeleted", "User account deleted: "+user
	case r.ID == 4732:
		member := firstNonEmpty(r.Data["MemberName"], r.Data["MemberSid"])
		ev.Event, ev.Text = "AddedToGroup", fmt.Sprintf("%s added to the %s group", member, user)
		if strings.Contains(strings.ToLower(user), "admin") {
			ev.Risk = "someone got admin rights"
		}
	case r.ID == 4740:
		ev.Event, ev.Text, ev.Risk = "AccountLocked", "Account locked after too many wrong passwords: "+user, "account locked out"
	case r.ID == 1102 || r.ID == 104:
		ev.Event, ev.Text, ev.Risk = "LogCleared", "A Windows event log was cleared", "event log cleared"
	default:
		return nil
	}
	return ev
}

func taskEvent(r evtRecord) *pcEv {
	name := firstNonEmpty(r.Data["TaskName"], r.Data["0"])
	if strings.HasPrefix(strings.ToLower(name), `\microsoft\`) {
		return nil
	}
	switch r.ID {
	case 106:
		return &pcEv{Event: "TaskRegistered", Cat: "startup", App: "Scheduled tasks", Text: "Scheduled task registered: " + name, Risk: "runs automatically on a schedule", Bg: strings.EqualFold(name, `\`+appName)}
	case 140:
		return &pcEv{Event: "TaskUpdated", Cat: "startup", App: "Scheduled tasks", Text: "Scheduled task changed: " + name}
	case 141:
		return &pcEv{Event: "TaskDeleted", Cat: "startup", App: "Scheduled tasks", Text: "Scheduled task deleted: " + name}
	}
	return nil
}
