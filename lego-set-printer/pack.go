package main

import (
	"math"
	"math/bits"
	"sort"
)

// Printer build area (Bambu Lab A2L) and spacing, in millimetres.
const (
	bedX, bedY, bedZ = 330.0, 320.0, 325.0
	edgeFree         = 5.0
	brickGap         = 3.0
	cellMM           = 0.5
)

const (
	gridW = int((bedX - 2*edgeFree) / cellMM) // 640
	gridH = int((bedY - 2*edgeFree) / cellMM) // 620
	rowW  = (gridW + 63) / 64
)

type bitRow [rowW]uint64

type span struct{ a, b int16 } // cells a..b-1

// shape is the outline of a brick seen from above, on a 0.5 mm grid, in one rotation.
type shape struct {
	w, h   int
	rows   [][]span
	fat    [][]span // outline grown by the gap; row 0 is gapCells above the brick
	area   int
	turn   int     // quarter turns
	dx, dy float64 // from the outline's corner to the model's centre, mm
}

const gapCells = 6 // cells that stay empty around a brick: the next one starts 3 mm away

// outline draws the brick's shadow. Every cell the brick touches is filled.
func outline(m *Mesh, turn int) *shape {
	c, s := [4]float64{1, 0, -1, 0}[turn], [4]float64{0, 1, 0, -1}[turn]
	pts := make([][2]float64, len(m.V))
	lx, ly, hx, hy := 1e18, 1e18, -1e18, -1e18
	for i, v := range m.V {
		x, y := c*v[0]-s*v[1], s*v[0]+c*v[1]
		pts[i] = [2]float64{x, y}
		lx, ly, hx, hy = math.Min(lx, x), math.Min(ly, y), math.Max(hx, x), math.Max(hy, y)
	}
	const eps = 0.004 // mm of rounding noise that may be ignored
	sh := &shape{turn: turn, dx: -lx, dy: -ly,
		w: int(math.Ceil((hx - lx - 2*eps) / cellMM)), h: int(math.Ceil((hy - ly - 2*eps) / cellMM))}
	sh.w, sh.h = max(sh.w, 1), max(sh.h, 1)
	full := make([]bool, sh.w*sh.h)
	for _, f := range m.F {
		var p [3][2]float64
		y0, y1 := 1e18, -1e18
		for k := 0; k < 3; k++ {
			p[k] = [2]float64{(pts[f[k]][0] - lx) / cellMM, (pts[f[k]][1] - ly) / cellMM}
			y0, y1 = math.Min(y0, p[k][1]), math.Max(y1, p[k][1])
		}
		e := eps / cellMM
		for r := max(0, int(math.Floor(y0+e))); r < sh.h && float64(r) < y1-e; r++ {
			// widest extent of the triangle inside the strip r..r+1
			a, b := 1e18, -1e18
			lo, hi := float64(r), float64(r+1)
			for k := 0; k < 3; k++ {
				u, v := p[k], p[(k+1)%3]
				if u[1] >= lo && u[1] <= hi {
					a, b = math.Min(a, u[0]), math.Max(b, u[0])
				}
				if u[1] == v[1] {
					continue
				}
				for _, y := range [2]float64{lo, hi} {
					if t := (y - u[1]) / (v[1] - u[1]); t >= 0 && t <= 1 {
						x := u[0] + t*(v[0]-u[0])
						a, b = math.Min(a, x), math.Max(b, x)
					}
				}
			}
			for x := max(0, int(math.Floor(a+e))); x < sh.w && float64(x) < b-e; x++ {
				full[r*sh.w+x] = true
			}
		}
	}
	toSpans := func(row []bool) (l []span) {
		for x := 0; x < len(row); x++ {
			if row[x] {
				b := x
				for b < len(row) && row[b] {
					b++
				}
				l = append(l, span{int16(x), int16(b)})
				x = b
			}
		}
		return
	}
	for r := 0; r < sh.h; r++ {
		l := toSpans(full[r*sh.w : (r+1)*sh.w])
		sh.rows = append(sh.rows, l)
		for _, s := range l {
			sh.area += int(s.b - s.a)
		}
	}
	// grown outline: every cell closer than the gap
	row := make([]bool, sh.w+2*gapCells)
	for r := -gapCells; r < sh.h+gapCells; r++ {
		clear(row)
		for d := -gapCells; d <= gapCells; d++ {
			q := r + d
			if q < 0 || q >= sh.h {
				continue
			}
			dy := float64(max(abs(d)-1, 0)) * cellMM
			reach := 0
			for x := gapCells; x > 0; x-- {
				if math.Hypot(float64(x-1)*cellMM, dy) < brickGap-1e-9 {
					reach = x
					break
				}
			}
			if reach == 0 {
				continue
			}
			for _, s := range sh.rows[q] {
				for x := int(s.a) + gapCells - reach; x < int(s.b)+gapCells+reach; x++ {
					row[x] = true
				}
			}
		}
		sh.fat = append(sh.fat, toSpans(row))
	}
	return sh
}

func abs(a int) int {
	if a < 0 {
		return -a
	}
	return a
}

func (s *shape) same(o *shape) bool {
	if s.w != o.w || s.h != o.h || s.area != o.area {
		return false
	}
	for r := range s.rows {
		if len(s.rows[r]) != len(o.rows[r]) {
			return false
		}
		for i := range s.rows[r] {
			if s.rows[r][i] != o.rows[r][i] {
				return false
			}
		}
	}
	return true
}

// shapesOf returns the useful rotations of a brick that fit on the plate, or none.
func shapesOf(m *Model) []*shape {
	if m.Size[2] > bedZ {
		return nil
	}
	var out []*shape
	for t := 0; t < 4; t++ {
		s := outline(&m.Mesh, t)
		if s.w > gridW || s.h > gridH {
			continue
		}
		dup := false
		for _, o := range out {
			dup = dup || s.same(o)
		}
		if !dup {
			out = append(out, s)
		}
	}
	return out
}

