package main

import "math"

// simplify removes triangles that are not needed to describe the shape (a flat wall
// does not need thousands of them) without moving the surface by more than tol mm and
// without ever opening a hole.
func simplify(m *Mesh, tol float64) *Mesh {
	nv := len(m.V)
	V := append([]Vec(nil), m.V...)
	F := append([][3]int32(nil), m.F...)
	dead := make([]bool, len(F))

	deg := make([]int32, nv+1)
	for _, f := range F {
		deg[f[0]]++
		deg[f[1]]++
		deg[f[2]]++
	}
	back := make([]int32, len(F)*3)
	vf := make([][]int32, nv)
	o := int32(0)
	for v := 0; v < nv; v++ {
		vf[v] = back[o : o : o+deg[v]]
		o += deg[v]
	}
	for i, f := range F {
		for _, v := range f {
			vf[v] = append(vf[v], int32(i))
		}
	}
	Q := make([][10]float64, nv)
	for _, f := range F {
		n := V[f[1]].Sub(V[f[0]]).Cross(V[f[2]].Sub(V[f[0]]))
		if n.Len() < 1e-12 {
			continue
		}
		n = n.Unit()
		d := -n.Dot(V[f[0]])
		p := [4]float64{n[0], n[1], n[2], d}
		for _, v := range f {
			x := 0
			for a := 0; a < 4; a++ {
				for b := a; b < 4; b++ {
					Q[v][x] += p[a] * p[b]
					x++
				}
			}
		}
	}
	cost := func(q *[10]float64, v Vec) float64 {
		x, y, z := v[0], v[1], v[2]
		return q[0]*x*x + 2*q[1]*x*y + 2*q[2]*x*z + 2*q[3]*x + q[4]*y*y + 2*q[5]*y*z + 2*q[6]*y + q[7]*z*z + 2*q[8]*z + q[9]
	}
	mark := make([]int32, nv)
	stamp := int32(0)
	// linkOK: collapsing a-b keeps the surface a clean closed skin only if the two
	// points share exactly two neighbours.
	linkOK := func(a, b int32) bool {
		stamp++
		for _, f := range vf[a] {
			if dead[f] {
				continue
			}
			for _, v := range F[f] {
				mark[v] = stamp
			}
		}
		shared := 0
		s0 := stamp
		stamp++
		for _, f := range vf[b] {
			if dead[f] {
				continue
			}
			for _, v := range F[f] {
				if v != a && v != b && mark[v] == s0 {
					mark[v] = stamp
					shared++
				}
			}
		}
		return shared == 2
	}
	// flips: would moving v to p turn a triangle over or squash it flat?
	flips := func(v, other int32, p Vec) bool {
		for _, fi := range vf[v] {
			if dead[fi] {
				continue
			}
			f := F[fi]
			k := 0
			for f[k] != v {
				k++
			}
			a, b := f[(k+1)%3], f[(k+2)%3]
			if a == other || b == other {
				continue
			}
			e1, e2 := V[a].Sub(p), V[b].Sub(p)
			n1 := e1.Cross(e2)
			n0 := V[a].Sub(V[v]).Cross(V[b].Sub(V[v]))
			l1, l0 := n1.Len(), n0.Len()
			longest := math.Max(e1.Len(), math.Max(e2.Len(), V[a].Sub(V[b]).Len()))
			if l1 < 1e-3*longest*0.5 || l1 < 1e-7 { // thinner than about half a micron
				return true
			}
			if l0 > 1e-9 && n1.Dot(n0) < 0.5*l1*l0 {
				return true
			}
		}
		return false
	}
	lim := tol * tol
	// Each point may take part in one merge per pass. That keeps the fans of triangles
	// small, which makes large flat areas fast.
	busy := make([]int32, nv)
	for pass := 0; pass < 80; pass++ {
		changed, tick := 0, int32(pass+1)
		if pass%4 == 3 { // drop finished triangles so later passes are short
			live := 0
			for i := range dead {
				if !dead[i] {
					live++
				}
			}
			if live*2 < len(F) {
				F2 := make([][3]int32, 0, live)
				for i := range vf {
					vf[i] = vf[i][:0]
				}
				for i, f := range F {
					if !dead[i] {
						for _, v := range f {
							vf[v] = append(vf[v], int32(len(F2)))
						}
						F2 = append(F2, f)
					}
				}
				F, dead = F2, make([]bool, live)
			}
		}
		// start strict, so perfectly flat areas go first and curves are touched last
		thr := lim * math.Pow(10, float64(min(pass, 6)-6))
		for fi := range F {
			if dead[fi] {
				continue
			}
			for k := 0; k < 3; k++ {
				a, b := F[fi][k], F[fi][(k+1)%3]
				if busy[a] == tick || busy[b] == tick {
					continue
				}
				var q [10]float64
				for i := range q {
					q[i] = Q[a][i] + Q[b][i]
				}
				ca, cb := cost(&q, V[a]), cost(&q, V[b])
				if cb < ca {
					a, b = b, a
					ca, cb = cb, ca
				}
				try := func(p Vec) bool {
					return !flips(a, b, p) && !flips(b, a, p)
				}
				p := V[a]
				ok := false
				if ca <= thr && linkOK(a, b) {
					if ok = try(p); !ok && cb <= thr {
						p = V[b]
						ok = try(p)
					}
					if !ok {
						p = V[a].Add(V[b]).Mul(0.5)
						ok = cost(&q, p) <= thr && try(p)
					}
				}
				if !ok {
					continue
				}
				V[a] = p
				Q[a] = q
				busy[a] = tick
				keep := vf[a][:0:0]
				for _, f := range vf[a] {
					if dead[f] {
						continue
					}
					if F[f][0] == b || F[f][1] == b || F[f][2] == b {
						dead[f] = true
						continue
					}
					keep = append(keep, f)
				}
				for _, f := range vf[b] {
					if dead[f] {
						continue
					}
					for x := range F[f] {
						if F[f][x] == b {
							F[f][x] = a
						}
					}
					keep = append(keep, f)
				}
				vf[a], vf[b] = keep, nil
				changed++
				break
			}
		}
		if pass >= 6 && changed*500 <= len(F) && (changed == 0 || pass > 30) {
			break
		}
	}
	out := &Mesh{}
	idx := make([]int32, nv)
	for i := range idx {
		idx[i] = -1
	}
	for i, f := range F {
		if dead[i] {
			continue
		}
		var g [3]int32
		for k, v := range f {
			if idx[v] < 0 {
				idx[v] = int32(len(out.V))
				out.V = append(out.V, V[v])
			}
			g[k] = idx[v]
		}
		out.F = append(out.F, g)
	}
	return out
}
