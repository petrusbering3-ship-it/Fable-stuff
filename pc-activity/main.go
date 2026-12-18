// PC Activity - logs what happens on this computer and shows it in a dashboard.
//
// One exe, several jobs:
//
//	PCActivity.exe               start logging in the background (if it is not
//	                             already running) and open the dashboard window
//	PCActivity.exe --background  start logging without a window (used at startup)
//	PCActivity.exe --hook        act as a Claude Code hook: append the event JSON
//	                             on stdin to the activity log
//
// The background part (the "agent") runs the monitors, writes every event to
// one log file, sits in the notification area and serves the dashboard from a
// local server bound to 127.0.0.1 that needs a secret token.
package main

import (
	"bufio"
	"bytes"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	appName     = "PCActivity"
	appTitle    = "PC Activity"
	defaultPort = 47821
)

//go:embed index.html
var indexHTML []byte

// hookEvents are the Claude Code hook events global logging subscribes to.
// WorktreeCreate is left out on purpose (its hook output replaces the
// worktree path), as is FileChanged (it needs file-name matchers).
var hookEvents = []string{
	"SessionStart", "SessionEnd", "Setup", "UserPromptSubmit", "UserPromptExpansion",
	"PreToolUse", "PermissionRequest", "PermissionDenied", "PostToolUse", "PostToolUseFailure", "PostToolBatch",
	"PreSkillShellCommand", "Notification", "MessageDisplay", "Stop", "StopFailure", "Interrupt",
	"SubagentStart", "SubagentStop", "TaskCreated", "TaskCompleted", "TeammateIdle",
	"PreCompact", "PostCompact", "PreModelSwitch", "PostModelSwitch",
	"ConfigChange", "InstructionsLoaded", "CwdChanged", "DirectoryAdded", "WorktreeRemove",
	"Elicitation", "ElicitationResult",
}

func main() {
	var o options
	flag.BoolVar(&o.hook, "hook", false, "run as a Claude Code hook (reads event JSON on stdin)")
	flag.IntVar(&o.port, "port", 0, "port for the dashboard server")
	flag.BoolVar(&o.noBrowser, "no-browser", false, "do not open a window; print the URL")
	flag.BoolVar(&o.background, "background", false, "start logging without opening a window")
	flag.BoolVar(&o.takeover, "takeover", false, "replace a running copy (used when restarting as administrator)")
	flag.BoolVar(&o.open, "open", false, "with --background: open the dashboard too")
	flag.Var(&o.extraLogs, "log", "extra log file or folder to show (repeatable)")
	flag.Parse()

	if o.hook || looksLikeHookCall() {
		runHook()
		return
	}
	runApp(o)
}

type options struct {
	hook, noBrowser, background, takeover, open bool
	port                                        int
	extraLogs                                   multiFlag
}

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

// looksLikeHookCall guards against a Claude Code version that ignores the
// hook's args: started with no flags, by Claude Code, with a pipe on stdin.
// Double-clicking the exe never has a pipe on stdin.
func looksLikeHookCall() bool {
	if len(os.Args) > 1 || os.Getenv("CLAUDE_PROJECT_DIR") == "" {
		return false
	}
	fi, err := os.Stdin.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice == 0
}

// ---------------------------------------------------------------- paths

func homeDir() string {
	if h, err := os.UserHomeDir(); err == nil {
		return h
	}
	return "."
}

func claudeDir() string {
	if d := os.Getenv("CLAUDE_CONFIG_DIR"); d != "" {
		return d
	}
	return filepath.Join(homeDir(), ".claude")
}

// dataDir holds the log, the settings and the running agent's address.
func dataDir() string {
	if d := os.Getenv("PCACTIVITY_DIR"); d != "" {
		return d
	}
	if d := os.Getenv("LOCALAPPDATA"); d != "" {
		return filepath.Join(d, appName)
	}
	if d, err := os.UserConfigDir(); err == nil {
		return filepath.Join(d, appName)
	}
	return filepath.Join(homeDir(), "."+strings.ToLower(appName))
}

