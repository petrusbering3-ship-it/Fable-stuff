package main

import (
	"errors"
	"math"
	"math/bits"
	"sort"
)

// This file turns a loose pile of LDraw triangles into one solid, watertight body.
//
// LDraw parts are drawings: surfaces overlap, stick through each other, have tiny
// gaps and contain hidden faces inside the plastic. The method used here does not
// care about any of that:
//
//  1. Lay a fine 3D grid over the part and find, exactly, where every grid line
//     passes through a triangle.
//  2. Pour "air" in from the outside. Air spreads along grid lines but cannot pass
//     a triangle. Everything the air cannot reach is plastic.
//  3. Rebuild the surface between air and plastic from the exact crossing points and
//     face directions (dual contouring). Flat faces and sharp corners land where the
//     original drawing has them, not on the grid.
//
// The surface between "in" and "out" is closed by construction: no holes and no
// wrong-facing triangles are possible.

type hit struct {
	t   float64 // position along the axis, mm
	tri int32
	rim bool // just outside the triangle, within the crack allowance
}

type axisHits struct {
	start []int32 // per line, offset into h
	h     []hit
}

type bitGrid struct {
	n     [3]int // number of grid points
	w     int    // words per row
	words []uint64
}

func newBitGrid(n [3]int) *bitGrid {
	w := (n[0] + 63) / 64
	return &bitGrid{n: n, w: w, words: make([]uint64, w*n[1]*n[2])}
}
func (b *bitGrid) row(j, k int) []uint64 {
	o := (j + k*b.n[1]) * b.w
	return b.words[o : o+b.w]
}
func (b *bitGrid) get(i, j, k int) bool {
	return b.words[(j+k*b.n[1])*b.w+i>>6]>>(uint(i)&63)&1 != 0
}
func (b *bitGrid) set(i, j, k int) { b.words[(j+k*b.n[1])*b.w+i>>6] |= 1 << (uint(i) & 63) }

type solidInfo struct {
	Cell    float64 // grid size, mm
	BackPct float64 // share of the surface where the drawing says "this is the inside": a sign of leaks
	Fixed   int     // grid points filled to avoid razor-thin contacts
	Lost    float64 // mm of the drawing's outer size that is missing from the solid
	Crack   float64 // widest crack that had to be sealed, mm (half width)

	GhostPct float64 // share of drawn faces with air on both sides
	PatchPct float64 // share of the surface that patches a hole in the drawing
	Voted    bool
}

const crackStart = 0.02 // mm; cracks narrower than twice this are always treated as closed

var errVanished = errors.New("the shape has no thickness, so it cannot be printed")

// chooseCell picks the grid size: fine for small parts, coarser for very large ones.
func chooseCell(s *Soup) float64 {
	switch {
	case cellsAt(s, 0.1) < 2.5e6:
		return 0.1
	case cellsAt(s, 0.2) < 25e6:
		return 0.2
	case cellsAt(s, 0.3) < 30e6:
		return 0.3
	}
	return 0.4
}

// cellsAt is the number of grid cells a part needs at grid size h.
func cellsAt(s *Soup, h float64) float64 {
	lo, hi := s.bounds()
	d := hi.Sub(lo)
	return (d[0]/h + 5) * (d[1]/h + 5) * (d[2]/h + 5)
}

func (s *Soup) bounds() (lo, hi Vec) {
	lo = Vec{math.Inf(1), math.Inf(1), math.Inf(1)}
	hi = lo.Mul(-1)
	for i := range s.T {
		for _, v := range s.T[i] {
			for k := 0; k < 3; k++ {
				lo[k], hi[k] = math.Min(lo[k], v[k]), math.Max(hi[k], v[k])
			}
		}
	}
	return
}

