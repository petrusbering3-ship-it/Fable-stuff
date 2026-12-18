//go:build windows

package main

// Files created, changed, renamed or deleted in the folders you choose, and
// downloads (with the website each came from), plus the Startup folders.

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

type fileChange struct {
	root   string
	path   string
	action uint32 // 1 added, 2 removed, 3 modified, 4 renamed from, 5 renamed to
	from   string // for renames
	at     time.Time
}

type fileMon struct {
	a       *agent
	mu      sync.Mutex
	watched map[string]windows.Handle // folder -> directory handle
	ch      chan fileChange
	pending map[string]*fileChange
}

func startFileMon(a *agent) {
	m := &fileMon{a: a, watched: map[string]windows.Handle{}, ch: make(chan fileChange, 4096), pending: map[string]*fileChange{}}
	m.sync()
	a.onConfigChange(m.sync)
	go m.aggregate()
}

// sync starts and stops folder watchers to match the settings.
func (m *fileMon) sync() {
	m.mu.Lock()
	defer m.mu.Unlock()
	want := map[string]bool{}
	for _, f := range m.a.folders() {
		want[strings.ToLower(filepath.Clean(f))] = true
	}
	for f, h := range m.watched {
		if !want[strings.ToLower(f)] {
			windows.CancelIoEx(h, nil)
			windows.CloseHandle(h)
			delete(m.watched, f)
		}
	}
	var missing []string
	for _, f := range m.a.folders() {
		f = filepath.Clean(f)
		if _, ok := m.watched[f]; ok {
			continue
		}
		p, _ := windows.UTF16PtrFromString(f)
		h, err := windows.CreateFile(p, windows.FILE_LIST_DIRECTORY,
			windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
			windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
		if err != nil {
			missing = append(missing, f)
			continue
		}
		m.watched[f] = h
		go m.watch(f, h)
	}
	if len(missing) > 0 {
		m.a.setStatus("files", "limited", "Can't watch: "+strings.Join(missing, ", "))
	} else if len(m.watched) == 0 {
		m.a.setStatus("files", "limited", "No folders chosen.")
	} else {
		m.a.setStatus("files", "ok", "")
	}
}

func (m *fileMon) watch(root string, h windows.Handle) {
	defer func() {
		if r := recover(); r != nil {
			m.a.setStatus("files", "error", fmt.Sprintf("watching %s stopped after an internal error: %v", root, r))
		}
	}()
	buf := make([]byte, 64<<10)
	const mask = windows.FILE_NOTIFY_CHANGE_FILE_NAME | windows.FILE_NOTIFY_CHANGE_DIR_NAME |
		windows.FILE_NOTIFY_CHANGE_LAST_WRITE | windows.FILE_NOTIFY_CHANGE_SIZE
	for {
		var n uint32
		err := windows.ReadDirectoryChanges(h, &buf[0], uint32(len(buf)), true, mask, &n, nil, 0)
		select {
		case <-m.a.quitCh:
			return
		default:
		}
		if err != nil {
			return // closed (folder removed from the list) or folder gone
		}
		now := time.Now()
		if n == 0 { // too many changes at once for the buffer
			m.ch <- fileChange{root: root, path: root, action: 0, at: now}
			continue
		}
		var renameFrom string
		off := 0
		for {
			next := *(*uint32)(unsafe.Pointer(&buf[off]))
			action := *(*uint32)(unsafe.Pointer(&buf[off+4]))
			nameLen := *(*uint32)(unsafe.Pointer(&buf[off+8]))
			name := windows.UTF16ToString(unsafe.Slice((*uint16)(unsafe.Pointer(&buf[off+12])), nameLen/2))
			full := filepath.Join(root, name)
			switch action {
			case 4:
				renameFrom = full
			case 5:
				m.ch <- fileChange{root: root, path: full, action: 5, from: renameFrom, at: now}
				renameFrom = ""
			default:
				m.ch <- fileChange{root: root, path: full, action: action, at: now}
			}
			if next == 0 {
				break
			}
			off += int(next)
		}
	}
}

var (
	ignoredDirs  = []string{`\.git\`, `\node_modules\`, `\__pycache__\`, `\.vs\`, `\.venv\`, `\venv\`, `\.next\`, `\.cache\`, `\.idea\`, `\target\debug\`, `\target\release\`, `\$recycle.bin\`}
	partialExts  = setOf(".crdownload", ".part", ".partial", ".download", ".tmp", ".opdownload", ".!ut")
	ignoredNames = setOf("desktop.ini", "thumbs.db", ".ds_store")
	programExts  = setOf(".exe", ".msi", ".msix", ".appx", ".bat", ".cmd", ".ps1", ".vbs", ".js", ".jse", ".wsf", ".scr", ".jar", ".com", ".hta", ".lnk", ".reg", ".iso", ".img", ".vhd")
)

func ignoredPath(p string) bool {
	lp := strings.ToLower(p)
	base := filepath.Base(lp)
	if ignoredNames[base] || strings.HasPrefix(base, "~$") || strings.HasPrefix(base, ".~") || strings.HasSuffix(base, "~") || partialExts[filepath.Ext(base)] {
		return true
	}
	for _, d := range ignoredDirs {
		if strings.Contains(lp+`\`, d) {
			return true
		}
	}
	return false
}

// aggregate waits until a file has been quiet for a moment before logging it,
// so a download or a save shows up once, and turns a flood of changes into a
// single line.
func (m *fileMon) aggregate() {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case c := <-m.ch:
			if c.action == 0 {
				m.a.emit("files", pcEv{Event: "ManyFileChanges", Cat: "file", App: filepath.Base(c.root), Path: c.root,
					Text: "Too many changes at once in " + c.root + " to list them all"})
				continue
			}
			// A rename from a temporary name (x.crdownload -> x) still counts,
			// because the new name isn't ignored.
			if ignoredPath(c.path) {
				continue
			}
			key := strings.ToLower(c.path)
			if p, ok := m.pending[key]; ok {
				switch {
				case p.action == 1 && c.action == 2:
					delete(m.pending, key) // created and deleted again: nothing to tell
					continue
				case p.action == 1 || p.action == 5:
					p.at = c.at // still being written
					if c.action == 2 {
						p.action = 2
					}
					continue
				}
			}
			cc := c
			m.pending[key] = &cc
		case <-t.C:
			m.flush(false)
		case <-m.a.quitCh:
			return
		}
	}
}

func (m *fileMon) flush(all bool) {
	now := time.Now()
	var ready []*fileChange
	for k, c := range m.pending {
		if all || now.Sub(c.at) >= 2*time.Second {
			ready = append(ready, c)
			delete(m.pending, k)
		}
	}
	if len(ready) == 0 {
		return
	}
	sort.Slice(ready, func(i, j int) bool { return ready[i].at.Before(ready[j].at) })
	// A flood (a project build, an unzip, a sync): one line per folder.
	if len(ready) > 40 {
		byDir := map[string][]*fileChange{}
		for _, c := range ready {
			byDir[c.root] = append(byDir[c.root], c)
		}
		for root, cs := range byDir {
			counts := map[string]int{}
			dir := filepath.Dir(cs[0].path)
			for _, c := range cs {
				counts[actionWord(c.action)]++
				dir = commonDir(dir, filepath.Dir(c.path))
			}
			var parts []string
			for _, w := range []string{"created", "changed", "deleted", "renamed"} {
				if counts[w] > 0 {
					parts = append(parts, fmt.Sprintf("%d %s", counts[w], w))
				}
			}
			if !strings.HasPrefix(strings.ToLower(dir), strings.ToLower(root)) {
				dir = root
			}
			m.a.emit("files", pcEv{Event: "ManyFileChanges", Cat: "file", App: filepath.Base(root), Path: dir,
				Text: fmt.Sprintf("%d files in %s: %s", len(cs), dir, strings.Join(parts, ", ")), Data: map[string]any{"count": len(cs)}})
		}
		return
	}
	downloads := strings.ToLower(filepath.Clean(downloadsFolder()))
	for _, c := range ready {
		inDownloads := strings.EqualFold(filepath.Clean(c.root), downloads) || strings.HasPrefix(strings.ToLower(c.path), downloads+`\`)
		fi, err := os.Stat(c.path)
		if c.action == 3 && (err != nil || fi.IsDir()) {
			continue // folder "changed" means something inside changed
		}
		created := c.action == 1 || (c.action == 5 && (c.from == "" || ignoredPath(c.from)))
		if inDownloads && created && err == nil && !fi.IsDir() && filepath.Dir(c.path) == filepath.Clean(downloadsFolder()) {
			go m.a.safely("files", func() { m.download(c.path, fi.Size()) })
			continue
		}
		ev := pcEv{Cat: "file", App: filepath.Base(c.root), Path: c.path, Data: map[string]any{}}
		kind := "File"
		if err == nil && fi.IsDir() {
			kind = "Folder"
		}
		switch {
		case created:
			ev.Event, ev.Text = "FileCreated", kind+" created: "+c.path
		case c.action == 2:
			ev.Event, ev.Text = "FileDeleted", "Deleted: "+c.path
		case c.action == 3:
			ev.Event, ev.Text = "FileChanged", "Changed: "+c.path
		case c.action == 5:
			ev.Event, ev.Text = "FileRenamed", fmt.Sprintf("Renamed: %s → %s", c.from, filepath.Base(c.path))
			ev.Data["from"] = c.from
		}
		if err == nil && !fi.IsDir() {
			ev.Data["bytes"] = fi.Size()
		}
		m.a.emit("files", ev)
	}
}

func actionWord(a uint32) string {
	switch a {
	case 1:
		return "created"
	case 2:
		return "deleted"
	case 5:
		return "renamed"
	}
	return "changed"
}

func commonDir(a, b string) string {
	for !strings.HasPrefix(strings.ToLower(b)+`\`, strings.ToLower(a)+`\`) {
		p := filepath.Dir(a)
		if p == a {
			return a
		}
		a = p
	}
	return a
}

// download logs a finished download with the site it came from. Browsers
// record that in the file's Zone.Identifier stream ("Mark of the Web").
func (m *fileMon) download(path string, size int64) {
	time.Sleep(500 * time.Millisecond) // the browser writes the stream just after the file
	zone := map[string]string{}
	if f, err := os.Open(path + ":Zone.Identifier"); err == nil {
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			if k, v, ok := strings.Cut(strings.TrimSpace(sc.Text()), "="); ok {
				zone[k] = v
			}
		}
		f.Close()
	}
	src := firstNonEmpty(zone["HostUrl"], zone["ReferrerUrl"])
	text := fmt.Sprintf("Downloaded %s (%s)", filepath.Base(path), humanBytes(uint64(size)))
	if src != "" {
		text += " from " + src
	}
	ev := pcEv{Event: "Downloaded", Cat: "download", App: "Downloads", Path: path, Text: text,
		Data: map[string]any{"bytes": size, "url": zone["HostUrl"], "referrer": zone["ReferrerUrl"], "zone": zone["ZoneId"]}}
	if programExts[strings.ToLower(filepath.Ext(path))] {
		ev.Risk = "downloaded a program or script"
	}
	m.a.emit("files", ev)
}

// ---------------------------------------------------------------- Startup folders

func startStartupFolderMon(a *agent) {
	dirs := []string{
		filepath.Join(os.Getenv("APPDATA"), `Microsoft\Windows\Start Menu\Programs\Startup`),
		filepath.Join(os.Getenv("ProgramData"), `Microsoft\Windows\Start Menu\Programs\StartUp`),
	}
	list := func() map[string]bool {
		m := map[string]bool{}
		for _, d := range dirs {
			es, _ := os.ReadDir(d)
			for _, e := range es {
				if !strings.EqualFold(e.Name(), "desktop.ini") {
					m[filepath.Join(d, e.Name())] = true
				}
			}
		}
		return m
	}
	key := "startupfolders"
	a.state.mu.Lock()
	savedStr, hadSaved := a.state.Seen[key]
	a.state.mu.Unlock()
	save := func(m map[string]bool) {
		var ks []string
		for k := range m {
			ks = append(ks, k)
		}
		sort.Strings(ks)
		a.state.mu.Lock()
		a.state.Seen[key] = strings.Join(ks, "\n")
		a.state.mu.Unlock()
	}
	report := func(old, cur map[string]bool, late bool) {
		for p := range cur {
			if !old[p] {
				a.emit("startup", pcEv{Event: "StartupAdded", Cat: "startup", App: "Startup folder", Path: p, Late: late,
					Text: "New program in the Startup folder: " + filepath.Base(p), Risk: "starts automatically with Windows"})
			}
		}
		for p := range old {
			if !cur[p] {
				a.emit("startup", pcEv{Event: "StartupRemoved", Cat: "startup", App: "Startup folder", Path: p, Late: late,
					Text: "Removed from the Startup folder: " + filepath.Base(p)})
			}
		}
	}
	prev := list()
	if hadSaved {
		old := map[string]bool{}
		for _, p := range strings.Split(savedStr, "\n") {
			if p != "" {
				old[p] = true
			}
		}
		report(old, prev, true)
	}
	save(prev)
	a.every("startup", 15*time.Second, func() {
		cur := list()
		report(prev, cur, false)
		if len(cur) != len(prev) || fmt.Sprint(cur) != fmt.Sprint(prev) {
			save(cur)
		}
		prev = cur
	})
}
