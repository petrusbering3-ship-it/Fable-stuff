package main

// The agent: the long-running part of PC Activity. It runs the monitors,
// writes their events to the log, serves the dashboard, and makes sure only
// one copy runs at a time (a second launch just opens the dashboard).

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

// ---------------------------------------------------------------- monitors & config

type monitorDef struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Desc  string `json:"desc"`
}

var monitorDefs = []monitorDef{
	{"commands", "Terminal commands", "Commands typed in PowerShell, Command Prompt, Git Bash and WSL"},
	{"programs", "Programs", "Every program started and closed, and programs that crash or hang"},
	{"settings", "Windows settings", "Theme, display, sound, mouse, keyboard, region, default apps, privacy, notifications, environment variables, power plan"},
	{"configs", "Config files", "VS Code, Git, SSH, npm, PowerShell profile, Windows Terminal, the hosts file and Claude Code, with exactly what changed"},
	{"installs", "Installs & updates", "Apps and Store apps installed, updated or removed, Windows Updates and drivers"},
	{"startup", "Startup & background", "Startup programs, scheduled tasks and services: catches software that adds itself"},
	{"files", "Files & downloads", "Files created, changed, renamed or deleted in the folders you choose, and every download with the site it came from"},
	{"network", "Network", "Wi-Fi and VPN connections, IP changes, and which programs connect where"},
	{"devices", "Devices & power", "USB devices, drives, screens, camera and microphone use, lock/unlock, sleep/wake, sign-in, restarts, battery"},
	{"screen", "Screen time", "Which app is in front and for how long"},
	{"security", "Security", "Windows Defender detections, firewall and security changes, failed sign-ins (some need admin)"},
	{"resources", "Resource hogs", "Programs using lots of CPU or memory, low memory and nearly full disks"},
}

type pcConfig struct {
	ExtraLogs   []string        `json:"extraLogs,omitempty"`
	Off         map[string]bool `json:"off,omitempty"`        // monitors switched off
	Folders     []string        `json:"folders,omitempty"`    // watched folders
	FoldersSet  bool            `json:"foldersSet,omitempty"` // false: use the default folders
	NoTitles    bool            `json:"noTitles,omitempty"`   // screen time without window titles
	ConfigFiles []string        `json:"configFiles,omitempty"`
	Paused      bool            `json:"paused,omitempty"`
}

type monStatus struct {
	State string `json:"state"` // ok, limited, error, unavailable
	Msg   string `json:"msg,omitempty"`
}

// pcEv is one event from a monitor.
type pcEv struct {
	Event string // e.g. ProcessStart, SettingChanged
	Cat   string // dashboard category: command, program, setting, config, install, startup, file, download, network, device, power, screen, security, resource, app
	Text  string // one-line summary
	App   string // program or area it is about
	Path  string
	Risk  string // why it might be risky, if it is
	Dur   int64  // milliseconds
	Bg    bool   // background noise, hidden by default
	Late  bool   // happened while PC Activity was not running
	When  time.Time
	Data  map[string]any
}

type agent struct {
	mu       sync.Mutex
	cfg      pcConfig
	status   map[string]monStatus
	w        *logWriter
	elevated bool
	started  time.Time
	url      string
	watchers []func() // called after a settings change
	state    *agentState
	quitCh   chan struct{}
	quitOnce sync.Once
}

func newAgent() *agent {
	a := &agent{
		cfg:     loadConfig(),
		status:  map[string]monStatus{},
		w:       newLogWriter(globalLogPath()),
		started: time.Now(),
		state:   loadState(),
		quitCh:  make(chan struct{}),
	}
	a.elevated = isElevated()
	return a
}

func (a *agent) config() pcConfig {
	a.mu.Lock()
	defer a.mu.Unlock()
	c := a.cfg
	c.Off = map[string]bool{}
	for k, v := range a.cfg.Off {
		c.Off[k] = v
	}
	c.Folders = append([]string(nil), a.cfg.Folders...)
	c.ConfigFiles = append([]string(nil), a.cfg.ConfigFiles...)
	return c
}