func solidifyAt(s *Soup, h, eps float64, vote bool) (*Mesh, solidInfo, error) {
	info := solidInfo{Cell: h, Crack: eps, Voted: vote}
	lo, hi := s.bounds()
	// Grid origin: most LDraw planes sit on multiples of 0.2 mm, so an uneven offset keeps
	// grid points clear of them. Each axis gets a different offset; otherwise grid points
	// land exactly on 45 degree slopes and air can slip through.
	offset := Vec{0.3137, 0.4421, 0.6183}
	var o Vec
	var n [3]int
	for k := 0; k < 3; k++ {
		o[k] = (math.Floor((lo[k]-eps)/h) - 2 + offset[k]) * h
		n[k] = int(math.Ceil((hi[k]+eps-o[k])/h)) + 3
	}
	normals := make([]Vec, len(s.T))
	for i, t := range s.T {
		normals[i] = t[1].Sub(t[0]).Cross(t[2].Sub(t[0])).Unit()
	}

	var hits [3]axisHits
	var cross [3]*bitGrid
	for a := 0; a < 3; a++ {
		hits[a], cross[a] = castAxis(s, normals, a, o, h, n, eps)
	}
	in := floodSolid(&hits[0], &cross, n, o, h)
	if vote {
		voteSolid(s, normals, in, &hits, &cross, o, h, n)
	}
	info.Fixed = fixTouching(in)

	mesh, st := contour(s, normals, in, &hits, o, h, n)
	if st.known > 0 {
		info.BackPct = 100 * float64(st.back) / float64(st.known)
	}
	if st.edges > 0 {
		info.PatchPct = 100 * float64(st.bare) / float64(st.edges)
	}
	info.GhostPct = ghostShare(in, &hits, o, h, n)
	if len(mesh.F) == 0 {
		return nil, info, errVanished
	}
	a, b := mesh.Bounds()
	for k := 0; k < 3; k++ {
		info.Lost = math.Max(info.Lost, math.Max(a[k]-lo[k], hi[k]-b[k]))
	}
	return mesh, info, nil
}

// solidify makes the solid. If air leaks in through a hole in the drawing it first seals
// wider cracks, then lets every spot vote on whether it is inside.
func solidify(s *Soup, h float64) (*Mesh, solidInfo, error) {
	var best *Mesh
	var bi solidInfo
	var berr error
	for i, try := range []struct {
		eps  float64
		vote bool
	}{{crackStart, false}, {crackStart, true}, {0.06, false}, {0.15, false}, {0.15, true}} {
		g := h
		if try.vote { // voting needs more memory, so very large parts use a coarser grid
			for cellsAt(s, g) > 40e6 {
				g *= 1.5
			}
		}
		m, info, err := solidifyAt(s, g, try.eps, try.vote)
		if i == 0 || (err == nil && (best == nil || info.badness() < bi.badness())) {
			best, bi, berr = m, info, err
		}
		if err == nil && info.badness() < 1 {
			break
		}
	}
	return best, bi, berr
}

// badness is about the percentage of the surface that is wrong or missing.
func (i solidInfo) badness() float64 { return i.BackPct + i.GhostPct + 0.5*i.PatchPct }

// ghostShare is the share of drawn surface that has air on both sides, which means the
// plastic it should enclose has gone missing.
func ghostShare(in *bitGrid, hits *[3]axisHits, o Vec, h float64, n [3]int) float64 {
	ghost, real := 0, 0
	for a := 0; a < 3; a++ {
		b, c := (a+1)%3, (a+2)%3
		ha := &hits[a]
		for ln := 0; ln+1 < len(ha.start); ln++ {
			v := ha.h[ha.start[ln]:ha.start[ln+1]]
			for x := 0; x < len(v); {
				i := int(math.Floor((v[x].t - o[a]) / h))
				k, last := 0, math.Inf(-1)
				for ; x < len(v) && int(math.Floor((v[x].t-o[a])/h)) == i; x++ {
					if v[x].rim {
						continue
					}
					if v[x].t-last > 1e-3 {
						k++
					}
					last = v[x].t
				}
				var p [3]int
				p[a], p[b], p[c] = i, ln%n[b], ln/n[b]
				q := p
				q[a]++
				u, w := in.get(p[0], p[1], p[2]), in.get(q[0], q[1], q[2])
				if k == 0 {
					continue
				}
				if u != w {
					real++
				} else if !u && k%2 == 1 {
					ghost++
				}
			}
		}
	}
	if ghost+real == 0 {
		return 0
	}
	return 100 * float64(ghost) / float64(ghost+real)
}

