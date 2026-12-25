package main

import (
	"fmt"
	"math"
	"sort"
	"sync"
)

// Model is a finished, print-ready brick: solid, right way up, standing on Z = 0 and
// centred on X = Y = 0.
type Model struct {
	Mesh      Mesh
	Size      Vec
	Volume    float64 // mm3
	Overhang  float64 // mm2 that would be printed in mid-air
	Contact   float64 // mm2 touching the plate
	Studs     bool
	Repaired  bool // the LDraw drawing had holes that were closed
	Uncertain bool // the drawing still looked wrong after repair
}

func (m *Model) NeedsSupport() bool { return m.Overhang > 6 }
func (m *Model) NeedsBrim() bool    { return m.Contact < 12 || m.Size[2] > 6*math.Sqrt(m.Contact) }

var bigPart sync.Mutex

// tooBig means the brick does not fit the printer whichever way it is turned.
type tooBig struct{ size Vec }

func (t tooBig) Error() string {
	return fmt.Sprintf("%.0f x %.0f x %.0f mm is too big for the printer", t.size[0], t.size[1], t.size[2])
}

// buildModel does everything from drawing to print-ready brick.
func buildModel(l *LDraw, key string) (*Model, error) {
	s, err := l.Flatten(key)
	if err != nil {
		return nil, err
	}
	lo, hi := s.bounds()
	d, bed := hi.Sub(lo), []float64{bedX - 2*edgeFree, bedY - 2*edgeFree, bedZ}
	sort.Float64s(d[:])
	sort.Float64s(bed)
	if d[0] > bed[0] || d[1] > bed[1] || d[2] > bed[2] {
		return nil, tooBig{hi.Sub(lo)}
	}
	if cellsAt(s, 0.2) > 15e6 { // very large parts one at a time, to save memory
		bigPart.Lock()
		defer bigPart.Unlock()
	}
	raw, info, err := solidify(s, chooseCell(s))
	if err != nil {
		return nil, err
	}
	mesh := simplify(raw, 0.01)
	if !mesh.Check().OK() || mesh.Volume() <= 0 { // should never happen; the raw mesh is closed by construction
		mesh = raw
	}
	m := orient(mesh, s.Studs)
	m.Repaired = info.Voted || info.Crack > crackStart
	m.Uncertain = info.badness() > 6 || info.Lost > 3
	return m, nil
}

// turnUp returns the rotation that makes direction u point up.
func turnUp(u Vec) Mat {
	if u[2] > 0.9999 {
		return identity
	}
	x := Vec{1, 0, 0}
	if math.Abs(u[0]) > 0.7 {
		x = Vec{0, 1, 0}
	}
	x = x.Sub(u.Mul(u.Dot(x))).Unit()
	y := u.Cross(x)
	return Mat{R: [9]float64{x[0], x[1], x[2], y[0], y[1], y[2], u[0], u[1], u[2]}}
}

// orient turns the brick the right way for printing: studs up. Bricks with studs on
// several sides use the stud side that prints best; bricks without studs use the side
// that lies flattest.
func orient(mesh *Mesh, studs []Vec) *Model {
	type cand struct {
		up Vec
		n  int
	}
	var ups []cand
	for _, s := range studs {
		found := false
		for i := range ups {
			if ups[i].up.Dot(s) > 0.999 {
				ups[i].n++
				found = true
			}
		}
		if !found {
			ups = append(ups, cand{s, 1})
		}
	}
	hasStuds := len(ups) > 0
	if hasStuds {
		// a brick with normal studs on top and extras on the side keeps its normal pose
		// unless another side has more studs
		top := 0
		for _, u := range ups {
			if u.up[2] > 0.999 {
				top = u.n
			}
		}
		keep := ups[:0]
		for _, u := range ups {
			if u.up[2] > 0.999 || u.n > top {
				keep = append(keep, u)
			}
		}
		ups = keep
	} else {
		for a := 0; a < 3; a++ {
			for _, s := range []float64{1, -1} {
				var u Vec
				u[a] = s
				ups = append(ups, cand{up: u})
			}
		}
		sort.SliceStable(ups, func(i, j int) bool { return ups[i].up[2] > ups[j].up[2] })
		ups = append(ups, func() (c []cand) {
			for _, n := range flatSides(mesh) {
				c = append(c, cand{up: n.Mul(-1)})
			}
			return
		}()...)
	}
	var best *Model
	bc := math.Inf(1)
	for _, u := range ups {
		m := placeUp(mesh, u.up)
		cost := m.Overhang + 3*m.Size[2] + 3*math.Max(0, 12-m.Contact)
		if cost < bc-1e-6 {
			best, bc = m, cost
		}
	}
	best.Studs = hasStuds
	return best
}