// update changes the settings, saves them and tells the monitors.
func (a *agent) update(fn func(c *pcConfig)) {
	a.mu.Lock()
	fn(&a.cfg)
	c := a.cfg
	ws := append([]func(){}, a.watchers...)
	a.mu.Unlock()
	saveConfig(c)
	for _, w := range ws {
		go w()
	}
}

// onConfigChange registers fn to run after every settings change.
func (a *agent) onConfigChange(fn func()) {
	a.mu.Lock()
	a.watchers = append(a.watchers, fn)
	a.mu.Unlock()
}

// on reports whether a monitor should log right now.
func (a *agent) on(mon string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return !a.cfg.Paused && (mon == "" || !a.cfg.Off[mon])
}

func (a *agent) setStatus(mon, state, msg string) {
	a.mu.Lock()
	a.status[mon] = monStatus{state, msg}
	a.mu.Unlock()
}

// limit marks a monitor as partly working (for example, a part needs admin)
// without hiding an error it already reported.
func (a *agent) limit(mon, msg string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	st := a.status[mon]
	if st.State == "error" {
		return
	}
	if st.State == "limited" && st.Msg != "" && !strings.Contains(st.Msg, msg) {
		msg = st.Msg + " " + msg
	}
	a.status[mon] = monStatus{"limited", msg}
}

func (a *agent) ok(mon string) {
	a.mu.Lock()
	if _, seen := a.status[mon]; !seen {
		a.status[mon] = monStatus{State: "ok"}
	}
	a.mu.Unlock()
}

func (a *agent) emit(mon string, e pcEv) {
	if !a.on(mon) {
		return
	}
	m := map[string]any{"src": "pc", "event": e.Event, "cat": e.Cat, "text": e.Text}
	if mon != "" {
		m["mon"] = mon
	}
	if e.App != "" {
		m["app"] = e.App
	}
	if e.Path != "" {
		m["path"] = e.Path
	}
	if e.Risk != "" {
		m["risk"] = e.Risk
	}
	if e.Dur > 0 {
		m["dur_ms"] = e.Dur
	}
	if e.Bg {
		m["bg"] = true
	}
	if e.Late {
		m["late"] = true
	}
	for k, v := range e.Data {
		if _, taken := m[k]; !taken && v != nil && v != "" {
			m[k] = v
		}
	}
	ts := e.When
	if ts.IsZero() {
		ts = time.Now()
	}
	a.w.write(ts, m)
}

func (a *agent) quit() {
	a.quitOnce.Do(func() { close(a.quitCh) })
}

// every runs fn on a timer until the agent quits. Panics in a monitor are
// caught and reported so one broken monitor never takes the rest down.
func (a *agent) every(mon string, d time.Duration, fn func()) {
	go func() {
		t := time.NewTicker(d)
		defer t.Stop()
		for {
			a.safely(mon, fn)
			select {
			case <-t.C:
			case <-a.quitCh:
				return
			}
		}
	}()
}

func (a *agent) safely(mon string, fn func()) {
	defer func() {
		if r := recover(); r != nil {
			a.setStatus(mon, "error", fmt.Sprintf("stopped after an internal error: %v", r))
		}
	}()
	fn()
}

// ---------------------------------------------------------------- log writer

// logWriter batches events and appends them to the log. The file is opened
// per batch (not kept open) so Claude Code's hooks can append to it too.
type logWriter struct {
	path string
	ch   chan []byte
	done chan struct{}
}

func newLogWriter(path string) *logWriter {
	w := &logWriter{path: path, ch: make(chan []byte, 8192), done: make(chan struct{})}
	go w.loop()
	return w
}

