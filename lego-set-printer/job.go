package main

import (
	"context"
	"encoding/gob"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
)

// PlateInfo describes one saved plate for the app.
type PlateInfo struct {
	File   string  `json:"file"`
	Color  string  `json:"color"`
	RGB    string  `json:"rgb"`
	TPU    bool    `json:"tpu"`
	Trans  bool    `json:"trans"`
	No     int     `json:"no"`
	Of     int     `json:"of"`
	Bricks int     `json:"bricks"`
	Grams  float64 `json:"grams"`

	Items   []placed      `json:"-"`
	Objects []plateObject `json:"-"`
}

// Issue is something the user should know about a brick.
type Issue struct {
	Brick string `json:"brick"`
	Text  string `json:"text"`
	Qty   int    `json:"qty"`
}

type Result struct {
	Folder  string      `json:"folder"`
	Title   string      `json:"title"`
	Plates  []PlateInfo `json:"plates"`
	Bricks  int         `json:"bricks"`
	Failed  []Issue     `json:"failed"`  // could not be made
	TooBig  []Issue     `json:"tooBig"`  // do not fit the printer
	Support []Issue     `json:"support"` // need supports
	Brim    []Issue     `json:"brim"`    // stand on a small foot
	Check   []Issue     `json:"check"`   // the drawing was poor; look before printing
}

// want is a number of equal bricks to print.
type want struct {
	file  string
	name  string
	color Color
	tpu   bool
	qty   int
}

// Maker builds bricks and remembers them, in memory and on disk.
type Maker struct {
	ld    *LDraw
	cache string
}

const cacheVersion = "v1"

func (mk *Maker) model(key string) (*Model, error) {
	p := ""
	if mk.cache != "" {
		p = filepath.Join(mk.cache, safeName(strings.ReplaceAll(strings.TrimSuffix(key, ".dat"), "/", "_"))+"."+cacheVersion)
		if f, err := os.Open(p); err == nil {
			m := &Model{}
			err = gob.NewDecoder(f).Decode(m)
			f.Close()
			if err == nil && len(m.Mesh.F) > 0 {
				return m, nil
			}
		}
	}
	m, err := buildModel(mk.ld, key)
	if err != nil {
		return nil, err
	}
	if p != "" {
		os.MkdirAll(mk.cache, 0o755)
		if f, err := os.CreateTemp(mk.cache, "part"); err == nil {
			err = gob.NewEncoder(f).Encode(m)
			f.Close()
			if err == nil {
				err = os.Rename(f.Name(), p)
			}
			if err != nil {
				os.Remove(f.Name())
			}
		}
	}
	return m, nil
}

// safely turns a crash on one strange part into a normal error for that part.
func safely(fn func() (*Model, error)) (m *Model, err error) {
	defer func() {
		if r := recover(); r != nil {
			m, err = nil, fmt.Errorf("unexpected problem with this shape")
		}
	}()
	return fn()
}

type progressFn func(text string, done, total int)