// voteSolid repairs drawings with missing faces. From every grid point we look along the
// six grid directions. Seeing the back of a face means "I am inside", seeing the front of
// a face or nothing at all means "I am outside". Neighbours that are not separated by a
// face then talk each other into agreeing, which closes the hole with a smooth patch.
func voteSolid(s *Soup, normals []Vec, in *bitGrid, hits *[3]axisHits, cross *[3]*bitGrid, o Vec, h float64, n [3]int) {
	nx, nxy := n[0], n[0]*n[1]
	vote := make([]int8, nxy*n[2])
	stride := [3]int{1, nx, nxy}
	for a := 0; a < 3; a++ {
		b, c := (a+1)%3, (a+2)%3
		ha := &hits[a]
		for ln := 0; ln+1 < len(ha.start); ln++ {
			v := ha.h[ha.start[ln]:ha.start[ln+1]]
			base := (ln%n[b])*stride[b] + (ln/n[b])*stride[c]
			s0, left := 0, int8(-1)
			for x := 0; x <= len(v); {
				e, right, next := n[a]-1, int8(-1), int8(-1)
				if x < len(v) {
					// faces at the same spot that disagree cancel out
					t0, sum := v[x].t, 0
					for ; x < len(v) && v[x].t-t0 < 1e-3; x++ {
						if s.Known[v[x].tri] {
							if normals[v[x].tri][a] > 0 {
								sum++
							} else {
								sum--
							}
						}
					}
					e = int(math.Floor((t0 - o[a]) / h))
					switch {
					case sum > 0: // face points forward: plastic before it, air after it
						right, next = 1, -1
					case sum < 0:
						right, next = -1, 1
					default:
						right, next = 0, 0
					}
				} else {
					x++
				}
				for i := s0; i <= e; i++ {
					vote[base+i*stride[a]] += left + right
				}
				s0, left = max(s0, e+1), next
			}
		}
	}
	var free []int32
	lab := make([]int8, len(vote))
	for k := 0; k < n[2]; k++ {
		for j := 0; j < n[1]; j++ {
			for i := 0; i < nx; i++ {
				x := i + j*nx + k*nxy
				if in.get(i, j, k) {
					lab[x] = 1
				} else {
					if vote[x] > 0 {
						lab[x] = 1
					} else {
						lab[x] = -1
					}
					if i > 0 && j > 0 && k > 0 && i < nx-1 && j < n[1]-1 && k < n[2]-1 {
						free = append(free, int32(x))
					} else {
						lab[x] = -1
					}
				}
			}
		}
	}
	for sweep := 0; sweep < 60; sweep++ {
		changed := 0
		for q := range free {
			x := int(free[q])
			if sweep&1 == 1 {
				x = int(free[len(free)-1-q])
			}
			i, j, k := x%nx, x/nx%n[1], x/nxy
			e := int(vote[x])
			if !cross[0].get(i, j, k) {
				e += 3 * int(lab[x+1])
			}
			if !cross[0].get(i-1, j, k) {
				e += 3 * int(lab[x-1])
			}
			if !cross[1].get(i, j, k) {
				e += 3 * int(lab[x+nx])
			}
			if !cross[1].get(i, j-1, k) {
				e += 3 * int(lab[x-nx])
			}
			if !cross[2].get(i, j, k) {
				e += 3 * int(lab[x+nxy])
			}
			if !cross[2].get(i, j, k-1) {
				e += 3 * int(lab[x-nxy])
			}
			l := lab[x]
			if e > 0 {
				l = 1
			} else if e < 0 {
				l = -1
			}
			if l != lab[x] {
				lab[x] = l
				changed++
			}
		}
		if changed*20000 < len(free) {
			break
		}
	}
	// air pockets that no longer reach the outside are plastic
	seen := make([]bool, len(lab))
	stack := []int{0}
	seen[0] = true
	for len(stack) > 0 {
		x := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		c := [3]int{x % nx, x / nx % n[1], x / nxy}
		for a := 0; a < 3; a++ {
			if c[a]+1 < n[a] && !seen[x+stride[a]] && lab[x+stride[a]] < 0 {
				seen[x+stride[a]] = true
				stack = append(stack, x+stride[a])
			}
			if c[a] > 0 && !seen[x-stride[a]] && lab[x-stride[a]] < 0 {
				seen[x-stride[a]] = true
				stack = append(stack, x-stride[a])
			}
		}
	}
	for x := range seen {
		if !seen[x] {
			in.set(x%nx, x/nx%n[1], x/nxy)
		}
	}
}