func (w *logWriter) write(ts time.Time, data any) {
	b, err := json.Marshal(data)
	if err != nil {
		return
	}
	line := []byte(fmt.Sprintf(`{"ts":%q,"data":%s}`+"\n", ts.Format(time.RFC3339Nano), b))
	defer func() { recover() }() // writing after close
	select {
	case w.ch <- line:
	default: // the disk can't keep up: drop rather than block a monitor
	}
}

func (w *logWriter) loop() {
	defer close(w.done)
	for line := range w.ch {
		buf := append([]byte(nil), line...)
	more:
		for len(buf) < 1<<20 {
			select {
			case l, ok := <-w.ch:
				if !ok {
					break more
				}
				buf = append(buf, l...)
			default:
				break more
			}
		}
		appendLog(w.path, buf)
		time.Sleep(100 * time.Millisecond)
	}
}

func (w *logWriter) close() {
	defer func() { recover() }()
	close(w.ch)
	select {
	case <-w.done:
	case <-time.After(3 * time.Second):
	}
}

// ---------------------------------------------------------------- saved state

// agentState survives restarts: when the agent was last alive (to pick up
// Windows events that happened while it was off) and which event-log records
// were already logged.
type agentState struct {
	mu        sync.Mutex
	LastAlive time.Time         `json:"lastAlive"`
	EvtRecord map[string]uint64 `json:"evtRecord"`
	Seen      map[string]string `json:"seen,omitempty"` // small per-monitor memory
}

func statePath() string { return filepath.Join(dataDir(), "state.json") }

func loadState() *agentState {
	s := &agentState{}
	if b, err := os.ReadFile(statePath()); err == nil {
		json.Unmarshal(b, s)
	}
	if s.EvtRecord == nil {
		s.EvtRecord = map[string]uint64{}
	}
	if s.Seen == nil {
		s.Seen = map[string]string{}
	}
	return s
}

func (s *agentState) save(alive bool) {
	s.mu.Lock()
	if alive {
		s.LastAlive = time.Now()
	}
	b, _ := json.MarshalIndent(s, "", "  ")
	s.mu.Unlock()
	p := statePath()
	os.MkdirAll(filepath.Dir(p), 0o755)
	if os.WriteFile(p+".tmp", b, 0o600) == nil {
		os.Rename(p+".tmp", p)
	}
}

// ---------------------------------------------------------------- running copy

type agentInfo struct {
	Addr     string `json:"addr"`
	Token    string `json:"token"`
	PID      int    `json:"pid"`
	Elevated bool   `json:"elevated"`
}

func (i agentInfo) url() string { return fmt.Sprintf("http://%s/#t=%s", i.Addr, i.Token) }

func agentInfoPath() string { return filepath.Join(dataDir(), "agent.json") }

var pingClient = &http.Client{Timeout: 2 * time.Second}

// runningAgent returns the copy of PC Activity that is already running, if any.
func runningAgent() *agentInfo {
	b, err := os.ReadFile(agentInfoPath())
	if err != nil {
		return nil
	}
	var info agentInfo
	if json.Unmarshal(b, &info) != nil || info.Addr == "" {
		return nil
	}
	req, _ := http.NewRequest("GET", "http://"+info.Addr+"/api/ping", nil)
	req.Header.Set("X-Token", info.Token)
	resp, err := pingClient.Do(req)
	if err != nil {
		return nil
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil
	}
	return &info
}

// stopRunningAgent asks a running copy to quit and waits for it to go.
func stopRunningAgent() {
	info := runningAgent()
	if info == nil {
		return
	}
	req, _ := http.NewRequest("POST", "http://"+info.Addr+"/api/quit", nil)
	req.Header.Set("X-Token", info.Token)
	if resp, err := pingClient.Do(req); err == nil {
		resp.Body.Close()
	}
	for i := 0; i < 40 && runningAgent() != nil; i++ {
		time.Sleep(250 * time.Millisecond)
	}
	time.Sleep(500 * time.Millisecond) // let it release the port and lock
}