func globalLogDir() string  { return dataDir() }
func globalLogPath() string { return filepath.Join(globalLogDir(), "activity.jsonl") }

// oldClaudeLogPath is where Claude Activity (this app's earlier version) logged.
func oldClaudeLogPath() string { return filepath.Join(claudeDir(), "activity-logs", "activity.jsonl") }

func userSettingsPath() string { return filepath.Join(claudeDir(), "settings.json") }

func appConfigPath() string { return filepath.Join(dataDir(), "config.json") }

func exePath() string {
	p, err := os.Executable()
	if err != nil {
		return ""
	}
	if r, err := filepath.EvalSymlinks(p); err == nil {
		p = r
	}
	return filepath.ToSlash(p)
}

// ---------------------------------------------------------------- hook mode

const (
	rotateAt    = 64 << 20 // start a new log file past 64 MB
	keepRotated = 5        // old log files kept
)

func runHook() {
	// Never block Claude, never print anything, always exit 0.
	defer func() { recover(); os.Exit(0) }()

	data := make(chan []byte, 1)
	go func() {
		b, _ := io.ReadAll(io.LimitReader(os.Stdin, 64<<20))
		data <- b
	}()
	var payload []byte
	select {
	case payload = <-data:
	case <-time.After(5 * time.Second):
	}

	var buf bytes.Buffer
	if len(bytes.TrimSpace(payload)) == 0 || json.Compact(&buf, payload) != nil {
		// Not JSON: keep it anyway, as a string.
		buf.Reset()
		s, _ := json.Marshal(string(payload))
		buf.WriteString(`{"raw":`)
		buf.Write(s)
		buf.WriteString(`}`)
	}

	line := fmt.Sprintf(`{"ts":%q,"data":%s}`+"\n", time.Now().Format(time.RFC3339Nano), buf.Bytes())
	appendLog(globalLogPath(), []byte(line))
}