type packItem struct {
	id     int // caller's index of the model
	n      int
	shapes []*shape
}

type placed struct {
	id   int
	turn int
	x, y float64 // where the model's centre goes, mm on the plate
}

type plateGrid struct {
	occ   [gridH]bitRow
	out   []placed
	seenY map[*shape]int // rows below this are known to be full for the shape
	area  int
	top   int
	right int
}

// smear returns the x positions where a bar of n cells would hit something.
func (r *bitRow) smear(n int) bitRow {
	v := *r
	for have := 1; have < n; {
		s := min(have, n-have)
		var o bitRow
		w, b := s>>6, uint(s&63)
		for i := 0; i+w < rowW; i++ {
			o[i] = v[i+w] >> b
			if b > 0 && i+w+1 < rowW {
				o[i] |= v[i+w+1] << (64 - b)
			}
		}
		for i := range v {
			v[i] |= o[i]
		}
		have += s
	}
	return v
}

func (r *bitRow) shiftDown(s int) bitRow {
	var o bitRow
	w, b := s>>6, uint(s&63)
	for i := 0; i+w < rowW; i++ {
		o[i] = r[i+w] >> b
		if b > 0 && i+w+1 < rowW {
			o[i] |= r[i+w+1] << (64 - b)
		}
	}
	return o
}

func (p *plateGrid) find(s *shape) (int, int, bool) {
	for y := p.seenY[s]; y+s.h <= gridH; y++ {
		var bad bitRow
		for x := gridW - s.w + 1; x < rowW*64; x++ { // positions past the right edge
			if x&63 == 0 {
				for i := x >> 6; i < rowW; i++ {
					bad[i] = ^uint64(0)
				}
				break
			}
			bad[x>>6] |= 1 << (uint(x) & 63)
		}
		full := false
		for r := 0; r < s.h && !full; r++ {
			o := &p.occ[y+r]
			for _, sp := range s.rows[r] {
				m := o.smear(int(sp.b - sp.a))
				m = m.shiftDown(int(sp.a))
				for i := range bad {
					bad[i] |= m[i]
				}
			}
			full = true
			for i := range bad {
				if bad[i] != ^uint64(0) {
					full = false
					break
				}
			}
		}
		if !full {
			p.seenY[s] = y
			for i := range bad {
				if bad[i] != ^uint64(0) {
					return i<<6 + bits.TrailingZeros64(^bad[i]), y, true
				}
			}
		}
	}
	p.seenY[s] = gridH
	return 0, 0, false
}

func (p *plateGrid) put(id int, s *shape, x, y int) {
	for r, l := range s.fat {
		q := y + r - gapCells
		if q < 0 || q >= gridH {
			continue
		}
		for _, sp := range l {
			a, b := max(0, x+int(sp.a)-gapCells), min(gridW, x+int(sp.b)-gapCells)
			for c := a; c < b; c++ {
				p.occ[q][c>>6] |= 1 << (uint(c) & 63)
			}
		}
	}
	p.area += s.area
	p.top = max(p.top, y+s.h)
	p.right = max(p.right, x+s.w)
	p.out = append(p.out, placed{id, s.turn, edgeFree + float64(x)*cellMM + s.dx, edgeFree + float64(y)*cellMM + s.dy})
}

// packPlates puts all bricks of one colour on as few plates as it can.
func packPlates(items []packItem) [][]placed {
	var best []*plateGrid
	orders := []func(a, b *packItem) bool{
		func(a, b *packItem) bool { return a.shapes[0].area > b.shapes[0].area },
		func(a, b *packItem) bool {
			x, y := a.shapes[0], b.shapes[0]
			return min(x.w, x.h)*1000+max(x.w, x.h) > min(y.w, y.h)*1000+max(y.w, y.h)
		},
		func(a, b *packItem) bool {
			x, y := a.shapes[0], b.shapes[0]
			return max(x.w, x.h)*1000+min(x.w, x.h) > max(y.w, y.h)*1000+min(y.w, y.h)
		},
	}
	results := make([][]*plateGrid, len(orders))
	parallel(len(orders), func(o int) {
		list := append([]packItem(nil), items...)
		sort.SliceStable(list, func(i, j int) bool { return orders[o](&list[i], &list[j]) })
		var plates []*plateGrid
		for _, it := range list {
			from := 0
			for n := 0; n < it.n; n++ {
				for {
					if from == len(plates) {
						plates = append(plates, &plateGrid{seenY: map[*shape]int{}})
					}
					p := plates[from]
					var bs *shape
					bx, by, bt := 0, 0, 1<<30
					for _, s := range it.shapes {
						if x, y, ok := p.find(s); ok && y+s.h < bt {
							bs, bx, by, bt = s, x, y, y+s.h
						}
					}
					if bs != nil {
						p.put(it.id, bs, bx, by)
						break
					}
					from++ // plates only get fuller, so this brick never fits there again
				}
			}
		}
		results[o] = plates
	})
	better := func(a, b []*plateGrid) bool {
		if len(a) != len(b) {
			return len(a) < len(b)
		}
		return a[len(a)-1].top < b[len(b)-1].top
	}
	for _, r := range results {
		if len(r) > 0 && (best == nil || better(r, best)) {
			best = r
		}
	}
	var out [][]placed
	for _, p := range best { // centre what is on the plate
		mx, my := float64(gridW-p.right)*cellMM/2, float64(gridH-p.top)*cellMM/2
		for i := range p.out {
			p.out[i].x += mx
			p.out[i].y += my
		}
		out = append(out, p.out)
	}
	return out
}