// loadToken keeps the token across restarts, so an open dashboard window keeps
// working when the agent restarts (for example as administrator).
func loadToken() string {
	p := filepath.Join(dataDir(), "token")
	if b, err := os.ReadFile(p); err == nil {
		if t := strings.TrimSpace(string(b)); len(t) == 32 {
			return t
		}
	}
	b := make([]byte, 16)
	rand.Read(b)
	t := hex.EncodeToString(b)
	os.MkdirAll(dataDir(), 0o755)
	os.WriteFile(p, []byte(t), 0o600)
	return t
}

// ---------------------------------------------------------------- startup

func runApp(o options) {
	if o.takeover {
		stopRunningAgent()
	} else if info := runningAgent(); info != nil {
		if !o.background || o.open {
			showDashboard(info.url())
		}
		return
	}

	release, ok := singleInstance()
	if !ok {
		// Another copy is starting right now: use it.
		for i := 0; i < 40; i++ {
			time.Sleep(250 * time.Millisecond)
			if info := runningAgent(); info != nil {
				if !o.background || o.open {
					showDashboard(info.url())
				}
				return
			}
		}
		fatal(appTitle + " is already running.")
	}
	defer release()

	a := newAgent()
	sv := startServer(a, o)
	a.url = fmt.Sprintf("http://%s/#t=%s", sv.addr, sv.token)
	info, _ := json.Marshal(agentInfo{Addr: sv.addr, Token: sv.token, PID: os.Getpid(), Elevated: a.elevated})
	os.WriteFile(agentInfoPath(), info, 0o600)

	text := appTitle + " started"
	if a.elevated {
		text += " (as administrator)"
	}
	a.emit("", pcEv{Event: "MonitoringStarted", Cat: "app", Text: text, App: appTitle})

	startCommonMonitors(a)
	platformStart(a)
	go func() {
		t := time.NewTicker(time.Minute)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				a.state.save(true)
			case <-a.quitCh:
				return
			}
		}
	}()

	if o.noBrowser {
		fmt.Println(a.url)
	} else if !o.background || o.open {
		go a.openDashboard()
	}

	platformRun(a) // returns once the agent quits
	a.emit("", pcEv{Event: "MonitoringStopped", Cat: "app", Text: appTitle + " stopped", App: appTitle})
	a.state.save(true)
	a.w.close()
	if b, err := os.ReadFile(agentInfoPath()); err == nil && strings.Contains(string(b), fmt.Sprintf(`"pid":%d`, os.Getpid())) {
		os.Remove(agentInfoPath())
	}
}

func startServer(a *agent, o options) *server {
	reg := &logRegistry{sources: map[string]*source{}}
	reg.extra = a.config().ExtraLogs
	for _, p := range o.extraLogs {
		reg.extra = appendUnique(reg.extra, resolveLogPath(p))
	}
	sort.Strings(reg.extra)
	g := reg.add(globalLogPath(), labelFor(globalLogPath()))
	g.mu.Lock()
	g.refresh()
	g.mu.Unlock()
	reg.discover()

	// A fixed port keeps the page's origin stable, so the window remembers its
	// layout and notification permission. Fall back to any free port.
	port := o.port
	if port == 0 {
		port = defaultPort
	}
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil && o.port == 0 {
		ln, err = net.Listen("tcp", "127.0.0.1:0")
	}
	if err != nil {
		fatal("Could not start the dashboard server: " + err.Error())
	}
	sv := &server{token: loadToken(), reg: reg, addr: ln.Addr().String(), a: a}
	sv.lastSeen.Store(time.Now().Unix())
	go http.Serve(ln, sv.routes())
	return sv
}

// ---------------------------------------------------------------- API

