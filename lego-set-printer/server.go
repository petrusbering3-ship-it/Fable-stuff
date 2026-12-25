package main

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed ui.html
var uiHTML string

const bambuPage = "https://bambulab.com/en/download/studio"

// Status is what the window polls while something is going on.
type Status struct {
	Ready   bool    `json:"ready"`   // data is on this PC
	Updated string  `json:"updated"` // date of the data
	Busy    string  `json:"busy"`    // "", "data", "make", "test"
	Text    string  `json:"text"`
	Done    int     `json:"done"`
	Total   int     `json:"total"`
	Error   string  `json:"error"`
	Result  *Result `json:"result,omitempty"`
	JobID   int     `json:"job"`
	Bambu   bool    `json:"bambu"`
}

// ColorUse is one colour of a set and the filament it will be printed in.
type ColorUse struct {
	ID    int    `json:"id"`
	Name  string `json:"name"`
	RGB   string `json:"rgb"`
	Trans bool   `json:"trans"`
	Qty   int    `json:"qty"`
	To    int    `json:"to"`   // the closest filament, -1 if there is none
	Same  bool   `json:"same"` // the filament looks the same as the real colour
}

type SetView struct {
	SetInfo
	Number   string   `json:"number"`
	Guide    string   `json:"guide"`
	Rows     []Row    `json:"rows"`
	Minifigs int      `json:"minifigs"`
	SubSets  []string `json:"subSets"`
	Bricks   int      `json:"bricks"`
	Spares   int      `json:"spares"`

	Colors []ColorUse `json:"colors"`
}

func (s SetInfo) MarshalJSON() ([]byte, error) { return json.Marshal(s.asMap()) }
func (s SetInfo) asMap() map[string]any {
	return map[string]any{"num": s.Num, "name": s.Name, "year": s.Year, "img": s.Img, "parts": s.Parts}
}
func (v SetView) MarshalJSON() ([]byte, error) {
	m := v.SetInfo.asMap()
	m["number"], m["guide"], m["rows"], m["minifigs"] = v.Number, v.Guide, v.Rows, v.Minifigs
	m["colors"] = v.Colors
	m["subSets"], m["bricks"], m["spares"] = v.SubSets, v.Bricks, v.Spares
	return json.Marshal(m)
}

type App struct {
	dir string // data
	out string // print files
	key string // secret between this program and its own window

	mu     sync.Mutex
	st     Status
	lib    *Library
	set    *SetView
	prefs  Settings
	pics   map[int][]byte // plate pictures of the last result
	cancel context.CancelFunc

	libUse sync.RWMutex // held for reading while the library is in use

	drawing sync.Mutex

	liveMu sync.Mutex
	live   int
	gone   *time.Timer
	quit   chan struct{}
}

func newApp(dir, out string) *App {
	b := make([]byte, 16)
	rand.Read(b)
	a := &App{dir: dir, out: out, key: hex.EncodeToString(b), prefs: loadSettings(dir), quit: make(chan struct{})}
	a.gone = time.AfterFunc(5*time.Minute, a.stop) // nobody ever opened the window
	return a
}

func (a *App) stop() {
	a.mu.Lock()
	if a.cancel != nil {
		a.cancel()
	}
	a.mu.Unlock()
	select {
	case <-a.quit:
	default:
		close(a.quit)
	}
}

// start opens saved data, or downloads it on the first run.
func (a *App) start() {
	if !haveData(a.dir) {
		a.updateData()
		return
	}
	a.job("data", func(ctx context.Context, p progressFn) error {
		p("Opening the brick library", 0, 0)
		lib, err := openLibrary(a.dir)
		if err != nil {
			return fmt.Errorf("The saved brick data is damaged. Press \"Update data\" to download it again. (%w)", err)
		}
		a.setLibrary(lib, loadMeta(a.dir).Updated)
		return nil
	})
}

func (a *App) setLibrary(lib *Library, t time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.lib = lib
	a.st.Ready = lib != nil
	a.st.Updated = ""
	if !t.IsZero() {
		a.st.Updated = t.Format("2 January 2006")
	}
}