// castAxis finds where every grid line along axis a passes through a triangle.
func castAxis(s *Soup, normals []Vec, a int, o Vec, h float64, n [3]int, crackEps float64) (axisHits, *bitGrid) {
	b, c := (a+1)%3, (a+2)%3
	nb, nc := n[b], n[c]
	bg := newBitGrid(n)
	type rec struct {
		line int32
		hit
	}
	var recs []rec
	cnt := make([]int32, nb*nc+1)
	for ti := range s.T {
		t := &s.T[ti]
		nr := normals[ti]
		if math.Abs(nr[a]) < 1e-5 {
			continue
		}
		var lo, hi [3]float64
		for k := 0; k < 3; k++ {
			lo[k] = math.Min(t[0][k], math.Min(t[1][k], t[2][k]))
			hi[k] = math.Max(t[0][k], math.Max(t[1][k], t[2][k]))
		}
		b0 := int(math.Ceil((lo[b] - crackEps - o[b]) / h))
		b1 := int(math.Floor((hi[b] + crackEps - o[b]) / h))
		c0 := int(math.Ceil((lo[c] - crackEps - o[c]) / h))
		c1 := int(math.Floor((hi[c] + crackEps - o[c]) / h))
		if b0 > b1 || c0 > c1 {
			continue
		}
		// edge functions: signed distance (mm) to each projected edge, positive inside
		var ex, ey, ed [3]float64
		sgn := 1.0
		if nr[a] < 0 {
			sgn = -1
		}
		for k := 0; k < 3; k++ {
			p, q := t[k], t[(k+1)%3]
			dx, dy := q[b]-p[b], q[c]-p[c]
			l := math.Hypot(dx, dy)
			if l < 1e-12 {
				ed[k] = math.Inf(1)
				continue
			}
			ex[k], ey[k] = -dy/l*sgn, dx/l*sgn
			ed[k] = -(ex[k]*p[b] + ey[k]*p[c])
		}
		d := nr.Dot(t[0])
		for jc := c0; jc <= c1; jc++ {
			y := o[c] + h*float64(jc)
			for jb := b0; jb <= b1; jb++ {
				x := o[b] + h*float64(jb)
				d0, d1, d2 := ex[0]*x+ey[0]*y+ed[0], ex[1]*x+ey[1]*y+ed[1], ex[2]*x+ey[2]*y+ed[2]
				if d0 < -crackEps || d1 < -crackEps || d2 < -crackEps {
					continue
				}
				rim := d0 < 0 || d1 < 0 || d2 < 0
				z := (d - nr[b]*x - nr[c]*y) / nr[a]
				z = math.Max(lo[a], math.Min(hi[a], z))
				i := int(math.Floor((z - o[a]) / h))
				switch a {
				case 0:
					bg.set(i, jb, jc)
				case 1:
					bg.set(jc, i, jb)
				case 2:
					bg.set(jb, jc, i)
				}
				ln := int32(jb + nb*jc)
				cnt[ln+1]++
				recs = append(recs, rec{ln, hit{z, int32(ti), rim}})
			}
		}
	}
	for i := 1; i < len(cnt); i++ {
		cnt[i] += cnt[i-1]
	}
	out := make([]hit, len(recs))
	pos := append([]int32(nil), cnt...)
	for _, r := range recs {
		out[pos[r.line]] = r.hit
		pos[r.line]++
	}
	for ln := 0; ln+1 < len(cnt); ln++ {
		v := out[cnt[ln]:cnt[ln+1]]
		if len(v) > 1 {
			sort.Slice(v, func(i, j int) bool { return v[i].t < v[j].t })
		}
	}
	return axisHits{start: cnt, h: out}, bg
}