func (sv *server) pcRoutes(mux *http.ServeMux) {
	a := sv.a
	mux.HandleFunc("/api/ping", sv.guard(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"ok": true, "pid": os.Getpid()})
	}))

	mux.HandleFunc("/api/pc", sv.guard(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			var body struct {
				Monitor     string    `json:"monitor"`
				On          *bool     `json:"on"`
				Paused      *bool     `json:"paused"`
				Folders     *[]string `json:"folders"`
				Titles      *bool     `json:"titles"`
				ConfigFiles *[]string `json:"configFiles"`
				Startup     *bool     `json:"startup"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				httpErr(w, 400, "bad request")
				return
			}
			if body.Folders != nil {
				for _, f := range *body.Folders {
					if fi, err := os.Stat(f); err != nil || !fi.IsDir() {
						httpErr(w, 400, "No folder at "+f)
						return
					}
				}
			}
			if body.Startup != nil {
				if err := setStartup(a, *body.Startup); err != nil {
					httpErr(w, 500, err.Error())
					return
				}
			}
			a.update(func(c *pcConfig) {
				if body.Monitor != "" && body.On != nil {
					if c.Off == nil {
						c.Off = map[string]bool{}
					}
					if *body.On {
						delete(c.Off, body.Monitor)
					} else {
						c.Off[body.Monitor] = true
					}
				}
				if body.Paused != nil {
					c.Paused = *body.Paused
				}
				if body.Folders != nil {
					c.Folders = cleanPaths(*body.Folders)
					c.FoldersSet = true
				}
				if body.Titles != nil {
					c.NoTitles = !*body.Titles
				}
				if body.ConfigFiles != nil {
					c.ConfigFiles = cleanPaths(*body.ConfigFiles)
				}
			})
			if body.Paused != nil {
				what := "Logging resumed"
				if *body.Paused {
					what = "Logging paused"
				}
				a.w.write(time.Now(), map[string]any{"src": "pc", "event": "Paused", "cat": "app", "text": what, "app": appTitle})
			}
		}
		writeJSON(w, a.describe())
	}))

	mux.HandleFunc("/api/elevate", sv.guard(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			httpErr(w, 405, "POST only")
			return
		}
		if err := elevate(); err != nil {
			httpErr(w, 500, err.Error())
			return
		}
		writeJSON(w, map[string]bool{"ok": true})
	}))
}

func cleanPaths(in []string) []string {
	var out []string
	for _, p := range in {
		p = strings.Trim(strings.TrimSpace(p), `"`)
		if p != "" {
			out = appendUnique(out, filepath.Clean(p))
		}
	}
	return out
}

func (a *agent) folders() []string {
	c := a.config()
	if c.FoldersSet {
		return c.Folders
	}
	return defaultFolders()
}

func (a *agent) describe() map[string]any {
	c := a.config()
	a.mu.Lock()
	type mon struct {
		monitorDef
		On    bool   `json:"on"`
		State string `json:"state"`
		Msg   string `json:"msg,omitempty"`
	}
	var mons []mon
	for _, d := range monitorDefs {
		st := a.status[d.ID]
		if st.State == "" {
			st.State = "unavailable"
			if runtime.GOOS != "windows" {
				st.Msg = "Only on Windows."
			}
		}
		mons = append(mons, mon{d, !c.Off[d.ID], st.State, st.Msg})
	}
	a.mu.Unlock()
	startOn, startMode := startupState()
	return map[string]any{
		"monitors":       mons,
		"paused":         c.Paused,
		"folders":        a.folders(),
		"defaultFolders": defaultFolders(),
		"titles":         !c.NoTitles,
		"configFiles":    c.ConfigFiles,
		"watchedConfigs": watchedConfigs(a),
		"elevated":       a.elevated,
		"canElevate":     runtime.GOOS == "windows" && !a.elevated,
		"startup":        map[string]any{"supported": runtime.GOOS == "windows", "on": startOn, "mode": startMode},
		"logPath":        globalLogPath(),
		"dataDir":        dataDir(),
		"platform":       runtime.GOOS,
		"started":        a.started.UTC().Format(time.RFC3339),
	}
}
