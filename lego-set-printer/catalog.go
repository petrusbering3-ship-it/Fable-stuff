package main

import (
	"bufio"
	"compress/gzip"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Catalog holds the Rebrickable lists. The big inventory file stays on disk and is
// scanned when a set is looked up (about a second).
type Catalog struct {
	dir    string
	colors map[int]Color
	parts  map[string]Part
	cats   map[string]string
	sets   map[string]SetInfo
	inv    map[string]invVersion // newest inventory of every set
	rel    map[string][]relation // by child and by parent
	subs   map[string][]string   // assembly -> its pieces
}

type Color struct {
	ID    int
	Name  string
	RGB   string
	Trans bool
	Used  int // how many parts use it
}
type Part struct{ Name, Cat, Material string }
type SetInfo struct {
	Num, Name, Year, Img string
	Theme                string // theme id
	Parts                int
}
type invVersion struct {
	version int
	id      string
}
type relation struct {
	kind byte // P print, T pattern, M mould, A alternate
	to   string
	up   bool // "to" is the parent (the plain or main version)
}

var csvFiles = []string{"sets", "themes", "colors", "parts", "part_categories", "part_relationships",
	"inventories", "inventory_parts", "inventory_minifigs", "inventory_sets"}

func openGz(p string) (io.ReadCloser, error) {
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	z, err := gzip.NewReader(bufio.NewReaderSize(f, 1<<20))
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("%s is damaged: %w", filepath.Base(p), err)
	}
	return struct {
		io.Reader
		io.Closer
	}{z, f}, nil
}

// readCSV calls fn for each row; columns are looked up by name so a changed column
// order does not matter, and a missing column is reported instead of guessed.
func readCSV(dir, name string, cols []string, fn func(v []string)) error {
	f, err := openGz(filepath.Join(dir, name+".csv.gz"))
	if err != nil {
		return err
	}
	defer f.Close()
	r := csv.NewReader(f)
	r.ReuseRecord = true
	r.LazyQuotes = true
	head, err := r.Read()
	if err != nil {
		return fmt.Errorf("%s.csv is empty or damaged: %w", name, err)
	}
	idx, err := columns(name, head, cols)
	if err != nil {
		return err
	}
	out := make([]string, len(cols))
	for {
		rec, err := r.Read()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("%s.csv is damaged: %w", name, err)
		}
		for i, x := range idx {
			out[i] = rec[x]
		}
		fn(out)
	}
}

func columns(name string, head, cols []string) ([]int, error) {
	idx := make([]int, len(cols))
	for i, c := range cols {
		idx[i] = -1
		for j, h := range head {
			if strings.TrimPrefix(h, "\ufeff") == c {
				idx[i] = j
			}
		}
		if idx[i] < 0 {
			return nil, fmt.Errorf("Rebrickable changed the layout of %s.csv (column %q is gone)", name, c)
		}
	}
	return idx, nil
}

func openCatalog(dir string) (*Catalog, error) {
	c := &Catalog{dir: dir, colors: map[int]Color{}, parts: map[string]Part{}, cats: map[string]string{},
		sets: map[string]SetInfo{}, inv: map[string]invVersion{}, rel: map[string][]relation{}, subs: map[string][]string{}}
	var errs []error
	do := func(name string, cols []string, fn func(v []string)) {
		if err := readCSV(dir, name, cols, fn); err != nil {
			errs = append(errs, err)
		}
	}
	do("colors", []string{"id", "name", "rgb", "is_trans", "num_parts"}, func(v []string) {
		id, _ := strconv.Atoi(v[0])
		used, _ := strconv.Atoi(v[4])
		c.colors[id] = Color{id, strings.Clone(v[1]), strings.Clone(v[2]), isTrue(v[3]), used}
	})
	do("parts", []string{"part_num", "name", "part_cat_id", "part_material"}, func(v []string) {
		c.parts[strings.Clone(v[0])] = Part{strings.Clone(v[1]), strings.Clone(v[2]), strings.Clone(v[3])}
	})
	do("part_categories", []string{"id", "name"}, func(v []string) { c.cats[strings.Clone(v[0])] = strings.Clone(v[1]) })
	do("sets", []string{"set_num", "name", "year", "num_parts", "img_url", "theme_id"}, func(v []string) {
		n, _ := strconv.Atoi(v[3])
		s := strings.Clone(v[0])
		c.sets[s] = SetInfo{s, strings.Clone(v[1]), strings.Clone(v[2]), strings.Clone(v[4]), strings.Clone(v[5]), n}
	})
	do("inventories", []string{"id", "version", "set_num"}, func(v []string) {
		n, _ := strconv.Atoi(v[1])
		if n > c.inv[v[2]].version {
			c.inv[strings.Clone(v[2])] = invVersion{n, strings.Clone(v[0])}
		}
	})
	do("part_relationships", []string{"rel_type", "child_part_num", "parent_part_num"}, func(v []string) {
		ch, pa := strings.Clone(v[1]), strings.Clone(v[2])
		switch v[0] {
		case "B":
			c.subs[pa] = append(c.subs[pa], ch)
		case "P", "T", "M", "A":
			c.rel[ch] = append(c.rel[ch], relation{v[0][0], pa, true})
			c.rel[pa] = append(c.rel[pa], relation{v[0][0], ch, false})
		}
	})
	return c, errors.Join(errs...)
}