// make builds all wanted bricks, sorts them by colour, packs them and saves the plates.
func (mk *Maker) make(ctx context.Context, number, title, folder, layout string, wants []want, progress progressFn) (*Result, error) {
	res := &Result{Folder: folder, Title: title}
	wants = mergeWants(wants)
	var files []string
	idx := map[string]int{}
	for _, w := range wants {
		if _, ok := idx[w.file]; !ok {
			idx[w.file] = len(files)
			files = append(files, w.file)
		}
	}
	models := make([]*Model, len(files))
	errs := make([]error, len(files))
	shapes := make([][]*shape, len(files))
	var done atomic.Int64
	var mu sync.Mutex
	progress("Making solid 3D bricks", 0, len(files))
	parallel(len(files), func(i int) {
		if ctx.Err() != nil {
			return
		}
		models[i], errs[i] = safely(func() (*Model, error) { return mk.model(files[i]) })
		if errs[i] == nil {
			shapes[i] = shapesOf(models[i])
		}
		n := int(done.Add(1))
		mu.Lock()
		progress("Making solid 3D bricks", n, len(files))
		mu.Unlock()
	})
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	type groupKey struct {
		id  int
		tpu bool
	}
	groups := map[groupKey][]want{}
	var order []groupKey
	issue := func(l *[]Issue, w want, text string) {
		*l = append(*l, Issue{w.name + ", " + w.color.Name, text, w.qty})
	}
	for _, w := range wants {
		i := idx[w.file]
		var big tooBig
		if errors.As(errs[i], &big) {
			issue(&res.TooBig, w, big.Error())
			continue
		}
		if errs[i] != nil {
			issue(&res.Failed, w, "Could not be made: "+errs[i].Error())
			continue
		}
		m := models[i]
		if shapes[i] == nil {
			issue(&res.TooBig, w, tooBig{m.Size}.Error())
			continue
		}
		if m.Uncertain {
			issue(&res.Check, w, "The official drawing has gaps. Look at this brick in Bambu Studio before printing.")
		}
		if m.NeedsSupport() {
			issue(&res.Support, w, "Has parts that hang in the air")
		} else if m.NeedsBrim() {
			issue(&res.Brim, w, "Stands on a small foot")
		}
		k := groupKey{w.color.ID, w.tpu}
		if _, ok := groups[k]; !ok {
			order = append(order, k)
		}
		groups[k] = append(groups[k], w)
	}
	bricksIn := func(k groupKey) (n int) {
		for _, w := range groups[k] {
			n += w.qty
		}
		return
	}
	sort.SliceStable(order, func(i, j int) bool { return bricksIn(order[i]) > bricksIn(order[j]) })

	for gi, k := range order {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		progress("Fitting bricks onto plates", gi, len(order))
		g := groups[k]
		var items []packItem
		for _, w := range g {
			items = append(items, packItem{id: idx[w.file], n: w.qty, shapes: shapes[idx[w.file]]})
		}
		names := map[int]string{}
		for _, w := range g {
			names[idx[w.file]] = w.name
		}
		pack := packPlates
		if layout == "rows" {
			pack = packRows
		}
		plates := pack(items)
		for pi, pl := range plates {
			p := PlateInfo{Color: g[0].color.Name, RGB: g[0].color.RGB, Trans: g[0].color.Trans, TPU: k.tpu,
				No: pi + 1, Of: len(plates), Bricks: len(pl)}
			local := map[int]int{}
			for _, it := range pl {
				j, ok := local[it.id]
				if !ok {
					j = len(p.Objects)
					local[it.id] = j
					p.Objects = append(p.Objects, plateObject{names[it.id], models[it.id]})
				}
				p.Grams += models[it.id].Volume / 1000 * 1.24
				it.id = j
				p.Items = append(p.Items, it)
			}
			p.Grams = math.Ceil(p.Grams)
			mat := ""
			if k.tpu {
				mat = " TPU"
			}
			p.File = safeName(fmt.Sprintf("%s - %s%s - plate %d of %d", number, p.Color, mat, p.No, p.Of)) + ".3mf"
			res.Bricks += p.Bricks
			res.Plates = append(res.Plates, p)
		}
	}
	if len(res.Plates) == 0 {
		return res, nil // the lists of problems tell why
	}
	if err := os.MkdirAll(folder, 0o755); err != nil {
		return nil, fmt.Errorf("Could not make the folder %s. %w", folder, err)
	}
	removeOldPlates(folder, number)
	var werr error
	done.Store(0)
	progress("Saving print files", 0, len(res.Plates))
	parallel(len(res.Plates), func(i int) {
		if ctx.Err() != nil {
			return
		}
		p := &res.Plates[i]
		err := write3MF(filepath.Join(folder, p.File), strings.TrimSuffix(p.File, ".3mf"), p.Objects, p.Items)
		mu.Lock()
		defer mu.Unlock()
		if err != nil && werr == nil {
			werr = fmt.Errorf("Could not save %q. If it is open in Bambu Studio, close it and try again. (%w)", p.File, err)
		}
		progress("Saving print files", int(done.Add(1)), len(res.Plates))
	})
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return res, werr
}

// mergeWants adds up equal bricks, for example a gray and a white one that are both
// going to be printed in white.
func mergeWants(in []want) (out []want) {
	type key struct {
		file  string
		color int
		tpu   bool
	}
	at := map[key]int{}
	for _, w := range in {
		k := key{w.file, w.color.ID, w.tpu}
		if i, ok := at[k]; ok {
			out[i].qty += w.qty
			continue
		}
		at[k] = len(out)
		out = append(out, w)
	}
	return out
}

// removeOldPlates deletes plates this app made earlier for the same set, so old and new
// files never get mixed up. Nothing else in the folder is touched.
func removeOldPlates(folder, number string) {
	old := regexp.MustCompile(`^` + regexp.QuoteMeta(number) + ` - .+ - plate \d+ of \d+\.3mf$`)
	l, _ := os.ReadDir(folder)
	for _, e := range l {
		if !e.IsDir() && old.MatchString(e.Name()) {
			os.Remove(filepath.Join(folder, e.Name()))
		}
	}
}