// floodSolid pours air in from outside and returns the grid points that stay dry.
func floodSolid(hx *axisHits, cross *[3]*bitGrid, n [3]int, o Vec, h float64) *bitGrid {
	type run struct{ s, e int32 }
	lines := n[1] * n[2]
	first := make([]int32, lines+1)
	runs := make([]run, 0, lines*2)
	for ln := 0; ln < lines; ln++ {
		first[ln] = int32(len(runs))
		s := int32(0)
		for _, ht := range hx.h[hx.start[ln]:hx.start[ln+1]] {
			i := int32(math.Floor((ht.t - o[0]) / h))
			if i >= s {
				runs = append(runs, run{s, i})
				s = i + 1
			}
		}
		runs = append(runs, run{s, int32(n[0] - 1)})
	}
	first[lines] = int32(len(runs))
	uf := make([]int32, len(runs))
	for i := range uf {
		uf[i] = int32(i)
	}
	find := func(x int32) int32 {
		for uf[x] != x {
			uf[x] = uf[uf[x]]
			x = uf[x]
		}
		return x
	}
	open := func(row []uint64, a, b int32) bool { // any passable grid edge between a and b?
		wa, wb := a>>6, b>>6
		for w := wa; w <= wb; w++ {
			m := ^uint64(0)
			if w == wa {
				m &= ^uint64(0) << (uint(a) & 63)
			}
			if w == wb {
				m &= ^uint64(0) >> (63 - uint(b)&63)
			}
			if ^row[w]&m != 0 {
				return true
			}
		}
		return false
	}
	join := func(la, lb int, row []uint64) {
		a, ae := first[la], first[la+1]
		b, be := first[lb], first[lb+1]
		for a < ae && b < be {
			s, e := max(runs[a].s, runs[b].s), min(runs[a].e, runs[b].e)
			if s <= e {
				if ra, rb := find(a), find(b); ra != rb && open(row, s, e) {
					uf[rb] = ra
				}
			}
			if runs[a].e < runs[b].e {
				a++
			} else {
				b++
			}
		}
	}
	for k := 0; k < n[2]; k++ {
		for j := 0; j < n[1]; j++ {
			ln := j + k*n[1]
			if j+1 < n[1] {
				join(ln, ln+1, cross[1].row(j, k))
			}
			if k+1 < n[2] {
				join(ln, ln+n[1], cross[2].row(j, k))
			}
		}
	}
	air := find(0)
	in := newBitGrid(n)
	for ln := 0; ln < lines; ln++ {
		row := in.words[ln*in.w : (ln+1)*in.w]
		for r := first[ln]; r < first[ln+1]; r++ {
			if find(r) != air {
				for i := runs[r].s; i <= runs[r].e; i++ {
					row[i>>6] |= 1 << (uint(i) & 63)
				}
			}
		}
	}
	return in
}

// ---- cell tables ----------------------------------------------------------

// Cube corners are numbered dx+2dy+4dz; edges are numbered axis*4+index.
var cubeEdge [8][8]int8    // edge between two corners, or -1
var cellComp [256][12]int8 // which surface sheet an edge belongs to, or -1
var cubeFaces [6][4]int    // corners of each face in cyclic order

func init() {
	for a := range cubeEdge {
		for b := range cubeEdge[a] {
			cubeEdge[a][b] = -1
		}
	}
	for a := 0; a < 3; a++ {
		b, c := (a+1)%3, (a+2)%3
		for i := 0; i < 4; i++ {
			p := (i&1)<<b | (i>>1)<<c
			q := p | 1<<a
			cubeEdge[p][q], cubeEdge[q][p] = int8(a*4+i), int8(a*4+i)
		}
		for s := 0; s < 2; s++ {
			base := s << a
			cubeFaces[a*2+s] = [4]int{base, base | 1<<b, base | 1<<b | 1<<c, base | 1<<c}
		}
	}
	for cfg := 0; cfg < 256; cfg++ {
		var uf [12]int8
		for i := range uf {
			uf[i] = int8(i)
		}
		var find func(int8) int8
		find = func(x int8) int8 {
			if uf[x] == x {
				return x
			}
			return find(uf[x])
		}
		isIn := func(c int) bool { return cfg>>c&1 != 0 }
		for _, f := range cubeFaces {
			var e []int8
			for k := 0; k < 4; k++ {
				if isIn(f[k]) != isIn(f[(k+1)%4]) {
					e = append(e, cubeEdge[f[k]][f[(k+1)%4]])
				}
			}
			if len(e) == 2 {
				uf[find(e[0])] = find(e[1])
			} else if len(e) == 4 { // diagonal: plastic stays joined, air is separated
				for k := 0; k < 4; k++ {
					if !isIn(f[k]) {
						uf[find(cubeEdge[f[k]][f[(k+1)%4]])] = find(cubeEdge[f[k]][f[(k+3)%4]])
					}
				}
			}
		}
		id := map[int8]int8{}
		for i := range cellComp[cfg] {
			cellComp[cfg][i] = -1
		}
		for a := 0; a < 8; a++ {
			for b := a + 1; b < 8; b++ {
				if e := cubeEdge[a][b]; e >= 0 && isIn(a) != isIn(b) {
					r := find(e)
					if _, ok := id[r]; !ok {
						id[r] = int8(len(id))
					}
					cellComp[cfg][e] = id[r]
				}
			}
		}
	}
}

