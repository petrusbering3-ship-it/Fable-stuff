// CardSwap: design a custom card image on your PC and talk to your iPhone over USB.
// Single dependency-free exe. Serves a local-only web UI and opens it in your browser.
package main

import (
	"embed"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

//go:embed index.html
var ui embed.FS

type reply map[string]any

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

// tool finds a libimobiledevice binary on PATH or next to the exe (./tools).
func tool(name string) (string, bool) {
	if p, err := exec.LookPath(name); err == nil {
		return p, true
	}
	exe, _ := os.Executable()
	for _, c := range []string{name + ".exe", name} {
		p := filepath.Join(filepath.Dir(exe), "tools", c)
		if _, err := os.Stat(p); err == nil {
			return p, true
		}
	}
	return "", false
}

func run(timeout time.Duration, name string, args ...string) (string, error) {
	p, ok := tool(name)
	if !ok {
		return "", os.ErrNotExist
	}
	cmd := exec.Command(p, args...)
	done := make(chan struct{})
	var out []byte
	var err error
	go func() { out, err = cmd.CombinedOutput(); close(done) }()
	select {
	case <-done:
	case <-time.After(timeout):
		cmd.Process.Kill()
		return string(out), os.ErrDeadlineExceeded
	}
	return string(out), err
}

func device(w http.ResponseWriter, r *http.Request) {
	if _, ok := tool("idevice_id"); !ok {
		writeJSON(w, reply{"state": "notools", "msg": "USB tools not found. Install iTunes (or Apple Devices from the Microsoft Store) for the Apple USB driver, then put libimobiledevice's idevice_id.exe, ideviceinfo.exe and idevicebackup2.exe in a 'tools' folder next to CardSwap.exe."})
		return
	}
	ids, _ := run(8*time.Second, "idevice_id", "-l")
	id := strings.TrimSpace(strings.SplitN(strings.TrimSpace(ids), "\n", 2)[0])
	if id == "" {
		writeJSON(w, reply{"state": "nodevice", "msg": "No iPhone found. Plug it in, unlock it and tap Trust."})
		return
	}
	info, err := run(10*time.Second, "ideviceinfo", "-u", id)
	if err != nil {
		writeJSON(w, reply{"state": "locked", "id": id, "msg": "iPhone found but not trusted/unlocked. Unlock it and tap Trust."})
		return
	}
	get := func(k string) string {
		for _, l := range strings.Split(info, "\n") {
			if strings.HasPrefix(l, k+":") {
				return strings.TrimSpace(strings.TrimPrefix(l, k+":"))
			}
		}
		return ""
	}
	writeJSON(w, reply{"state": "ok", "id": id, "name": get("DeviceName"), "model": get("ProductType"), "ios": get("ProductVersion")})
}

// backup makes a full local backup of the phone. It never modifies the phone.
func backup(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", 405)
		return
	}
	home, _ := os.UserHomeDir()
	dir := filepath.Join(home, "CardSwapBackups")
	os.MkdirAll(dir, 0o755)
	out, err := run(30*time.Minute, "idevicebackup2", "backup", dir)
	if err != nil {
		writeJSON(w, reply{"ok": false, "msg": "Backup failed: " + err.Error(), "log": out})
		return
	}
	writeJSON(w, reply{"ok": true, "msg": "Backup saved in " + dir, "dir": dir})
}

func main() {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/device", device)
	mux.HandleFunc("/api/backup", backup)
	mux.Handle("/", http.FileServerFS(ui))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		panic(err)
	}
	url := "http://" + ln.Addr().String() + "/"
	go func() {
		time.Sleep(300 * time.Millisecond)
		switch runtime.GOOS {
		case "windows":
			exec.Command("rundll32", "url.dll,FileProtocolHandler", url).Start()
		case "darwin":
			exec.Command("open", url).Start()
		default:
			exec.Command("xdg-open", url).Start()
		}
	}()
	println("CardSwap running at", url, "- close this window to quit")
	http.Serve(ln, mux)
}