func (a *App) updateData() bool {
	return a.job("data", func(ctx context.Context, p progressFn) error {
		p("Contacting rebrickable.com", 0, 0)
		meta, fresh, err := download(ctx, a.dir, p)
		if err != nil {
			return err
		}
		p("Getting the data ready", 0, 0)
		a.libUse.Lock() // wait until nobody reads the old files
		defer a.libUse.Unlock()
		a.mu.Lock()
		old := a.lib
		a.lib = nil
		a.set = nil
		a.mu.Unlock()
		old.Close()
		lib, err := install(a.dir, meta, fresh)
		if err != nil {
			if lib2, err2 := openLibrary(a.dir); err2 == nil { // the previous data still works
				a.setLibrary(lib2, loadMeta(a.dir).Updated)
			} else {
				a.setLibrary(nil, time.Time{})
			}
			return fmt.Errorf("The downloaded data could not be used. Please try again later. (%w)", err)
		}
		a.setLibrary(lib, meta.Updated)
		return nil
	})
}

// job runs one long task at a time in the background.
func (a *App) job(kind string, fn func(ctx context.Context, p progressFn) error) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.st.Busy != "" {
		return false
	}
	ctx, cancel := context.WithCancel(context.Background())
	a.cancel = cancel
	a.st.Busy, a.st.Text, a.st.Done, a.st.Total, a.st.Error = kind, "", 0, 0, ""
	a.st.Result = nil
	a.pics = map[int][]byte{}
	a.st.JobID++
	go func() {
		defer cancel()
		err := func() (err error) {
			defer func() {
				if r := recover(); r != nil {
					err = fmt.Errorf("Something unexpected went wrong. Please try again. (%v)", r)
				}
			}()
			return fn(ctx, func(t string, d, n int) {
				a.mu.Lock()
				a.st.Text, a.st.Done, a.st.Total = t, d, n
				a.mu.Unlock()
			})
		}()
		a.mu.Lock()
		defer a.mu.Unlock()
		a.st.Busy = ""
		if err != nil && ctx.Err() == nil { // a cancelled job is not an error
			a.st.Error = err.Error()
		}
	}()
	return true
}

func setNumber(num string) string { return strings.TrimSuffix(num, "-1") }

func (a *App) lookup(q string) (*SetView, error) {
	a.libUse.RLock()
	defer a.libUse.RUnlock()
	a.mu.Lock()
	lib := a.lib
	a.mu.Unlock()
	if lib == nil {
		return nil, errors.New("The brick data is not ready yet. Wait until the download is finished.")
	}
	s, err := lib.cat.FindSet(q)
	if err != nil {
		return nil, fmt.Errorf("There is no set with number %q. Check the number on the box or the instructions. Brand new sets may need \"Update data\" first.", strings.TrimSpace(q))
	}
	inv, err := lib.cat.Inventory(s.Num)
	if err != nil {
		return nil, fmt.Errorf("The part list could not be read. Press \"Update data\" and try again. (%w)", err)
	}
	if len(inv.Lines) == 0 {
		return nil, fmt.Errorf("Rebrickable has no part list for %s %s yet.", s.Num, s.Name)
	}
	a.mu.Lock()
	prefs := a.prefs
	a.mu.Unlock()
	v := &SetView{SetInfo: s, Number: setNumber(s.Num), Minifigs: inv.Minifigs, SubSets: inv.SubSets}
	v.Guide = "https://www.lego.com/en-us/service/building-instructions/" + strings.SplitN(s.Num, "-", 2)[0]
	for _, l := range inv.Lines {
		r := lib.res.Resolve(l)
		v.Rows = append(v.Rows, r)
		v.Bricks += r.Qty
		v.Spares += r.Spare
	}
	sort.SliceStable(v.Rows, func(i, j int) bool {
		if v.Rows[i].Color != v.Rows[j].Color {
			return v.Rows[i].Color < v.Rows[j].Color
		}
		return v.Rows[i].Name < v.Rows[j].Name
	})
	v.Colors = colorUse(lib.cat, v.Rows, prefs.Filaments)
	a.mu.Lock()
	a.set = v
	a.mu.Unlock()
	return v, nil
}

// colorUse lists the colours of a set and suggests the closest filament for each.
func colorUse(cat *Catalog, rows []Row, fil []Filament) (out []ColorUse) {
	pick := matcher(fil)
	at := map[int]int{}
	for _, r := range rows {
		for _, p := range r.Pieces {
			i, ok := at[p.Color]
			if !ok {
				i = len(out)
				at[p.Color] = i
				c := cat.colors[p.Color]
				m := pick(c)
				u := ColorUse{ID: p.Color, Name: c.Name, RGB: c.RGB, Trans: c.Trans, To: m.To, Same: m.good()}
				out = append(out, u)
			}
			out[i].Qty += p.Qty * (r.Qty + r.Spare)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Qty > out[j].Qty })
	return out
}

