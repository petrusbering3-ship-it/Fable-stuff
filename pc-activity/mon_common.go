package main

// Monitors that work the same way on every system: shell history files and
// config files. The paths they watch come from the platform files.

import (
	"bufio"
	"bytes"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

func startCommonMonitors(a *agent) {
	h := &historyMon{a: a, files: map[string]*histFile{}}
	a.every("commands", time.Second, h.poll)
	c := &configMon{a: a, files: map[string]*cfgFile{}}
	a.every("configs", 3*time.Second, c.poll)
}

// ---------------------------------------------------------------- shell history

type histSource struct {
	Path   string
	Shell  string // label, e.g. "PowerShell"
	Format string // ps, bash or zsh
}

type histFile struct {
	src     histSource
	offset  int64
	pending string // a command continued on the next line
	ts      time.Time
}

type historyMon struct {
	a       *agent
	files   map[string]*histFile
	lastScn time.Time
	scanned bool
}

func (h *historyMon) poll() {
	if time.Since(h.lastScn) > 30*time.Second {
		h.lastScn = time.Now()
		first := !h.scanned
		h.scanned = true
		for _, s := range historySources() {
			if _, ok := h.files[s.Path]; ok {
				continue
			}
			fi, err := os.Stat(s.Path)
			if err != nil {
				continue
			}
			f := &histFile{src: s}
			// Don't replay old history: start at the end, unless the file is
			// new since we started.
			if first || fi.ModTime().Before(h.a.started) {
				f.offset = fi.Size()
			}
			h.files[s.Path] = f
		}
		if len(h.files) == 0 {
			h.a.setStatus("commands", "limited", "No shell history found yet. Commands show up once you use PowerShell, Git Bash or WSL. Command Prompt commands are caught as programs.")
		} else {
			h.a.setStatus("commands", "ok", "")
		}
	}
	for _, f := range h.files {
		h.read(f)
	}
}

func (h *historyMon) read(f *histFile) {
	fi, err := os.Stat(f.src.Path)
	if err != nil {
		return
	}
	if fi.Size() < f.offset {
		f.offset = fi.Size() // rewritten or trimmed
		return
	}
	if fi.Size() == f.offset {
		return
	}
	fh, err := os.Open(f.src.Path)
	if err != nil {
		return
	}
	defer fh.Close()
	fh.Seek(f.offset, io.SeekStart)
	b, _ := io.ReadAll(io.LimitReader(fh, 4<<20))
	// Only use whole lines; the rest is read next time.
	end := bytes.LastIndexByte(b, '\n')
	if end < 0 {
		return
	}
	f.offset += int64(end + 1)
	for _, line := range strings.Split(string(b[:end]), "\n") {
		h.line(f, strings.TrimRight(line, "\r"))
	}
}

var zshExt = regexp.MustCompile(`^: (\d+):\d+;(.*)$`)

func (h *historyMon) line(f *histFile, line string) {
	switch f.src.Format {
	case "bash":
		if len(line) > 1 && line[0] == '#' {
			if n, err := strconv.ParseInt(line[1:], 10, 64); err == nil {
				f.ts = time.Unix(n, 0)
				return
			}
		}
	case "zsh":
		if f.pending == "" {
			if m := zshExt.FindStringSubmatch(line); m != nil {
				n, _ := strconv.ParseInt(m[1], 10, 64)
				f.ts = time.Unix(n, 0)
				line = m[2]
			}
		}
		if strings.HasSuffix(line, `\`) {
			f.pending += strings.TrimSuffix(line, `\`) + "\n"
			return
		}
	case "ps":
		if strings.HasSuffix(line, "`") {
			f.pending += strings.TrimSuffix(line, "`") + "\n"
			return
		}
	}
	cmd := strings.TrimSpace(f.pending + line)
	f.pending = ""
	when := f.ts
	f.ts = time.Time{}
	if cmd == "" {
		return
	}
	// Times older than a minute came from the shell's own timestamps.
	late := !when.IsZero() && time.Since(when) > time.Minute
	h.a.emit("commands", pcEv{
		Event: "Command", Cat: "command", App: f.src.Shell, Text: cmd, When: when, Late: late,
		Data: map[string]any{"shell": f.src.Shell, "command": cmd, "history": f.src.Path},
	})
}

// ---------------------------------------------------------------- config files

type cfgCandidate struct {
	Path  string
	Label string
	Risk  string // set when a change here deserves attention
}

type cfgFile struct {
	c       cfgCandidate
	exists  bool
	mod     time.Time
	size    int64
	content []string
	hash    string
	text    bool
}

type configMon struct {
	a     *agent
	files map[string]*cfgFile
	mu    sync.Mutex
}

func (m *configMon) candidates() []cfgCandidate {
	list := configCandidates()
	for _, p := range m.a.config().ConfigFiles {
		list = append(list, cfgCandidate{Path: p, Label: filepath.Base(p)})
	}
	return list
}

// homeConfigCandidates are config files in the home folder on every system.
func homeConfigCandidates() []cfgCandidate {
	h := homeDir()
	const runs = "runs every time a terminal starts"
	return []cfgCandidate{
		{filepath.Join(h, ".gitconfig"), "Git config", ""},
		{filepath.Join(h, ".ssh", "config"), "SSH config", ""},
		{filepath.Join(h, ".ssh", "authorized_keys"), "SSH authorized keys", "lets someone log in to this computer with a key"},
		{filepath.Join(h, ".npmrc"), "npm config", ""},
		{filepath.Join(h, ".bashrc"), ".bashrc", runs},
		{filepath.Join(h, ".bash_profile"), ".bash_profile", runs},
		{filepath.Join(h, ".profile"), ".profile", runs},
		{filepath.Join(h, ".zshrc"), ".zshrc", runs},
		{filepath.Join(claudeDir(), "settings.json"), "Claude Code settings", ""},
		{filepath.Join(claudeDir(), "CLAUDE.md"), "Claude Code memory (CLAUDE.md)", ""},
	}
}

func watchedConfigs(a *agent) []map[string]any {
	list := configCandidates()
	for _, p := range a.config().ConfigFiles {
		list = append(list, cfgCandidate{Path: p, Label: filepath.Base(p)})
	}
	var out []map[string]any
	for _, c := range list {
		out = append(out, map[string]any{"path": c.Path, "label": c.Label, "exists": fileExists(c.Path)})
	}
	return out
}

const maxCfgSize = 1 << 20

func (m *configMon) poll() {
	m.mu.Lock()
	defer m.mu.Unlock()
	seen := map[string]bool{}
	for _, c := range m.candidates() {
		key := strings.ToLower(filepath.Clean(c.Path))
		if seen[key] {
			continue
		}
		seen[key] = true
		f, known := m.files[key]
		if !known {
			f = &cfgFile{c: c}
			m.files[key] = f
			m.load(f)
			stateKey := "cfg:" + key
			m.a.state.mu.Lock()
			prev, had := m.a.state.Seen[stateKey]
			m.a.state.Seen[stateKey] = f.hash
			m.a.state.mu.Unlock()
			// Changed while PC Activity was not running.
			if had && prev != f.hash {
				what := "changed"
				switch {
				case f.hash == "":
					what = "was deleted"
				case prev == "":
					what = "was created"
				}
				m.a.emit("configs", pcEv{
					Event: "ConfigChanged", Cat: "config", App: c.Label, Path: c.Path, Risk: c.Risk, Late: true,
					Text: fmt.Sprintf("%s %s while %s was not running", c.Label, what, appTitle),
				})
			}
			continue
		}
		fi, err := os.Stat(c.Path)
		exists := err == nil && !fi.IsDir()
		if exists == f.exists && (!exists || (fi.ModTime().Equal(f.mod) && fi.Size() == f.size)) {
			continue
		}
		old := *f
		m.load(f)
		if f.hash == old.hash {
			continue
		}
		m.a.state.mu.Lock()
		m.a.state.Seen["cfg:"+key] = f.hash
		m.a.state.mu.Unlock()
		ev := pcEv{Event: "ConfigChanged", Cat: "config", App: c.Label, Path: c.Path, Risk: c.Risk}
		switch {
		case !f.exists:
			ev.Text = c.Label + " was deleted"
			ev.Event = "ConfigDeleted"
		case !old.exists:
			ev.Text = c.Label + " was created"
			ev.Event = "ConfigCreated"
			if f.text {
				d, add, _ := diffLines(nil, f.content)
				ev.Data = map[string]any{"diff": d, "added": add}
			}
		case f.text && old.text:
			d, add, rem := diffLines(old.content, f.content)
			ev.Text = fmt.Sprintf("%s changed: %s", c.Label, plural(add, "line")+" added, "+strconv.Itoa(rem)+" removed")
			if add == 0 && rem == 0 {
				ev.Text = c.Label + " changed (whitespace only)"
			}
			ev.Data = map[string]any{"diff": d, "added": add, "removed": rem}
		default:
			ev.Text = c.Label + " changed"
		}
		ev.Data = withField(ev.Data, "file", c.Path)
		m.a.emit("configs", ev)
	}
	m.a.ok("configs")
}

func withField(m map[string]any, k string, v any) map[string]any {
	if m == nil {
		m = map[string]any{}
	}
	m[k] = v
	return m
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return strconv.Itoa(n) + " " + word + "s"
}

func (m *configMon) load(f *cfgFile) {
	fi, err := os.Stat(f.c.Path)
	if err != nil || fi.IsDir() {
		f.exists, f.content, f.hash, f.text, f.mod, f.size = false, nil, "", false, time.Time{}, 0
		return
	}
	f.exists, f.mod, f.size = true, fi.ModTime(), fi.Size()
	b, err := readShared(f.c.Path, maxCfgSize+1)
	if err != nil {
		return
	}
	sum := sha1.Sum(b)
	f.hash = hex.EncodeToString(sum[:])
	f.text = len(b) <= maxCfgSize && !bytes.Contains(b, []byte{0})
	if f.text {
		b = bytes.TrimPrefix(b, []byte("\xef\xbb\xbf"))
		s := strings.ReplaceAll(string(b), "\r\n", "\n")
		f.content = strings.Split(s, "\n")
	} else {
		f.content = nil
	}
}

func readShared(p string, limit int64) ([]byte, error) {
	fh, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer fh.Close()
	return io.ReadAll(io.LimitReader(bufio.NewReader(fh), limit))
}

// ---------------------------------------------------------------- diff

var secretLine = regexp.MustCompile(`(?i)((?:token|password|passwd|pwd|secret|api[_-]?key|apikey|_auth|authorization|credential|private[_-]?key)[\w."'-]*\s*["']?\s*[:=]\s*)(.+)`)

// maskSecrets hides the value on lines that look like they hold a secret.
func maskSecrets(s string) string {
	return secretLine.ReplaceAllString(s, "${1}•••••• (hidden)")
}

// diffLines returns a readable diff ("- old", "+ new", "  context") with a
// little context around each change, plus the number of lines added and removed.
func diffLines(a, b []string) (string, int, int) {
	type op struct {
		kind byte // ' ', '-', '+'
		text string
	}
	pre := 0
	for pre < len(a) && pre < len(b) && a[pre] == b[pre] {
		pre++
	}
	suf := 0
	for suf < len(a)-pre && suf < len(b)-pre && a[len(a)-1-suf] == b[len(b)-1-suf] {
		suf++
	}
	ma, mb := a[pre:len(a)-suf], b[pre:len(b)-suf]
	var ops []op
	for _, l := range a[:pre] {
		ops = append(ops, op{' ', l})
	}
	if len(ma)*len(mb) <= 300000 {
		// Longest common subsequence on the changed middle.
		n, m := len(ma), len(mb)
		dp := make([]int32, (n+1)*(m+1))
		at := func(i, j int) *int32 { return &dp[i*(m+1)+j] }
		for i := n - 1; i >= 0; i-- {
			for j := m - 1; j >= 0; j-- {
				if ma[i] == mb[j] {
					*at(i, j) = *at(i+1, j+1) + 1
				} else if *at(i+1, j) >= *at(i, j+1) {
					*at(i, j) = *at(i+1, j)
				} else {
					*at(i, j) = *at(i, j+1)
				}
			}
		}
		i, j := 0, 0
		for i < n || j < m {
			switch {
			case i < n && j < m && ma[i] == mb[j]:
				ops = append(ops, op{' ', ma[i]})
				i++
				j++
			case j < m && (i == n || *at(i, j+1) > *at(i+1, j)):
				ops = append(ops, op{'+', mb[j]})
				j++
			default:
				ops = append(ops, op{'-', ma[i]})
				i++
			}
		}
	} else {
		for _, l := range ma {
			ops = append(ops, op{'-', l})
		}
		for _, l := range mb {
			ops = append(ops, op{'+', l})
		}
	}
	for _, l := range b[len(b)-suf:] {
		ops = append(ops, op{' ', l})
	}

	const ctx = 2
	keep := make([]bool, len(ops))
	added, removed := 0, 0
	for i, o := range ops {
		if o.kind == ' ' {
			continue
		}
		if o.kind == '+' {
			added++
		} else {
			removed++
		}
		for k := i - ctx; k <= i+ctx; k++ {
			if k >= 0 && k < len(ops) {
				keep[k] = true
			}
		}
	}
	var out []string
	gap := false
	for i, o := range ops {
		if !keep[i] {
			gap = true
			continue
		}
		if gap && len(out) > 0 {
			out = append(out, "  ⋯")
		}
		gap = false
		if len(out) >= 400 {
			out = append(out, "  ⋯ (diff cut short)")
			break
		}
		t := o.text
		if len(t) > 400 {
			t = t[:400] + "…"
		}
		out = append(out, string(o.kind)+" "+maskSecrets(t))
	}
	return strings.Join(out, "\n"), added, removed
}