// appendLog appends whole lines to the log, starting a new file past rotateAt
// and keeping the newest few old ones.
func appendLog(path string, b []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if fi, err := os.Stat(path); err == nil && fi.Size() > rotateAt {
		if os.Rename(path, filepath.Join(dir, "activity-"+time.Now().Format("20060102-150405")+".jsonl")) == nil {
			old, _ := filepath.Glob(filepath.Join(dir, "activity-*.jsonl"))
			sort.Strings(old)
			for len(old) > keepRotated {
				os.Remove(old[0])
				old = old[1:]
			}
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	f.Close()
	return err
}

// ---------------------------------------------------------------- log reading

// Event is one log line, summarised for the dashboard.
type Event struct {
	ID      int    `json:"id"`
	TS      string `json:"ts"`
	Event   string `json:"event"`
	Tool    string `json:"tool,omitempty"`
	Session string `json:"session,omitempty"`
	Cwd     string `json:"cwd,omitempty"`
	Text    string `json:"text"`
	TUID    string `json:"tuid,omitempty"`
	Path    string `json:"path,omitempty"`
	// Set for events from this computer's monitors ("pc"); empty for Claude Code.
	Src  string `json:"src,omitempty"`
	Cat  string `json:"cat,omitempty"`
	App  string `json:"app,omitempty"`
	Risk string `json:"risk,omitempty"`
	Dur  int64  `json:"dur,omitempty"`
	Bg   bool   `json:"bg,omitempty"`
	Late bool   `json:"late,omitempty"`
}

const maxRaw = 512 << 10 // per-event raw JSON kept for the detail view

type source struct {
	ID    string
	Path  string
	Label string

	mu          sync.Mutex
	gen         int
	offset      int64
	partial     []byte
	events      []Event
	raws        [][]byte
	transcripts map[string]string // session id -> transcript file
}

func (s *source) reset() {
	s.gen++
	s.offset = 0
	s.partial = nil
	s.events = nil
	s.raws = nil
	s.transcripts = map[string]string{}
}

// refresh reads whatever was appended since the last call.
func (s *source) refresh() {
	fi, err := os.Stat(s.Path)
	if err != nil {
		if s.offset != 0 || len(s.events) > 0 {
			s.reset()
		}
		return
	}
	if fi.Size() < s.offset {
		s.reset() // truncated or replaced
	}
	if fi.Size() == s.offset {
		return
	}
	f, err := os.Open(s.Path)
	if err != nil {
		return
	}
	defer f.Close()
	if _, err := f.Seek(s.offset, io.SeekStart); err != nil {
		return
	}
	r := bufio.NewReaderSize(f, 1<<20)
	for {
		chunk, err := r.ReadBytes('\n')
		s.offset += int64(len(chunk))
		if len(chunk) > 0 {
			if chunk[len(chunk)-1] != '\n' {
				s.partial = append(s.partial, chunk...)
			} else {
				line := chunk
				if len(s.partial) > 0 {
					line = append(s.partial, chunk...)
					s.partial = nil
				}
				s.addLine(bytes.TrimSpace(line))
			}
		}
		if err != nil {
			break
		}
	}
}

func (s *source) addLine(line []byte) {
	if len(line) == 0 {
		return
	}
	var wrap struct {
		TS   string          `json:"ts"`
		Data json.RawMessage `json:"data"`
	}
	if json.Unmarshal(line, &wrap) != nil {
		return
	}
	data := wrap.Data
	if len(data) == 0 {
		data = line // a plain event object, no wrapper
	}
	var m map[string]any
	if json.Unmarshal(data, &m) != nil {
		m = map[string]any{}
	}
	ev := summarize(m)
	ev.ID = len(s.events)
	ev.TS = normTime(wrap.TS)
	raw := data
	if len(raw) > maxRaw {
		raw, _ = json.Marshal(map[string]any{"truncated": true, "bytes": len(data), "head": string(data[:maxRaw])})
	}
	s.events = append(s.events, ev)
	s.raws = append(s.raws, append([]byte(nil), raw...))
	if tp := str(m, "transcript_path"); tp != "" && ev.Session != "" {
		if s.transcripts == nil {
			s.transcripts = map[string]string{}
		}
		s.transcripts[ev.Session] = tp
	}
}

func normTime(ts string) string {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05-0700", "2006-01-02T15:04:05Z0700"} {
		if t, err := time.Parse(layout, ts); err == nil {
			return t.UTC().Format("2006-01-02T15:04:05.000Z")
		}
	}
	return ts
}

func str(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil {
			switch t := v.(type) {
			case string:
				if t != "" {
					return t
				}
			case float64, bool:
				return fmt.Sprint(t)
			}
		}
	}
	return ""
}

func compact(v any, n int) string {
	b, _ := json.Marshal(v)
	s := string(b)
	if len(s) > n {
		s = s[:n] + "…"
	}
	return s
}

func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len([]rune(s)) > n {
		s = string([]rune(s)[:n]) + "…"
	}
	return s
}

var commonKeys = []string{"session_id", "transcript_path", "cwd", "hook_event_name", "permission_mode",
	"scratchpad_dir", "prompt_id", "turn_id", "message_id", "agent_id", "agent_type"}

func rest(m map[string]any) string {
	c := map[string]any{}
	for k, v := range m {
		c[k] = v
	}
	for _, k := range commonKeys {
		delete(c, k)
	}
	if len(c) == 0 {
		return ""
	}
	return compact(c, 600)
}