// makeSet makes the plates. to says which filament each colour is printed in; a colour
// that is not in it keeps its original colour.
func (a *App) makeSet(num string, keys []string, to map[int]int, layout string, hard bool) error {
	a.mu.Lock()
	v, lib, fil := a.set, a.lib, a.prefs.Filaments
	a.mu.Unlock()
	if v == nil || v.Num != num || lib == nil {
		return errors.New("Please search for the set again.")
	}
	tick := map[string]bool{}
	for _, k := range keys {
		tick[k] = true
	}
	colorOf := func(id int) Color {
		if i, ok := to[id]; ok && i >= 0 && i < len(fil) {
			return filamentColor(i, fil[i])
		}
		return lib.cat.colors[id]
	}
	var wants []want
	for _, r := range v.Rows {
		if !tick[r.Key] {
			continue
		}
		for _, p := range r.Pieces {
			wants = append(wants, want{file: p.File, name: p.Name, color: colorOf(p.Color), tpu: p.TPU && !hard, qty: p.Qty * (r.Qty + r.Spare)})
		}
	}
	if len(wants) == 0 {
		return errors.New("Tick at least one brick first.")
	}
	ok := a.job("make", func(ctx context.Context, p progressFn) error {
		a.libUse.RLock()
		defer a.libUse.RUnlock()
		folder := filepath.Join(a.out, safeName(v.Number+" "+v.Name))
		res, err := lib.mk.make(ctx, v.Number, v.Number+" "+v.Name, folder, layout, wants, p)
		if err != nil {
			return err
		}
		writeList(res, v, tick, colorOf)
		a.mu.Lock()
		a.st.Result = res
		a.mu.Unlock()
		return nil
	})
	if !ok {
		return errors.New("Please wait until the current job is finished.")
	}
	return nil
}

// writeList saves a plain text overview next to the plates.
func writeList(res *Result, v *SetView, tick map[string]bool, colorOf func(int) Color) {
	if len(res.Plates) == 0 {
		return
	}
	var b strings.Builder
	f := func(s string, x ...any) { fmt.Fprintf(&b, s+"\r\n", x...) }
	f("%s %s", v.Number, v.Name)
	f("Made with LEGO Set Printer on %s", time.Now().Format("2 January 2006 15:04"))
	f("")
	f("%d bricks on %d plates. Print each plate in the filament colour shown.", res.Bricks, len(res.Plates))
	f("")
	for _, p := range res.Plates {
		f("[ ] %-60s %4d bricks, up to %.0f g", p.File, p.Bricks, p.Grams)
	}
	head := false
	for _, c := range v.Colors {
		if to := colorOf(c.ID); to.ID != c.ID {
			if !head {
				f("")
				f("COLOURS")
				head = true
			}
			f("  %4d x %s is printed in %s", c.Qty, c.Name, to.Name)
		}
	}
	sec := func(title string, l []Issue) {
		if len(l) > 0 {
			f("")
			f("%s", title)
			for _, i := range l {
				f("  %3d x %s: %s", i.Qty, i.Brick, i.Text)
			}
		}
	}
	sec("COULD NOT BE MADE", res.Failed)
	sec("TOO BIG FOR THE PRINTER", res.TooBig)
	sec("LOOK AT THESE BEFORE PRINTING", res.Check)
	sec("SUPPORTS ARE SWITCHED ON FOR THESE", res.Support)
	head = false
	for _, r := range v.Rows {
		if !tick[r.Key] {
			if !head {
				f("")
				f("NOT INCLUDED IN THE PRINT FILES")
				head = true
			}
			why := r.Reason
			if why == "" {
				why = "Unticked"
			}
			f("  %3d x %s (%s), %s: %s", r.Qty+r.Spare, r.Name, r.Part, r.Color, why)
		}
	}
	if v.Minifigs > 0 {
		f("")
		f("Minifigures left out: %d", v.Minifigs)
	}
	os.WriteFile(filepath.Join(res.Folder, v.Number+" - print list.txt"), []byte(b.String()), 0o644)
}

func (a *App) makeTest() error {
	a.mu.Lock()
	lib := a.lib
	a.mu.Unlock()
	if lib == nil {
		return errors.New("The brick data is not ready yet. Wait until the download is finished.")
	}
	ok := a.job("test", func(ctx context.Context, p progressFn) error {
		a.libUse.RLock()
		defer a.libUse.RUnlock()
		w := []want{{file: "parts/3001.dat", name: "Brick 2 x 4", color: Color{ID: -100, Name: "Any color", RGB: "E3000B"}, qty: 2}}
		res, err := lib.mk.make(ctx, "Test bricks", "Test bricks", filepath.Join(a.out, "Test bricks"), "full", w, p)
		if err != nil {
			return err
		}
		a.mu.Lock()
		a.st.Result = res
		a.mu.Unlock()
		return nil
	})
	if !ok {
		return errors.New("Please wait until the current job is finished.")
	}
	return nil
}

