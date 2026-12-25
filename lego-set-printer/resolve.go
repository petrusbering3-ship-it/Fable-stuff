package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// Row is one line in the app's brick list.
type Row struct {
	Key     string   `json:"key"`
	Part    string   `json:"part"`
	Name    string   `json:"name"`
	ColorID int      `json:"colorId"`
	Color   string   `json:"color"`
	RGB     string   `json:"rgb"`
	Qty     int      `json:"qty"` // needed for the build
	Spare   int      `json:"spare"`
	Img     string   `json:"img"`
	State   string   `json:"state"` // "ok", "off" (unticked at first), "missing", "left"
	Reason  string   `json:"reason,omitempty"`
	Notes   []string `json:"notes,omitempty"`
	TPU     bool     `json:"tpu"`
	Pieces  []Piece  `json:"pieces,omitempty"`
}

// Piece is one printable shape. Most bricks are a single piece; pre-assembled parts are more.
type Piece struct {
	File  string `json:"file"` // LDraw file key, "parts/3001.dat"
	Name  string `json:"name"`
	Color int    `json:"color"`
	Qty   int    `json:"qty"` // per brick
	TPU   bool   `json:"tpu"`
}

type Resolver struct {
	cat   *Catalog
	ld    *LDraw
	alias map[string]string // Rebrickable number -> LDraw number, from LDraw's own keywords
	ldCol map[int]ldColor
}

type ldColor struct {
	rgb    string
	rubber bool
	trans  bool
}

var rebrickableKW = regexp.MustCompile(`(?i)\brebrickable\s+([A-Za-z0-9._-]+)`)

func newResolver(cat *Catalog, ld *LDraw, indexPath string) *Resolver {
	r := &Resolver{cat: cat, ld: ld, ldCol: map[int]ldColor{}}
	if b, err := os.ReadFile(indexPath); err == nil {
		json.Unmarshal(b, &r.alias)
	}
	if r.alias == nil {
		r.alias = ld.rebrickableNumbers()
		if b, err := json.Marshal(r.alias); err == nil {
			os.WriteFile(indexPath, b, 0o644)
		}
	}
	for _, f := range ld.zr.File {
		if strings.HasSuffix(strings.ToLower(f.Name), "ldraw/ldconfig.ldr") || strings.EqualFold(f.Name, "ldconfig.ldr") {
			if rd, err := f.Open(); err == nil {
				b, _ := io.ReadAll(rd)
				rd.Close()
				r.readColors(string(b))
			}
		}
	}
	return r
}

func (r *Resolver) readColors(s string) {
	for _, l := range strings.Split(s, "\n") {
		w := strings.Fields(l)
		if len(w) < 7 || w[1] != "!COLOUR" {
			continue
		}
		code, c := -1, ldColor{}
		for i := 3; i+1 < len(w); i++ {
			switch w[i] {
			case "CODE":
				code, _ = strconv.Atoi(w[i+1])
			case "VALUE":
				c.rgb = strings.TrimPrefix(w[i+1], "#")
			case "ALPHA":
				c.trans = true
			}
		}
		c.rubber = w[len(w)-1] == "RUBBER"
		if code >= 0 {
			r.ldCol[code] = c
		}
	}
}

