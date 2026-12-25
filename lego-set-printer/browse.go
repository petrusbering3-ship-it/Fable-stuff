package main

import (
	"bufio"
	"bytes"
	"encoding/csv"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// colorCount is how many bricks of a set have one colour.
type colorCount struct {
	color int
	n     int
}

// Shelf is the list of all sets, with the colours each one needs.
type Shelf struct {
	cat    *Catalog
	sets   []*shelfSet
	themes []string
}

type shelfSet struct {
	info   SetInfo
	theme  string // main theme, "Star Wars"
	words  string // for searching, lower case
	colors []colorCount
	bricks int
}

// openShelf counts the brick colours of every set in one pass over the big list.
func openShelf(c *Catalog) (*Shelf, error) {
	type theme struct{ name, parent string }
	themes := map[string]theme{}
	if err := readCSV(c.dir, "themes", []string{"id", "name", "parent_id"}, func(v []string) {
		themes[strings.Clone(v[0])] = theme{strings.Clone(v[1]), strings.Clone(v[2])}
	}); err != nil {
		return nil, err
	}
	byInv := make(map[string]*[]colorCount, len(c.inv)) // newest inventories only
	for _, v := range c.inv {
		byInv[v.id] = &[]colorCount{}
	}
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
	head, _ := csv.NewReader(strings.NewReader(sc.Text())).Read()
	idx, err := columns("inventory_parts", head, []string{"inventory_id", "color_id", "quantity", "is_spare"})
	if err != nil {
		return nil, err
	}
	last, cur := "", (*[]colorCount)(nil)
	field := make([][]byte, len(head))
	for sc.Scan() {
		b := sc.Bytes()
		if bytes.IndexByte(b, '"') >= 0 {
			rec, err := csv.NewReader(bytes.NewReader(b)).Read()
			if err != nil || len(rec) < len(head) {
				return nil, fmt.Errorf("inventory_parts.csv has a damaged line")
			}
			for i := range field {
				field[i] = []byte(rec[i])
			}
		} else {
			n := 0
			for n < len(field) {
				j := bytes.IndexByte(b, ',')
				if j < 0 {
					field[n] = b
					n++
					break
				}
				field[n] = b[:j]
				b = b[j+1:]
				n++
			}
			if n < len(field) {
				return nil, fmt.Errorf("inventory_parts.csv has a damaged line")
			}
		}
		if id := field[idx[0]]; string(id) != last {
			last = string(id)
			cur = byInv[last]
		}
		if cur == nil || isTrue(string(field[idx[3]])) {
			continue
		}
		col, _ := strconv.Atoi(string(field[idx[1]]))
		n, _ := strconv.Atoi(string(field[idx[2]]))
		if col < 0 || col == 9999 { // "unknown" and "no colour", used for stickers and such
			continue
		}
		found := false
		for i := range *cur {
			if (*cur)[i].color == col {
				(*cur)[i].n += n
				found = true
				break
			}
		}
		if !found {
			*cur = append(*cur, colorCount{col, n})
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("inventory_parts.csv is damaged: %w", err)
	}

	// sets packed inside other sets
	inside := map[string][]struct {
		set string
		n   int
	}{}
	if err := readCSV(c.dir, "inventory_sets", []string{"inventory_id", "set_num", "quantity"}, func(v []string) {
		n, _ := strconv.Atoi(v[2])
		id := strings.Clone(v[0])
		inside[id] = append(inside[id], struct {
			set string
			n   int
		}{strings.Clone(v[1]), n})
	}); err != nil {
		return nil, err
	}

	s := &Shelf{cat: c}
	count := map[string]int{}
	for num, info := range c.sets {
		v, ok := c.inv[num]
		if !ok {
			continue
		}
		sum := map[int]int{}
		var add func(set string, times, depth int)
		add = func(set string, times, depth int) {
			iv, ok := c.inv[set]
			if !ok || depth > 4 {
				return
			}
			for _, cc := range *byInv[iv.id] {
				sum[cc.color] += cc.n * times
			}
			for _, in := range inside[iv.id] {
				add(in.set, in.n*times, depth+1)
			}
		}
		if len(inside[v.id]) == 0 {
			for _, cc := range *byInv[v.id] {
				sum[cc.color] = cc.n
			}
		} else {
			add(num, 1, 0)
		}
		e := &shelfSet{info: info}
		for col, n := range sum {
			e.colors = append(e.colors, colorCount{col, n})
			e.bricks += n
		}
		if e.bricks == 0 {
			continue
		}
		sort.Slice(e.colors, func(i, j int) bool {
			if e.colors[i].n != e.colors[j].n {
				return e.colors[i].n > e.colors[j].n
			}
			return e.colors[i].color < e.colors[j].color
		})
		names := ""
		for id, d := info.Theme, 0; id != "" && d < 6; d++ {
			t, ok := themes[id]
			if !ok {
				break
			}
			e.theme = t.name
			names += " " + t.name
			id = t.parent
		}
		e.words = strings.ToLower(num + " " + info.Name + names)
		count[e.theme]++
		s.sets = append(s.sets, e)
	}
	for t := range count {
		if t != "" {
			s.themes = append(s.themes, t)
		}
	}
	sort.Strings(s.themes)
	return s, nil
}

// BarPart is one stripe of the little colour bar under a set.
type BarPart struct {
	RGB string `json:"rgb"`
	N   int    `json:"n"`
}

// SetCard is one set in the browser.
type SetCard struct {
	Num    string    `json:"num"`
	Number string    `json:"number"`
	Name   string    `json:"name"`
	Year   string    `json:"year"`
	Img    string    `json:"img"`
	Theme  string    `json:"theme"`
	Bricks int       `json:"bricks"`
	Match  int       `json:"match"` // percent of bricks in a colour the user has
	Bar    []BarPart `json:"bar"`   // colours of the real set
	Mine   []BarPart `json:"mine"`  // the same bricks in the user's colours
}

type query struct {
	text  string
	theme string
	min   int
	max   int
	sort  string // "match", "new", "big", "small"
	from  int
	count int
	packs bool // also show loose-brick packs, books and other things that are not models
}

// notModels are themes with loose bricks, spare parts, games or merchandise.
var notModels = map[string]bool{"Educational and Dacta": true, "Service Packs": true, "Bulk Bricks": true, "Gear": true,
	"Books": true, "Other": true, "Value Packs": true, "Power Functions": true, "Hobby Sets": true,
	"Collectible Minifigures": true, "Universal Building Set": true, "Modulex": true}

// Find lists sets, the best colour match first.
func (s *Shelf) Find(q query, fil []Filament) (cards []SetCard, total int) {
	pick := matcher(fil)
	known := map[int]match{}
	best := func(c int) match {
		m, ok := known[c]
		if !ok {
			m = pick(s.cat.colors[c])
			known[c] = m
		}
		return m
	}
	type hit struct {
		e     *shelfSet
		good  int
		share float64 // share of bricks that match
		near  float64 // average colour difference
	}
	words := strings.Fields(strings.ToLower(q.text))
	var hits []hit
next:
	for _, e := range s.sets {
		if e.bricks < q.min || (q.max > 0 && e.bricks > q.max) || (q.theme != "" && e.theme != q.theme) {
			continue
		}
		if !q.packs && len(words) == 0 && q.theme == "" && notModels[e.theme] {
			continue
		}
		for _, w := range words {
			if !strings.Contains(e.words, w) {
				continue next
			}
		}
		h := hit{e: e}
		for _, c := range e.colors {
			m := best(c.color)
			if m.good() {
				h.good += c.n
			}
			h.near += min(m.Dist, 100) * float64(c.n)
		}
		h.share = float64(h.good) / float64(e.bricks)
		h.near /= float64(e.bricks)
		hits = append(hits, h)
	}
	pct := func(h hit) int { return int(h.share * 100) } // rounded down: 100 means every brick
	sort.Slice(hits, func(i, j int) bool {
		a, b := hits[i], hits[j]
		switch q.sort {
		case "new":
			if a.e.info.Year != b.e.info.Year {
				return a.e.info.Year > b.e.info.Year
			}
		case "big":
			if a.e.bricks != b.e.bricks {
				return a.e.bricks > b.e.bricks
			}
		case "small":
			if a.e.bricks != b.e.bricks {
				return a.e.bricks < b.e.bricks
			}
		}
		if pct(a) != pct(b) {
			return pct(a) > pct(b)
		}
		if a.e.bricks != b.e.bricks {
			return a.e.bricks > b.e.bricks
		}
		return a.e.info.Num < b.e.info.Num
	})
	total = len(hits)
	for i := q.from; i < min(q.from+q.count, total); i++ {
		h := hits[i]
		c := SetCard{Num: h.e.info.Num, Number: setNumber(h.e.info.Num), Name: h.e.info.Name, Year: h.e.info.Year,
			Img: h.e.info.Img, Theme: h.e.theme, Bricks: h.e.bricks, Match: pct(h)}
		mine := map[int]int{}
		for _, cc := range h.e.colors {
			c.Bar = append(c.Bar, BarPart{s.cat.colors[cc.color].RGB, cc.n})
			if m := best(cc.color); m.To >= 0 {
				mine[m.To] += cc.n
			}
		}
		for k := range fil {
			if mine[k] > 0 {
				c.Mine = append(c.Mine, BarPart{fil[k].RGB, mine[k]})
			}
		}
		sort.SliceStable(c.Mine, func(a, b int) bool { return c.Mine[a].N > c.Mine[b].N })
		cards = append(cards, c)
	}
	return cards, total
}