// platePicture draws a plate the first time somebody looks at it.
func (a *App) platePicture(job, plate string) []byte {
	i, err := strconv.Atoi(plate)
	a.mu.Lock()
	res, pics := a.st.Result, a.pics
	if err != nil || res == nil || job != strconv.Itoa(a.st.JobID) || i < 0 || i >= len(res.Plates) {
		a.mu.Unlock()
		return nil
	}
	b := pics[i]
	a.mu.Unlock()
	if b != nil {
		return b
	}
	a.drawing.Lock() // one at a time: a picture needs a lot of memory
	defer a.drawing.Unlock()
	b, err = picture(&res.Plates[i])
	if err != nil {
		return nil
	}
	a.mu.Lock()
	pics[i] = b
	a.mu.Unlock()
	return b
}

// ---- web part ---------------------------------------------------------------

func (a *App) handler(port int) http.Handler {
	mux := http.NewServeMux()
	reply := func(w http.ResponseWriter, v any, err error) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		if err != nil {
			v = map[string]string{"error": err.Error()}
		}
		json.NewEncoder(w).Encode(v)
	}
	type fn = func(w http.ResponseWriter, r *http.Request)
	api := func(p string, h fn) {
		mux.HandleFunc(p, func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Key") != a.key && !(p == "GET /api/plate" && r.URL.Query().Get("k") == a.key) {
				http.Error(w, "no", http.StatusForbidden)
				return
			}
			h(w, r)
		})
	}
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("k") != a.key {
			http.Error(w, "Please start LegoSetPrinter.exe again.", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; img-src 'self' https: data:; style-src 'unsafe-inline'; script-src 'unsafe-inline'; connect-src 'self'")
		fmt.Fprint(w, strings.Replace(uiHTML, "__KEY__", a.key, 1))
	})
	mux.HandleFunc("GET /favicon.ico", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
	api("GET /api/ping", func(w http.ResponseWriter, r *http.Request) { reply(w, "ok", nil) })
	api("GET /api/alive", func(w http.ResponseWriter, r *http.Request) {
		// stays open as long as the window is open
		a.liveMu.Lock()
		a.live++
		a.gone.Stop()
		a.liveMu.Unlock()
		w.Write([]byte("."))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		select {
		case <-r.Context().Done():
		case <-a.quit:
		}
		a.liveMu.Lock()
		a.live--
		if a.live == 0 {
			a.gone.Reset(8 * time.Second)
		}
		a.liveMu.Unlock()
	})
	api("GET /api/status", func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		s := a.st
		a.mu.Unlock()
		if s.Busy == "" {
			s.Bambu = findBambu() != ""
		}
		reply(w, s, nil)
	})
	api("GET /api/set", func(w http.ResponseWriter, r *http.Request) {
		v, err := a.lookup(r.URL.Query().Get("q"))
		reply(w, v, err)
	})
	api("POST /api/make", func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			Set    string
			Keys   []string
			Colors map[int]int
			Layout string
			Hard   bool
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&q); err != nil {
			reply(w, nil, errors.New("Please search for the set again."))
			return
		}
		reply(w, "ok", a.makeSet(q.Set, q.Keys, q.Colors, q.Layout, q.Hard))
	})
	api("GET /api/sets", func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		lib, fil := a.lib, a.prefs.Filaments
		a.mu.Unlock()
		if lib == nil {
			reply(w, nil, errors.New("The brick data is not ready yet. Wait until the download is finished."))
			return
		}
		v := r.URL.Query()
		num := func(k string) int { n, _ := strconv.Atoi(v.Get(k)); return max(0, n) }
		cards, total := lib.all.Find(query{text: v.Get("q"), theme: v.Get("theme"), min: num("min"), max: num("max"),
			sort: v.Get("sort"), from: num("from"), count: 48, packs: v.Get("packs") == "1"}, fil)
		reply(w, map[string]any{"sets": cards, "total": total, "themes": lib.all.themes}, nil)
	})
	api("GET /api/settings", func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		s := a.prefs
		a.mu.Unlock()
		reply(w, s, nil)
	})
	api("POST /api/settings", func(w http.ResponseWriter, r *http.Request) {
		var s Settings
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&s); err != nil {
			reply(w, nil, errors.New("Those colors could not be saved. Try again."))
			return
		}
		s = s.clean()
		a.mu.Lock()
		a.prefs = s
		a.mu.Unlock()
		if err := saveSettings(a.dir, s); err != nil {
			reply(w, nil, fmt.Errorf("Your colors work now, but could not be saved for next time. (%w)", err))
			return
		}
		reply(w, s, nil)
	})
	api("GET /api/plate", func(w http.ResponseWriter, r *http.Request) {
		b := a.platePicture(r.URL.Query().Get("job"), r.URL.Query().Get("i"))
		if b == nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Cache-Control", "private, max-age=86400")
		w.Write(b)
	})
	api("POST /api/test", func(w http.ResponseWriter, r *http.Request) { reply(w, "ok", a.makeTest()) })
	api("POST /api/update", func(w http.ResponseWriter, r *http.Request) {
		if !a.updateData() {
			reply(w, nil, errors.New("Please wait until the current job is finished."))
			return
		}
		reply(w, "ok", nil)
	})
	api("POST /api/cancel", func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		if a.cancel != nil {
			a.cancel()
		}
		a.mu.Unlock()
		reply(w, "ok", nil)
	})
	api("POST /api/open", func(w http.ResponseWriter, r *http.Request) {
		// only files from the last result can be opened
		a.mu.Lock()
		res := a.st.Result
		a.mu.Unlock()
		if res == nil {
			reply(w, nil, errors.New("Make the print files first."))
			return
		}
		name := r.URL.Query().Get("file")
		if name == "" {
			reply(w, "ok", openFolder(res.Folder))
			return
		}
		for _, p := range res.Plates {
			if p.File != name {
				continue
			}
			full := filepath.Join(res.Folder, p.File)
			if _, err := os.Stat(full); err != nil {
				reply(w, nil, fmt.Errorf("%q is no longer in the folder. Press \"Make print files\" again.", p.File))
				return
			}
			exe := findBambu()
			if exe == "" {
				reply(w, map[string]string{"nobambu": bambuPage}, nil)
				return
			}
			if err := startProgram(exe, full); err != nil {
				reply(w, nil, fmt.Errorf("Bambu Studio did not start. (%w)", err))
				return
			}
			reply(w, "ok", nil)
			return
		}
		reply(w, nil, errors.New("That plate does not exist."))
	})
	hosts := map[string]bool{fmt.Sprintf("127.0.0.1:%d", port): true, fmt.Sprintf("localhost:%d", port): true}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !hosts[r.Host] { // other websites cannot reach this program
			http.Error(w, "no", http.StatusForbidden)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

type running struct {
	Port int
	Key  string
}

func (r running) url() string { return fmt.Sprintf("http://127.0.0.1:%d/?k=%s", r.Port, r.Key) }

// alreadyRunning finds a copy of the app that is still open.
func alreadyRunning(dir string) (running, bool) {
	var r running
	b, err := os.ReadFile(filepath.Join(dir, "running.json"))
	if err != nil || json.Unmarshal(b, &r) != nil || r.Port == 0 {
		return r, false
	}
	req, err := http.NewRequest("GET", fmt.Sprintf("http://127.0.0.1:%d/api/ping", r.Port), nil)
	if err != nil {
		return r, false
	}
	req.Header.Set("X-Key", r.Key)
	c := http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{}}
	resp, err := c.Do(req)
	if err != nil {
		return r, false
	}
	resp.Body.Close()
	return r, resp.StatusCode == 200
}

func run(dir, out string, show func(url string) error) error {
	if r, ok := alreadyRunning(dir); ok {
		return show(r.url())
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("Could not make the data folder %s. %w", dir, err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("The app could not start. %w", err)
	}
	a := newApp(dir, out)
	r := running{ln.Addr().(*net.TCPAddr).Port, a.key}
	b, _ := json.Marshal(r)
	info := filepath.Join(dir, "running.json")
	os.WriteFile(info, b, 0o600)
	defer os.Remove(info)
	srv := &http.Server{Handler: a.handler(r.Port)}
	go srv.Serve(ln)
	a.start()
	if err := show(r.url()); err != nil {
		return err
	}
	<-a.quit
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	srv.Shutdown(ctx)
	a.mu.Lock()
	a.lib.Close()
	a.mu.Unlock()
	return nil
}