func config(in *bitGrid, i, j, k int) int {
	c := 0
	for z := 0; z < 2; z++ {
		for y := 0; y < 2; y++ {
			row := in.row(j+y, k+z)
			for x := 0; x < 2; x++ {
				if row[(i+x)>>6]>>(uint(i+x)&63)&1 != 0 {
					c |= 1 << (x + 2*y + 4*z)
				}
			}
		}
	}
	return c
}

// fixTouching fills single grid points where two bodies would touch only along a line,
// which a slicer reports as a "non-manifold edge".
func fixTouching(in *bitGrid) int {
	n := in.n
	fixed := 0
	for pass := 0; pass < 50; pass++ {
		changed := 0
		for a := 0; a < 3; a++ { // faces perpendicular to axis a
			b, c := (a+1)%3, (a+2)%3
			var db, dc, da [3]int
			db[b], dc[c], da[a] = 1, 1, 1
			for k := 1; k < n[2]-2; k++ {
				for j := 1; j < n[1]-2; j++ {
					r00 := in.row(j, k)
					rb := in.row(j+db[1], k+db[2])
					rc := in.row(j+dc[1], k+dc[2])
					rbc := in.row(j+db[1]+dc[1], k+db[2]+dc[2])
					for w := 0; w < in.w; w++ {
						if r00[w]|rb[w]|rc[w]|rbc[w] == 0 {
							continue
						}
						p, q, r, s := r00[w], shr(rb, w, db[0]), shr(rc, w, dc[0]), shr(rbc, w, db[0]+dc[0])
						amb := (p ^ q) & (p ^ r) & ^(p ^ s)
						for amb != 0 {
							i := w<<6 + bits.TrailingZeros64(amb)
							amb &= amb - 1
							if i < 1 || i >= n[0]-2 {
								continue
							}
							// both neighbouring cells join the two halves into one sheet?
							if !sheetsJoin(in, i, j, k, a, 0) || !sheetsJoin(in, i-da[0], j-da[1], k-da[2], a, 1) {
								continue
							}
							if in.get(i, j, k) {
								if !in.get(i+db[0], j+db[1], k+db[2]) {
									in.set(i+db[0], j+db[1], k+db[2])
									changed++
								}
							} else {
								in.set(i, j, k)
								changed++
							}
						}
					}
				}
			}
		}
		fixed += changed
		if changed == 0 {
			break
		}
	}
	return fixed
}

func shr(r []uint64, w, s int) uint64 {
	if s == 0 {
		return r[w]
	}
	v := r[w] >> 1
	if w+1 < len(r) {
		v |= r[w+1] << 63
	}
	return v
}

func sheetsJoin(in *bitGrid, i, j, k, axis, side int) bool {
	cfg := config(in, i, j, k)
	f := cubeFaces[axis*2+side]
	c := &cellComp[cfg]
	first := int8(-2)
	for q := 0; q < 4; q++ {
		e := c[cubeEdge[f[q]][f[(q+1)%4]]]
		if e < 0 {
			return false // no longer a diagonal face (already changed)
		}
		if first == -2 {
			first = e
		} else if e != first {
			return false
		}
	}
	return true
}

// ---- surface --------------------------------------------------------------

type qef struct {
	a          [6]float64 // xx xy xz yy yz zz of sum n*nT
	b          Vec        // sum n*(n.p)
	sum        Vec
	cnt        float64
	ci, cj, ck int32
}

func (q *qef) add(p, n Vec) {
	d := n.Dot(p)
	q.a[0] += n[0] * n[0]
	q.a[1] += n[0] * n[1]
	q.a[2] += n[0] * n[2]
	q.a[3] += n[1] * n[1]
	q.a[4] += n[1] * n[2]
	q.a[5] += n[2] * n[2]
	q.b = q.b.Add(n.Mul(d))
	q.sum = q.sum.Add(p)
	q.cnt++
}