// summarize turns a hook payload into the dashboard's short form.
func summarize(m map[string]any) Event {
	if str(m, "src") == "pc" {
		ev := Event{
			Src: "pc", Event: str(m, "event"), Cat: str(m, "cat"), App: str(m, "app"),
			Path: str(m, "path"), Risk: str(m, "risk"), Text: oneLine(str(m, "text"), 2000),
		}
		if d, ok := m["dur_ms"].(float64); ok {
			ev.Dur = int64(d)
		}
		ev.Bg, _ = m["bg"].(bool)
		ev.Late, _ = m["late"].(bool)
		return ev
	}
	ev := Event{
		Event:   str(m, "hook_event_name"),
		Tool:    str(m, "tool_name"),
		Session: str(m, "session_id"),
		Cwd:     str(m, "cwd"),
		TUID:    str(m, "tool_use_id"),
	}
	if ev.Event == "" {
		ev.Event = "Unknown"
	}
	in, _ := m["tool_input"].(map[string]any)
	target := ""
	if in != nil {
		ev.Path = str(in, "file_path", "notebook_path")
		target = str(in, "command", "file_path", "notebook_path", "path", "pattern", "url", "query", "skill", "prompt", "description")
		if target == "" {
			target = compact(in, 400)
		}
	} else if v, ok := m["tool_input"]; ok {
		target = compact(v, 400)
	}
	switch ev.Event {
	case "PreToolUse", "PostToolUse", "PermissionRequest", "PermissionDenied":
		ev.Text = target
	case "PostToolUseFailure":
		ev.Text = target
		if e := str(m, "error"); e != "" {
			if ev.Text != "" {
				ev.Text += "  ::  "
			}
			ev.Text += e
		}
	case "UserPromptSubmit", "UserPromptExpansion":
		ev.Text = str(m, "prompt", "expanded_prompt", "command")
		if ev.Text == "" {
			ev.Text = rest(m)
		}
	case "SessionStart":
		ev.Text = strings.TrimSpace("source=" + str(m, "source") + " " + str(m, "model"))
	case "SessionEnd":
		ev.Text = "reason=" + str(m, "reason")
	case "Notification":
		ev.Text = str(m, "message")
	case "MessageDisplay":
		ev.Text = str(m, "delta", "message", "text")
	}
	if ev.Text == "" {
		ev.Text = rest(m)
	}
	ev.Text = oneLine(ev.Text, 2000)
	return ev
}

// ---------------------------------------------------------------- transcripts

// Claude Code keeps a transcript per session; its assistant lines carry exact
// token usage, and an "ai-title" line names the session. Each event in the
// activity log points at its transcript, so usage needs no extra hooks.

type tmsg struct {
	T               int64
	In, Out, CR, CW int64
	Model           string
}

type transcript struct {
	mu      sync.Mutex
	offset  int64
	partial []byte
	msgs    map[string]*tmsg // message id -> latest usage (lines repeat per content block)
	order   []string
	title   string
}

var transcripts = struct {
	sync.Mutex
	m map[string]*transcript
}{m: map[string]*transcript{}}