func isTrue(s string) bool { return strings.EqualFold(s, "true") || s == "t" || s == "1" }

var setPattern = regexp.MustCompile(`^[A-Za-z0-9.]+(-[A-Za-z0-9]+)*$`)

var errNoSet = errors.New("no such set")

// FindSet accepts "75192" and "75192-1".
func (c *Catalog) FindSet(q string) (SetInfo, error) {
	q = strings.TrimSpace(q)
	q = strings.TrimPrefix(q, "#")
	if !setPattern.MatchString(q) {
		return SetInfo{}, errNoSet
	}
	for _, t := range []string{q, q + "-1"} {
		for _, k := range []string{t, strings.ToUpper(t), strings.ToLower(t)} {
			if s, ok := c.sets[k]; ok {
				return s, nil
			}
		}
	}
	var alt []string // some sets only exist as "-2" and so on
	for k := range c.sets {
		if strings.HasPrefix(k, q+"-") {
			alt = append(alt, k)
		}
	}
	if len(alt) > 0 {
		sort.Strings(alt)
		return c.sets[alt[0]], nil
	}
	return SetInfo{}, errNoSet
}

// InvLine is one line of a set's part list.
type InvLine struct {
	Part  string
	Color int
	Qty   int
	Spare int
	Img   string
}

type Inventory struct {
	Lines    []InvLine
	Minifigs int
	SubSets  []string // sets packed inside this set
}

// Inventory reads the part list of a set, including sets packed inside it.
func (c *Catalog) Inventory(set string) (*Inventory, error) {
	want := map[string]int{} // inventory id -> how many times
	res := &Inventory{}
	todo := map[string]int{set: 1}
	seen := map[string]bool{}
	for len(todo) > 0 {
		ids := map[string]int{}
		for s, q := range todo {
			if v, ok := c.inv[s]; ok && !seen[s] {
				seen[s] = true
				want[v.id] += q
				ids[v.id] = q
			}
		}
		todo = map[string]int{}
		err := readCSV(c.dir, "inventory_sets", []string{"inventory_id", "set_num", "quantity"}, func(v []string) {
			if q, ok := ids[v[0]]; ok {
				n, _ := strconv.Atoi(v[2])
				todo[strings.Clone(v[1])] += n * q
				res.SubSets = append(res.SubSets, strings.Clone(v[1]))
			}
		})
		if err != nil {
			return nil, err
		}
	}
	if len(want) == 0 {
		return res, nil
	}
	err := readCSV(c.dir, "inventory_minifigs", []string{"inventory_id", "quantity"}, func(v []string) {
		if q, ok := want[v[0]]; ok {
			n, _ := strconv.Atoi(v[1])
			res.Minifigs += n * q
		}
	})
	if err != nil {
		return nil, err
	}

	// The inventory list has 1.5 million lines: only split the ones we need.
	f, err := openGz(filepath.Join(c.dir, "inventory_parts.csv.gz"))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<16), 1<<20)
	if !sc.Scan() {
		return nil, fmt.Errorf("inventory_parts.csv is empty or damaged")
	}
	cols := []string{"inventory_id", "part_num", "color_id", "quantity", "is_spare", "img_url"}
	head, _ := csv.NewReader(strings.NewReader(sc.Text())).Read()
	idx, err := columns("inventory_parts", head, cols)
	if err != nil {
		return nil, err
	}
	if idx[0] != 0 {
		return nil, fmt.Errorf("Rebrickable changed the layout of inventory_parts.csv")
	}
	type key struct {
		p string
		c int
	}
	at := map[key]int{}
	for sc.Scan() {
		b := sc.Bytes()
		x := 0
		for x < len(b) && b[x] != ',' {
			x++
		}
		q, ok := want[string(b[:x])]
		if !ok {
			continue
		}
		rec, err := csv.NewReader(strings.NewReader(string(b))).Read()
		if err != nil || len(rec) < len(head) {
			return nil, fmt.Errorf("inventory_parts.csv has a damaged line")
		}
		col, _ := strconv.Atoi(rec[idx[2]])
		n, err := strconv.Atoi(rec[idx[3]])
		if err != nil {
			return nil, fmt.Errorf("inventory_parts.csv has a damaged line")
		}
		k := key{rec[idx[1]], col}
		i, ok := at[k]
		if !ok {
			i = len(res.Lines)
			at[k] = i
			res.Lines = append(res.Lines, InvLine{Part: k.p, Color: col, Img: rec[idx[5]]})
		}
		if isTrue(rec[idx[4]]) {
			res.Lines[i].Spare += n * q
		} else {
			res.Lines[i].Qty += n * q
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("inventory_parts.csv is damaged: %w", err)
	}
	return res, nil
}