func (q *qef) mulA(v Vec) Vec {
	return Vec{
		q.a[0]*v[0] + q.a[1]*v[1] + q.a[2]*v[2],
		q.a[1]*v[0] + q.a[3]*v[1] + q.a[4]*v[2],
		q.a[2]*v[0] + q.a[4]*v[1] + q.a[5]*v[2],
	}
}

// solve finds the point closest to all face planes that meet in this cell.
func (q *qef) solve() Vec {
	m := q.sum.Mul(1 / q.cnt)
	r := q.b.Sub(q.mulA(m))
	val, vec := eigenSym(q.a)
	mx := math.Max(val[0], math.Max(val[1], val[2]))
	x := m
	for k := 0; k < 3; k++ {
		if val[k] > 0.02*mx && val[k] > 1e-9 {
			x = x.Add(vec[k].Mul(vec[k].Dot(r) / val[k]))
		}
	}
	return x
}

// eigenSym: Jacobi eigenvalues of a symmetric 3x3 matrix.
func eigenSym(s [6]float64) ([3]float64, [3]Vec) {
	a := [3][3]float64{{s[0], s[1], s[2]}, {s[1], s[3], s[4]}, {s[2], s[4], s[5]}}
	v := [3][3]float64{{1, 0, 0}, {0, 1, 0}, {0, 0, 1}}
	for it := 0; it < 12; it++ {
		if a[0][1]*a[0][1]+a[0][2]*a[0][2]+a[1][2]*a[1][2] < 1e-24 {
			break
		}
		for p := 0; p < 2; p++ {
			for q := p + 1; q < 3; q++ {
				if math.Abs(a[p][q]) < 1e-15 {
					continue
				}
				th := (a[q][q] - a[p][p]) / (2 * a[p][q])
				t := 1 / (math.Abs(th) + math.Sqrt(th*th+1))
				if th < 0 {
					t = -t
				}
				c := 1 / math.Sqrt(t*t+1)
				sn := t * c
				for k := 0; k < 3; k++ {
					x, y := a[k][p], a[k][q]
					a[k][p], a[k][q] = c*x-sn*y, sn*x+c*y
				}
				for k := 0; k < 3; k++ {
					x, y := a[p][k], a[q][k]
					a[p][k], a[q][k] = c*x-sn*y, sn*x+c*y
				}
				for k := 0; k < 3; k++ {
					x, y := v[k][p], v[k][q]
					v[k][p], v[k][q] = c*x-sn*y, sn*x+c*y
				}
			}
		}
	}
	return [3]float64{a[0][0], a[1][1], a[2][2]},
		[3]Vec{{v[0][0], v[1][0], v[2][0]}, {v[0][1], v[1][1], v[2][1]}, {v[0][2], v[1][2], v[2][2]}}
}

// contourStats counts surface samples: all, on a certified face, facing the wrong way,
// and without any drawn face (a patch).
type contourStats struct{ edges, known, back, bare int }