// flatSides lists the outward directions of large flat faces that are not axis-aligned.
func flatSides(m *Mesh) []Vec {
	type side struct {
		n Vec
		a float64
	}
	var l []side
	for _, f := range m.F {
		n := m.V[f[1]].Sub(m.V[f[0]]).Cross(m.V[f[2]].Sub(m.V[f[0]]))
		a := n.Len() / 2
		if a < 0.5 {
			continue
		}
		n = n.Unit()
		if math.Max(math.Abs(n[0]), math.Max(math.Abs(n[1]), math.Abs(n[2]))) > 0.9999 {
			continue
		}
		hit := false
		for i := range l {
			if l[i].n.Dot(n) > 0.99999 {
				l[i].a += a
				hit = true
				break
			}
		}
		if !hit && len(l) < 200 {
			l = append(l, side{n, a})
		}
	}
	sort.Slice(l, func(i, j int) bool { return l[i].a > l[j].a })
	var out []Vec
	for i := 0; i < len(l) && i < 3 && l[i].a > 20; i++ {
		out = append(out, l[i].n)
	}
	return out
}

func placeUp(mesh *Mesh, up Vec) *Model {
	r := turnUp(up)
	m := &Model{Mesh: Mesh{V: make([]Vec, len(mesh.V)), F: mesh.F}}
	for i, v := range mesh.V {
		m.Mesh.V[i] = r.Dir(v)
	}
	lo, hi := m.Mesh.Bounds()
	m.Size = hi.Sub(lo)
	c := Vec{(lo[0] + hi[0]) / 2, (lo[1] + hi[1]) / 2, lo[2]}
	for i := range m.Mesh.V {
		v := m.Mesh.V[i].Sub(c)
		if v[2] < 0.02 { // the simplifier may be off by a hair; the first layer must be flat
			v[2] = 0
		}
		m.Mesh.V[i] = v
	}
	m.Volume = m.Mesh.Volume()
	for _, f := range m.Mesh.F {
		a, b, c := m.Mesh.V[f[0]], m.Mesh.V[f[1]], m.Mesh.V[f[2]]
		if a[2] == 0 && b[2] == 0 && c[2] == 0 {
			m.Contact += b.Sub(a).Cross(c.Sub(a)).Len() / 2
		}
	}
	m.Overhang = overhang(&m.Mesh, m.Size)
	return m
}