func (t *transcript) refresh(path string) bool {
	fi, err := os.Stat(path)
	if err != nil {
		return false
	}
	if fi.Size() < t.offset {
		t.offset, t.partial, t.msgs, t.order, t.title = 0, nil, nil, nil, ""
	}
	if t.msgs == nil {
		t.msgs = map[string]*tmsg{}
	}
	if fi.Size() == t.offset {
		return true
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	if _, err := f.Seek(t.offset, io.SeekStart); err != nil {
		return false
	}
	r := bufio.NewReaderSize(f, 1<<20)
	for {
		chunk, err := r.ReadBytes('\n')
		t.offset += int64(len(chunk))
		if len(chunk) > 0 {
			if chunk[len(chunk)-1] != '\n' {
				t.partial = append(t.partial, chunk...)
			} else {
				line := chunk
				if len(t.partial) > 0 {
					line = append(t.partial, chunk...)
					t.partial = nil
				}
				t.addLine(line)
			}
		}
		if err != nil {
			break
		}
	}
	return true
}

func (t *transcript) addLine(line []byte) {
	// cheap pre-filter; the JSON decode below checks the real type
	isMsg := bytes.Contains(line, []byte(`"assistant"`)) && bytes.Contains(line, []byte(`"usage"`))
	isTitle := bytes.Contains(line, []byte(`"ai-title"`))
	if !isMsg && !isTitle {
		return
	}
	var l struct {
		Type      string `json:"type"`
		Timestamp string `json:"timestamp"`
		AiTitle   string `json:"aiTitle"`
		Message   struct {
			ID    string `json:"id"`
			Model string `json:"model"`
			Usage *struct {
				In  int64 `json:"input_tokens"`
				Out int64 `json:"output_tokens"`
				CR  int64 `json:"cache_read_input_tokens"`
				CW  int64 `json:"cache_creation_input_tokens"`
			} `json:"usage"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &l) != nil {
		return
	}
	if l.Type == "ai-title" && l.AiTitle != "" {
		t.title = l.AiTitle
		return
	}
	u := l.Message.Usage
	if l.Type != "assistant" || u == nil || l.Message.ID == "" || l.Message.Model == "<synthetic>" {
		return
	}
	ts, _ := time.Parse(time.RFC3339Nano, l.Timestamp)
	m, ok := t.msgs[l.Message.ID]
	if !ok {
		m = &tmsg{}
		t.msgs[l.Message.ID] = m
		t.order = append(t.order, l.Message.ID)
	}
	*m = tmsg{T: ts.UnixMilli(), In: u.In, Out: u.Out, CR: u.CR, CW: u.CW, Model: l.Message.Model}
}

type sessUsage struct {
	Session string     `json:"session"`
	Title   string     `json:"title,omitempty"`
	Found   bool       `json:"found"`
	Models  []string   `json:"models"`
	Msgs    [][6]int64 `json:"msgs"` // [time ms, input, output, cache read, cache write, model index]
}

func sessionUsage(paths map[string]string) []sessUsage {
	out := []sessUsage{}
	for sess, p := range paths {
		transcripts.Lock()
		t, ok := transcripts.m[p]
		if !ok {
			t = &transcript{}
			transcripts.m[p] = t
		}
		transcripts.Unlock()
		t.mu.Lock()
		su := sessUsage{Session: sess, Found: t.refresh(p), Title: t.title, Models: []string{}, Msgs: [][6]int64{}}
		idx := map[string]int64{}
		for _, id := range t.order {
			m := t.msgs[id]
			mi, ok := idx[m.Model]
			if !ok {
				mi = int64(len(su.Models))
				idx[m.Model] = mi
				su.Models = append(su.Models, m.Model)
			}
			su.Msgs = append(su.Msgs, [6]int64{m.T, m.In, m.Out, m.CR, m.CW, mi})
		}
		t.mu.Unlock()
		out = append(out, su)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Session < out[j].Session })
	return out
}

// ---------------------------------------------------------------- sources

type logRegistry struct {
	mu      sync.Mutex
	sources map[string]*source
	order   []string
	extra   []string // user-added paths, persisted
}

func pathID(p string) string {
	h := fnv.New64a()
	h.Write([]byte(strings.ToLower(filepath.Clean(p))))
	return hex.EncodeToString(h.Sum(nil))[:12]
}

func resolveLogPath(p string) string {
	p = strings.Trim(strings.TrimSpace(p), `"`)
	if strings.HasPrefix(p, "~") {
		p = filepath.Join(homeDir(), p[1:])
	}
	if fi, err := os.Stat(p); err == nil && fi.IsDir() {
		for _, c := range []string{
			filepath.Join(p, "activity.jsonl"),
			filepath.Join(p, "logs", "activity.jsonl"),
			filepath.Join(p, ".claude", "logs", "activity.jsonl"),
			filepath.Join(p, "activity-logs", "activity.jsonl"),
		} {
			if fileExists(c) {
				return c
			}
		}
		return filepath.Join(p, ".claude", "logs", "activity.jsonl")
	}
	return p
}

func fileExists(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && !fi.IsDir()
}

func (r *logRegistry) add(path, label string) *source {
	path = filepath.Clean(path)
	id := pathID(path)
	if s, ok := r.sources[id]; ok {
		return s
	}
	s := &source{ID: id, Path: path, Label: label}
	r.sources[id] = s
	r.order = append(r.order, id)
	return s
}

func projectLabel(dir string) string {
	return filepath.Base(dir) + " (project)"
}

// labelFor names a log file: the project it belongs to when it sits in a
// project's .claude/logs folder, else its folder and file name.
func labelFor(p string) string {
	if strings.EqualFold(filepath.Clean(p), filepath.Clean(globalLogPath())) {
		return "This PC (everything)"
	}
	if strings.EqualFold(filepath.Clean(p), filepath.Clean(oldClaudeLogPath())) {
		return "Claude Code (older log)"
	}
	logs := filepath.Dir(p)
	claude := filepath.Dir(logs)
	if strings.EqualFold(filepath.Base(logs), "logs") && strings.EqualFold(filepath.Base(claude), ".claude") {
		return projectLabel(filepath.Dir(claude))
	}
	return filepath.Base(logs) + " / " + filepath.Base(p)
}

// discover adds every log we know how to find.
func (r *logRegistry) discover() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.add(globalLogPath(), labelFor(globalLogPath()))
	if fileExists(oldClaudeLogPath()) {
		r.add(oldClaudeLogPath(), labelFor(oldClaudeLogPath()))
	}
	var dirs []string
	if wd, err := os.Getwd(); err == nil {
		dirs = append(dirs, wd)
	}
	if e := exePath(); e != "" {
		d := filepath.Dir(filepath.FromSlash(e))
		dirs = append(dirs, d, filepath.Dir(d))
	}
	if d := os.Getenv("CLAUDE_PROJECT_DIR"); d != "" {
		dirs = append(dirs, d)
	}
	// Projects seen in the global log.
	if g, ok := r.sources[pathID(globalLogPath())]; ok {
		g.mu.Lock()
		seen := map[string]bool{}
		for _, ev := range g.events {
			if ev.Cwd != "" && !seen[ev.Cwd] {
				seen[ev.Cwd] = true
				dirs = append(dirs, ev.Cwd)
			}
		}
		g.mu.Unlock()
	}
	for _, d := range dirs {
		p := filepath.Join(d, ".claude", "logs", "activity.jsonl")
		if fileExists(p) {
			r.add(p, projectLabel(d))
		}
	}
	for _, p := range r.extra {
		r.add(p, labelFor(p))
	}
}

func (r *logRegistry) get(id string) *source {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sources[id]
}

func loadConfig() pcConfig {
	var c pcConfig
	if b, err := os.ReadFile(appConfigPath()); err == nil {
		json.Unmarshal(b, &c)
	}
	return c
}

func saveConfig(c pcConfig) {
	p := appConfigPath()
	os.MkdirAll(filepath.Dir(p), 0o755)
	b, _ := json.MarshalIndent(c, "", "  ")
	os.WriteFile(p+".tmp", b, 0o644)
	os.Rename(p+".tmp", p)
}

// ---------------------------------------------------------------- global hooks

func isOurHook(h any) bool {
	m, ok := h.(map[string]any)
	if !ok {
		return false
	}
	cmd, _ := m["command"].(string)
	base := strings.ToLower(filepath.Base(filepath.FromSlash(strings.ReplaceAll(cmd, `\`, "/"))))
	if !strings.HasPrefix(base, "pcactivity") && !strings.HasPrefix(base, "claudeactivity") {
		return false
	}
	args, _ := m["args"].([]any)
	return len(args) == 1 && args[0] == "--hook"
}

func readSettings() (map[string]any, []byte, error) {
	b, err := os.ReadFile(userSettingsPath())
	if errors.Is(err, os.ErrNotExist) {
		return map[string]any{}, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	b = bytes.TrimPrefix(b, []byte("\xef\xbb\xbf"))
	if len(bytes.TrimSpace(b)) == 0 {
		return map[string]any{}, b, nil
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, b, fmt.Errorf("%s is not valid JSON, so it was left untouched: %v", userSettingsPath(), err)
	}
	return m, b, nil
}

// stripOurHooks removes our hook from every event; reports whether any was found.
func stripOurHooks(settings map[string]any) (bool, int) {
	hooks, _ := settings["hooks"].(map[string]any)
	if hooks == nil {
		return false, 0
	}
	found, events := false, 0
	for ev, groupsAny := range hooks {
		groups, _ := groupsAny.([]any)
		var keep []any
		hadOurs := false
		for _, gAny := range groups {
			g, ok := gAny.(map[string]any)
			if !ok {
				keep = append(keep, gAny)
				continue
			}
			hs, _ := g["hooks"].([]any)
			var hk []any
			for _, h := range hs {
				if isOurHook(h) {
					hadOurs = true
					continue
				}
				hk = append(hk, h)
			}
			if len(hk) == len(hs) {
				keep = append(keep, g)
			} else if len(hk) > 0 {
				g["hooks"] = hk
				keep = append(keep, g)
			}
		}
		if hadOurs {
			found = true
			events++
		}
		if len(keep) == 0 {
			delete(hooks, ev)
		} else {
			hooks[ev] = keep
		}
	}
	if len(hooks) == 0 {
		delete(settings, "hooks")
	}
	return found, events
}

func globalStatus() (installed bool, events int, err error) {
	s, _, err := readSettings()
	if err != nil {
		return false, 0, err
	}
	found, n := stripOurHooks(s) // works on a throwaway copy
	return found, n, nil
}

func writeSettings(settings map[string]any, old []byte) error {
	p := userSettingsPath()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	if old != nil {
		os.WriteFile(p+".before-claude-activity.bak", old, 0o644)
	}
	b, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

func installGlobal() error {
	exe := exePath()
	if exe == "" {
		return errors.New("could not find this exe's own path")
	}
	s, old, err := readSettings()
	if err != nil {
		return err
	}
	stripOurHooks(s) // replace any older entry (e.g. the exe was moved)
	hooks, _ := s["hooks"].(map[string]any)
	if hooks == nil {
		hooks = map[string]any{}
		s["hooks"] = hooks
	}
	for _, ev := range hookEvents {
		groups, _ := hooks[ev].([]any)
		groups = append(groups, map[string]any{
			"matcher": "*",
			"hooks": []any{map[string]any{
				"type": "command", "command": exe, "args": []any{"--hook"}, "timeout": 10,
			}},
		})
		hooks[ev] = groups
	}
	return writeSettings(s, old)
}

func uninstallGlobal() error {
	s, old, err := readSettings()
	if err != nil {
		return err
	}
	if found, _ := stripOurHooks(s); !found {
		return nil
	}
	return writeSettings(s, old)
}

// ---------------------------------------------------------------- server

type server struct {
	token    string
	reg      *logRegistry
	lastSeen atomic.Int64
	addr     string
	a        *agent
}

func randToken() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(v)
}

func httpErr(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func (sv *server) guard(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Only answer requests addressed to us (blocks DNS rebinding) that
		// carry this run's token (blocks other local web pages).
		if r.Host != sv.addr {
			httpErr(w, http.StatusForbidden, "bad host")
			return
		}
		if r.Header.Get("X-Token") != sv.token {
			httpErr(w, http.StatusForbidden, "bad token")
			return
		}
		sv.lastSeen.Store(time.Now().Unix())
		next(w, r)
	}
}

func (sv *server) routes() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" || r.Host != sv.addr {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; script-src 'self' 'unsafe-inline'; img-src 'self' data:")
		w.Write(indexHTML)
	})

	mux.HandleFunc("/api/sources", sv.guard(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			var body struct{ Path string }
			json.NewDecoder(r.Body).Decode(&body)
			p := resolveLogPath(body.Path)
			if p == "" {
				httpErr(w, 400, "empty path")
				return
			}
			if !fileExists(p) {
				httpErr(w, 404, "no activity log found at "+p)
				return
			}
			sv.reg.mu.Lock()
			s := sv.reg.add(p, labelFor(p))
			sv.reg.extra = appendUnique(sv.reg.extra, p)
			extra := append([]string(nil), sv.reg.extra...)
			sv.reg.mu.Unlock()
			sv.a.update(func(c *pcConfig) { c.ExtraLogs = extra })
			writeJSON(w, map[string]string{"id": s.ID})
			return
		}
		sv.reg.discover()
		sv.reg.mu.Lock()
		type out struct {
			ID     string `json:"id"`
			Label  string `json:"label"`
			Path   string `json:"path"`
			Exists bool   `json:"exists"`
			Size   int64  `json:"size"`
		}
		var list []out
		for _, id := range sv.reg.order {
			s := sv.reg.sources[id]
			o := out{ID: id, Label: s.Label, Path: s.Path}
			if fi, err := os.Stat(s.Path); err == nil {
				o.Exists, o.Size = true, fi.Size()
			}
			list = append(list, o)
		}
		sv.reg.mu.Unlock()
		writeJSON(w, list)
	}))

	mux.HandleFunc("/api/events", sv.guard(func(w http.ResponseWriter, r *http.Request) {
		s := sv.reg.get(r.URL.Query().Get("src"))
		if s == nil {
			httpErr(w, 404, "unknown source")
			return
		}
		gen, _ := strconv.Atoi(r.URL.Query().Get("gen"))
		after, _ := strconv.Atoi(r.URL.Query().Get("after"))
		s.mu.Lock()
		s.refresh()
		resp := map[string]any{"gen": s.gen, "path": s.Path, "total": len(s.events)}
		start := after + 1
		if gen != s.gen || start < 0 || start > len(s.events) {
			start = 0
			resp["reset"] = true
		}
		evs := make([]Event, len(s.events)-start)
		copy(evs, s.events[start:])
		s.mu.Unlock()
		resp["events"] = evs
		writeJSON(w, resp)
	}))

	mux.HandleFunc("/api/usage", sv.guard(func(w http.ResponseWriter, r *http.Request) {
		s := sv.reg.get(r.URL.Query().Get("src"))
		if s == nil {
			httpErr(w, 404, "unknown source")
			return
		}
		s.mu.Lock()
		paths := make(map[string]string, len(s.transcripts))
		for k, v := range s.transcripts {
			paths[k] = v
		}
		s.mu.Unlock()
		writeJSON(w, sessionUsage(paths))
	}))

	mux.HandleFunc("/api/raw", sv.guard(func(w http.ResponseWriter, r *http.Request) {
		s := sv.reg.get(r.URL.Query().Get("src"))
		if s == nil {
			httpErr(w, 404, "unknown source")
			return
		}
		id, _ := strconv.Atoi(r.URL.Query().Get("id"))
		s.mu.Lock()
		defer s.mu.Unlock()
		if id < 0 || id >= len(s.raws) {
			httpErr(w, 404, "no such event")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(s.raws[id])
	}))

	mux.HandleFunc("/api/clear", sv.guard(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			httpErr(w, 405, "POST only")
			return
		}
		s := sv.reg.get(r.URL.Query().Get("src"))
		if s == nil {
			httpErr(w, 404, "unknown source")
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if err := os.Truncate(s.Path, 0); err != nil && !errors.Is(err, os.ErrNotExist) {
			httpErr(w, 500, err.Error())
			return
		}
		s.reset()
		writeJSON(w, map[string]bool{"ok": true})
	}))

	mux.HandleFunc("/api/status", sv.guard(func(w http.ResponseWriter, r *http.Request) {
		installed, n, err := globalStatus()
		resp := map[string]any{
			"installed": installed, "events": n, "totalEvents": len(hookEvents),
			"exe": exePath(), "settings": userSettingsPath(), "globalLog": globalLogPath(),
		}
		if err != nil {
			resp["error"] = err.Error()
		}
		writeJSON(w, resp)
	}))

	mux.HandleFunc("/api/global", sv.guard(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			httpErr(w, 405, "POST only")
			return
		}
		var body struct{ Enable bool }
		json.NewDecoder(r.Body).Decode(&body)
		var err error
		if body.Enable {
			err = installGlobal()
		} else {
			err = uninstallGlobal()
		}
		if err != nil {
			httpErr(w, 500, err.Error())
			return
		}
		writeJSON(w, map[string]bool{"ok": true})
	}))

	mux.HandleFunc("/api/quit", sv.guard(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]bool{"ok": true})
		go func() { time.Sleep(200 * time.Millisecond); sv.a.quit() }()
	}))
	sv.pcRoutes(mux)
	return mux
}

func appendUnique(list []string, v string) []string {
	for _, x := range list {
		if strings.EqualFold(x, v) {
			return list
		}
	}
	return append(list, v)
}