// rebrickableNumbers reads the header of every LDraw part. Many say which Rebrickable
// number they belong to.
func (l *LDraw) rebrickableNumbers() map[string]string {
	var keys []string
	for k := range l.files {
		if strings.HasPrefix(k, "parts/") && !strings.HasPrefix(k, "parts/s/") {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	out := map[string]string{}
	var mu sync.Mutex
	parallel(len(keys), func(i int) {
		f, err := l.files[keys[i]].Open()
		if err != nil {
			return
		}
		defer f.Close()
		sc := bufio.NewScanner(f)
		for n := 0; n < 60 && sc.Scan(); n++ {
			t := sc.Text()
			if !strings.Contains(t, "!KEYWORDS") {
				if t != "" && t[0] != '0' {
					break
				}
				continue
			}
			for _, m := range rebrickableKW.FindAllStringSubmatch(t, -1) {
				id := strings.TrimSuffix(strings.TrimPrefix(keys[i], "parts/"), ".dat")
				k := strings.ToLower(m[1])
				mu.Lock()
				if old, ok := out[k]; !ok || id < old {
					out[k] = id
				}
				mu.Unlock()
			}
		}
	})
	return out
}

// match finds the LDraw file for a Rebrickable number. It never guesses: only LDraw's own
// notes and Rebrickable's list of related parts are used.
func (r *Resolver) match(part string) (key, note string, ok bool) {
	direct := func(id string) string {
		id = strings.ToLower(id)
		if r.ld.HasPart(id) {
			return "parts/" + id + ".dat"
		}
		if a, ok := r.alias[id]; ok && r.ld.HasPart(a) {
			return "parts/" + a + ".dat"
		}
		return ""
	}
	type node struct {
		id    string
		cost  int
		kinds string
	}
	best := map[string]int{part: 0}
	queue := []node{{part, 0, ""}}
	for len(queue) > 0 {
		sort.SliceStable(queue, func(i, j int) bool { return queue[i].cost < queue[j].cost })
		n := queue[0]
		queue = queue[1:]
		if n.cost > best[n.id] {
			continue
		}
		if k := direct(n.id); k != "" {
			if n.id == part {
				return k, "", true
			}
			switch {
			case strings.Contains(n.kinds, "A"):
				note = "Uses the shape of part " + n.id + ", which Rebrickable lists as a replacement for this one."
			case strings.Contains(n.kinds, "M"):
				note = "Uses the shape of part " + n.id + ", another mould version of the same brick (tiny differences)."
			default:
				note = "The printed version has no 3D file, so the plain brick " + n.id + " is used."
			}
			return k, note, true
		}
		if len(n.kinds) >= 4 {
			continue
		}
		for _, e := range r.cat.rel[n.id] {
			c := n.cost
			switch e.kind {
			case 'P', 'T':
				if !e.up {
					continue // never go from a plain brick to a decorated one
				}
				c++
			case 'M':
				c += 10
			case 'A':
				c += 100
			}
			if (e.kind == 'M' || e.kind == 'A') && !r.sameSize(part, e.to) {
				continue
			}
			if e.kind == 'A' && strings.Contains(n.kinds, "A") {
				continue
			}
			if old, seen := best[e.to]; !seen || c < old {
				best[e.to] = c
				queue = append(queue, node{e.to, c, n.kinds + string(e.kind)})
			}
		}
	}
	return "", "", false
}

var sizeNum = regexp.MustCompile(`\d+(?:[./]\d+)?`)

// sameSize compares every number outside [brackets] in two part names, such as 1 x 8 and
// 1 x 10. Rebrickable's "alternate" list sometimes links parts of a different size.
func (r *Resolver) sameSize(a, b string) bool {
	nums := func(id string) string {
		s := r.cat.parts[id].Name
		for {
			i := strings.IndexByte(s, '[')
			j := strings.IndexByte(s, ']')
			if i < 0 || j < i {
				break
			}
			s = s[:i] + s[j+1:]
		}
		if i := strings.Index(s, " Print"); i > 0 {
			s = s[:i]
		}
		n := sizeNum.FindAllString(s, -1)
		sort.Strings(n)
		return strings.Join(n, " ")
	}
	return nums(a) == nums(b)
}

// pieces follows renamed files and splits assemblies into the parts they are made of.
func (r *Resolver) pieces(key string, color int, depth int) ([]Piece, error) {
	f, err := r.ld.load(key)
	if err != nil {
		return nil, err
	}
	if depth > 10 {
		return nil, fmt.Errorf("%s refers to itself", key)
	}
	var sub []ldRef
	whole := len(f.polys) > 0
	for _, x := range f.refs {
		k := r.ld.locate(x.name)
		if !strings.HasPrefix(k, "parts/") || strings.HasPrefix(k, "parts/s/") {
			whole = true
			break
		}
		if s, err := r.ld.load(k); err != nil || strings.Contains(s.org, "Flexible_Section") {
			whole = true
			break
		}
		x.name = k
		sub = append(sub, x)
	}
	if !whole && len(sub) == 1 { // renamed file or alias
		return r.pieces(sub[0].name, r.pieceColor(sub[0].color, color), depth+1)
	}
	if !whole && len(sub) > 1 && strings.HasPrefix(f.org, "Shortcut") {
		var out []Piece
		for _, x := range sub {
			p, err := r.pieces(x.name, r.pieceColor(x.color, color), depth+1)
			if err != nil {
				return nil, err
			}
			for _, q := range p {
				out = addPiece(out, q)
			}
		}
		return out, nil
	}
	id := strings.TrimSuffix(strings.TrimPrefix(key, "parts/"), ".dat")
	return []Piece{{File: key, Name: strings.Join(strings.Fields(strings.TrimLeft(f.desc, "~=_| ")), " "), Color: color, Qty: 1, TPU: r.isRubber(id)}}, nil
}

func addPiece(l []Piece, p Piece) []Piece {
	for i := range l {
		if l[i].File == p.File && l[i].Color == p.Color && l[i].TPU == p.TPU {
			l[i].Qty += p.Qty
			return l
		}
	}
	return append(l, p)
}

// pieceColor turns an LDraw colour code into a Rebrickable colour.
func (r *Resolver) pieceColor(code, main int) int {
	if code == 16 {
		return main
	}
	c, ok := r.ldCol[code]
	if !ok {
		return main
	}
	if k, ok := r.cat.colors[code]; ok && rgbDist(k.RGB, c.rgb) < 2500 {
		return code
	}
	best, bd := main, 1e9
	for id, k := range r.cat.colors {
		if id < 0 || k.Trans != c.trans || k.Used < 5000 {
			continue
		}
		if d := rgbDist(k.RGB, c.rgb); d < bd || (d == bd && id < best) {
			best, bd = id, d
		}
	}
	return best
}

func rgbDist(a, b string) float64 {
	x, e1 := strconv.ParseInt(a, 16, 32)
	y, e2 := strconv.ParseInt(b, 16, 32)
	if e1 != nil || e2 != nil {
		return 1e9
	}
	s := 0.0
	for k := 0; k < 3; k++ {
		d := float64(x>>(8*k)&255 - y>>(8*k)&255)
		s += d * d
	}
	return s
}

func (r *Resolver) isRubber(part string) bool {
	p, ok := r.cat.parts[part]
	return ok && (p.Material == "Rubber" || strings.HasPrefix(p.Name, "Tyre") || strings.HasPrefix(p.Name, "Rubber Band"))
}

var figureCats = map[string]bool{"Minifigs": true, "Minifig Heads": true, "Minifig Upper Body": true,
	"Minifig Lower Body": true, "Minifig Headwear": true, "Minifig Hipwear": true, "Minifig Neckwear": true,
	"Minifig Headwear Accessories": true, "Minidoll Heads": true, "Minidoll Upper Body": true, "Minidoll Lower Body": true}

var (
	metalName  = regexp.MustCompile(`(?i)\[metal\]|metal axle|^magnet cyl|^magnet coupling|steel ball`)
	stringName = regexp.MustCompile(`(?i)^(string|rope)\b|\bwith (\w+ ){0,4}string\b`)
	notString  = regexp.MustCompile(`(?i)string hole|without string|^string reel .*(holder|drum)`)
	electric   = regexp.MustCompile(`(?i)^electric\b|\bbattery box\b|\blight brick\b|brick sound|sound brick`)
	springName = regexp.MustCompile(`(?i)^(technic )?spring\b`)
)

// unprintable says why a part should start out unticked, or "".
func (r *Resolver) unprintable(p Part) string {
	cat := r.cat.cats[p.Cat]
	switch {
	case cat == "Stickers" || strings.HasPrefix(p.Name, "Sticker"):
		return "Sticker"
	case stringName.MatchString(p.Name) && !notString.MatchString(p.Name):
		return "String"
	case p.Material == "Cloth":
		return "Cloth or string"
	case p.Material == "Cardboard/Paper":
		return "Paper or cardboard"
	case p.Material == "Foam":
		return "Foam"
	case p.Material == "Metal" || metalName.MatchString(p.Name):
		return "Metal"
	case cat == "Electronics" || electric.MatchString(p.Name):
		return "Electronics"
	}
	return ""
}

// Resolve turns one line of the set's part list into a row for the app.
func (r *Resolver) Resolve(l InvLine) Row {
	p := r.cat.parts[l.Part]
	col := r.cat.colors[l.Color]
	row := Row{Key: fmt.Sprintf("%s|%d", l.Part, l.Color), Part: l.Part, Name: p.Name, ColorID: l.Color,
		Color: col.Name, RGB: col.RGB, Qty: l.Qty, Spare: l.Spare, Img: l.Img, State: "ok"}
	if row.Name == "" {
		row.Name = "Unknown part"
	}
	if strings.HasPrefix(r.cat.cats[p.Cat], "Non-Buildable Figures") {
		row.State, row.Reason = "left", "Figure"
		return row
	}
	why := r.unprintable(p)

	pieces, notes, err := r.find(l.Part, l.Color, map[string]bool{})
	row.Pieces, row.Notes = pieces, notes
	if err != nil {
		row.State, row.Reason, row.Pieces = "missing", err.Error(), nil
		if why != "" { // it could not be printed anyway
			row.State, row.Reason = "off", why
		}
		return row
	}
	if figureCats[r.cat.cats[p.Cat]] {
		// Real minifigures are in a separate list that is never printed. A figure part in
		// the normal list is used as a brick, for example droid arms as decoration.
		row.Notes = append(row.Notes, "A minifigure part that this set lists among its normal bricks.")
	}
	keep := row.Pieces[:0]
	for _, q := range row.Pieces {
		if springName.MatchString(q.Name) {
			row.Notes = append(row.Notes, "Contains a metal spring, which cannot be printed. The other pieces are printed.")
			continue
		}
		if strings.HasPrefix(q.Name, "Sticker") {
			row.Notes = append(row.Notes, "Contains a sticker, which is left out.")
			continue
		}
		keep = append(keep, q)
	}
	row.Pieces = keep
	if len(keep) == 0 {
		row.State, row.Reason = "off", "Metal"
		return row
	}
	rubber := r.isRubber(l.Part)
	n := 0
	for i := range row.Pieces {
		if rubber && len(row.Pieces) == 1 {
			row.Pieces[i].TPU = true
		}
		row.TPU = row.TPU || row.Pieces[i].TPU
		n += row.Pieces[i].Qty
	}
	if n > 1 {
		row.Notes = append(row.Notes, fmt.Sprintf("Comes pre-assembled. It is split into %d separate pieces.", n))
	}
	if p.Material == "Flexible Plastic" || strings.HasPrefix(p.Name, "Hose") || strings.Contains(p.Name, "Flexible Hose") {
		row.Notes = append(row.Notes, "The real part bends. Printed in normal plastic it will be stiff.")
	}
	if why != "" {
		row.State, row.Reason = "off", why
	}
	return row
}

func (r *Resolver) find(part string, color int, seen map[string]bool) ([]Piece, []string, error) {
	if seen[part] {
		return nil, nil, fmt.Errorf("No 3D shape in the LDraw library")
	}
	seen[part] = true
	var notes []string
	key, note, ok := r.match(part)
	var got []Piece
	if ok {
		p, err := r.pieces(key, color, 0)
		if err != nil {
			return nil, nil, fmt.Errorf("The 3D file is broken: %v", err)
		}
		if note != "" {
			notes = append(notes, note)
		}
		got = p
	}
	// LDraw drew it as one lump, or not at all: use Rebrickable's list of its pieces.
	if subs := r.cat.subs[part]; len(got) <= 1 && len(subs) > 1 {
		var all []Piece
		var n2 []string
		for _, s := range subs {
			p, n, err := r.find(s, color, seen)
			if err != nil {
				all = nil
				if len(got) == 0 {
					return nil, nil, fmt.Errorf("No 3D shape for its piece %s", s)
				}
				break
			}
			n2 = append(n2, n...)
			for _, q := range p {
				all = addPiece(all, q)
			}
		}
		if len(all) > 1 {
			return all, append(n2, "Rebrickable lists its pieces but not how many of each. One of each is printed, so please check."), nil
		}
	}
	if len(got) == 0 {
		return nil, nil, fmt.Errorf("No 3D shape in the LDraw library")
	}
	return got, notes, nil
}