// overhang imitates a printer layer by layer and adds up the area that has nothing below
// it, that is not a bridge between two walls and that sticks out more than about 1.6 mm.
func overhang(m *Mesh, size Vec) float64 {
	c := math.Max(0.4, math.Max(size[0], math.Max(size[1], size[2]))/220)
	nx, ny, nz := int(size[0]/c)+3, int(size[1]/c)+3, int(size[2]/c)+1
	ox, oy := -size[0]/2-c*1.03, -size[1]/2-c*1.07
	cols := make([][]float32, nx*ny)
	for _, f := range m.F {
		p, q, r := m.V[f[0]], m.V[f[1]], m.V[f[2]]
		det := (q[0]-p[0])*(r[1]-p[1]) - (q[1]-p[1])*(r[0]-p[0])
		if math.Abs(det) < 1e-12 {
			continue
		}
		x0 := int(math.Ceil((math.Min(p[0], math.Min(q[0], r[0])) - ox) / c))
		x1 := int(math.Floor((math.Max(p[0], math.Max(q[0], r[0])) - ox) / c))
		y0 := int(math.Ceil((math.Min(p[1], math.Min(q[1], r[1])) - oy) / c))
		y1 := int(math.Floor((math.Max(p[1], math.Max(q[1], r[1])) - oy) / c))
		for y := y0; y <= y1; y++ {
			for x := x0; x <= x1; x++ {
				px, py := ox+c*float64(x)-p[0], oy+c*float64(y)-p[1]
				u := (px*(r[1]-p[1]) - py*(r[0]-p[0])) / det
				v := ((q[0]-p[0])*py - (q[1]-p[1])*px) / det
				if u < 0 || v < 0 || u+v > 1 {
					continue
				}
				cols[x+y*nx] = append(cols[x+y*nx], float32(p[2]+u*(q[2]-p[2])+v*(r[2]-p[2])))
			}
		}
	}
	layer := make([][]bool, 2)
	layer[0], layer[1] = make([]bool, nx*ny), make([]bool, nx*ny)
	fill := func(l []bool, k int) bool {
		z := float32((float64(k) + 0.5) * c)
		any := false
		for i, col := range cols {
			n := 0
			for _, h := range col {
				if h > z {
					n++
				}
			}
			l[i] = n%2 == 1
			any = any || l[i]
		}
		return any
	}
	fill(layer[0], 0)
	state := make([]uint8, nx*ny) // 1 = held up, 2 = in the air so far
	reach := int(1.8/c + 0.5)
	bridge := int(25 / c)
	total := 0
	for k := 1; k < nz; k++ {
		below, cur := layer[(k+1)%2], layer[k%2]
		if !fill(cur, k) {
			continue
		}
		air := 0
		for y := 1; y < ny-1; y++ {
			for x := 1; x < nx-1; x++ {
				i := x + y*nx
				state[i] = 0
				if !cur[i] {
					continue
				}
				if below[i] || below[i-1] || below[i+1] || below[i-nx] || below[i+nx] ||
					below[i-nx-1] || below[i-nx+1] || below[i+nx-1] || below[i+nx+1] {
					state[i] = 1
				} else {
					state[i] = 2
					air++
				}
			}
		}
		if air == 0 {
			continue
		}
		// bridges: a straight line in the air with both ends held up
		scan := func(i0, step, n int) {
			for a := 0; a < n; {
				if state[i0+a*step]&3 != 2 && state[i0+a*step] != 6 {
					a++
					continue
				}
				b := a
				for b < n && (state[i0+b*step] == 2 || state[i0+b*step] == 6) {
					b++
				}
				if a > 0 && b < n && b-a <= bridge && state[i0+(a-1)*step] == 1 && state[i0+b*step] == 1 {
					for q := a; q < b; q++ {
						state[i0+q*step] = 6 // bridged
					}
				}
				a = b
			}
		}
		for y := 1; y < ny-1; y++ {
			scan(y*nx, 1, nx)
		}
		for x := 1; x < nx-1; x++ {
			scan(x, nx, ny)
		}
		// short ledges hold themselves
		for s := 0; s < reach; s++ {
			mark := uint8(8 + s)
			grew := false
			for y := 1; y < ny-1; y++ {
				for x := 1; x < nx-1; x++ {
					i := x + y*nx
					if state[i] != 2 {
						continue
					}
					for _, d := range [4]int{-1, 1, -nx, nx} {
						if t := state[i+d]; t == 1 || t == 6 || (t >= 8 && t < mark) {
							state[i] = mark
							grew = true
							break
						}
					}
				}
			}
			if !grew {
				break
			}
		}
		for y := 1; y < ny-1; y++ {
			for x := 1; x < nx-1; x++ {
				if state[x+y*nx] == 2 {
					total++
				}
			}
		}
	}
	return float64(total) * c * c
}