func contour(s *Soup, normals []Vec, in *bitGrid, hits *[3]axisHits, o Vec, h float64, n [3]int) (*Mesh, contourStats) {
	var qs []qef
	type quad struct {
		v [4]int32
		n Vec // surface direction at the crossing
	}
	var quads []quad
	var st contourStats

	// vertex ids of two neighbouring layers of cells, 4 possible sheets per cell
	nx, ny := n[0], n[1]
	layer := [2][]int32{make([]int32, nx*ny*4), make([]int32, nx*ny*4)}
	used := [2][]int32{}
	vertex := func(i, j, k int, e int8, p, nr Vec, k0 int) int32 {
		cfg := config(in, i, j, k)
		slot := (i+j*nx)*4 + int(cellComp[cfg][e])
		L := k - k0 // 0 = lower layer, 1 = upper layer
		id := layer[L][slot]
		if id == 0 {
			qs = append(qs, qef{ci: int32(i), cj: int32(j), ck: int32(k)})
			id = int32(len(qs))
			layer[L][slot] = id
			used[L] = append(used[L], int32(slot))
		}
		qs[id-1].add(p, nr)
		return id - 1
	}
	emit := func(a, i, j, k, k0 int, lowIn bool) {
		g := [3]int{i, j, k}
		b, c := (a+1)%3, (a+2)%3
		ha := &hits[a]
		ln := g[b] + n[b]*g[c]
		var p, nr, axisDir Vec
		for q := 0; q < 3; q++ {
			p[q] = o[q] + h*float64(g[q])
		}
		axisDir[a] = 1
		if !lowIn {
			axisDir[a] = -1
		}
		zlo := p[a]
		best := int32(-1)
		var bt float64
		for _, ht := range ha.h[ha.start[ln]:ha.start[ln+1]] {
			c := int(math.Floor((ht.t - o[a]) / h))
			if c < g[a] {
				continue
			}
			if c > g[a] {
				break
			}
			if best < 0 || lowIn { // keep the crossing nearest to the air side
				best, bt = ht.tri, ht.t
			}
		}
		st.edges++
		if best < 0 {
			st.bare++
			p[a] = zlo + h/2
			nr = axisDir
		} else {
			p[a] = bt
			nr = normals[best]
			if s.Known[best] {
				st.known++
				if nr[a]*axisDir[a] < 0 {
					st.back++
				}
			}
			if nr[a]*axisDir[a] < 0 {
				nr = nr.Mul(-1)
			}
		}
		var q quad
		q.n = nr
		for x, d := range [4][2]int{{-1, -1}, {0, -1}, {0, 0}, {-1, 0}} {
			cell := g
			cell[b] += d[0]
			cell[c] += d[1]
			e := int8(a*4 + (-d[0]) + 2*(-d[1]))
			q.v[x] = vertex(cell[0], cell[1], cell[2], e, p, nr, k0)
		}
		if !lowIn {
			q.v[1], q.v[3] = q.v[3], q.v[1]
		}
		quads = append(quads, q)
	}
	for k := 0; k+1 < n[2]; k++ {
		// layer[0] = cells k-1, layer[1] = cells k
		for j := 0; j+1 < n[1]; j++ {
			r := in.row(j, k)
			ry := in.row(j+1, k)
			rz := in.row(j, k+1)
			for w := range r {
				if r[w]|ry[w]|rz[w] == 0 && (w+1 >= len(r) || r[w+1]&1 == 0) {
					continue
				}
				for d := r[w] ^ shr(r, w, 1); d != 0; d &= d - 1 {
					i := w<<6 + bits.TrailingZeros64(d)
					emit(0, i, j, k, k-1, in.get(i, j, k))
				}
				for d := r[w] ^ ry[w]; d != 0; d &= d - 1 {
					i := w<<6 + bits.TrailingZeros64(d)
					emit(1, i, j, k, k-1, in.get(i, j, k))
				}
				for d := r[w] ^ rz[w]; d != 0; d &= d - 1 {
					i := w<<6 + bits.TrailingZeros64(d)
					emit(2, i, j, k, k-1, in.get(i, j, k))
				}
			}
		}
		for _, x := range used[0] {
			layer[0][x] = 0
		}
		used[0] = used[0][:0]
		layer[0], layer[1] = layer[1], layer[0]
		used[0], used[1] = used[1], used[0]
	}

	m := &Mesh{V: make([]Vec, len(qs)), F: make([][3]int32, 0, len(quads)*2)}
	for i := range qs {
		q := &qs[i]
		v := q.solve()
		cell := [3]int32{q.ci, q.cj, q.ck}
		for a := 0; a < 3; a++ { // stay inside the cell so sheets never cross each other
			l := o[a] + h*float64(cell[a])
			v[a] = math.Max(l, math.Min(l+h, v[a]))
		}
		m.V[i] = v
	}
	for _, q := range quads {
		a, b, c, d := q.v[0], q.v[1], q.v[2], q.v[3]
		fit := func(x, y, z int32) float64 {
			return m.V[y].Sub(m.V[x]).Cross(m.V[z].Sub(m.V[x])).Unit().Dot(q.n)
		}
		if math.Min(fit(a, b, c), fit(a, c, d)) >= math.Min(fit(a, b, d), fit(b, c, d)) {
			m.F = append(m.F, [3]int32{a, b, c}, [3]int32{a, c, d})
		} else {
			m.F = append(m.F, [3]int32{a, b, d}, [3]int32{b, c, d})
		}
	}
	return m, st
}
