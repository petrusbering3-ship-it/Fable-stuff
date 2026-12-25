package main

import "math"

// Vec is a 3D point or direction. All finished meshes are in millimetres.
type Vec [3]float64

func (a Vec) Add(b Vec) Vec     { return Vec{a[0] + b[0], a[1] + b[1], a[2] + b[2]} }
func (a Vec) Sub(b Vec) Vec     { return Vec{a[0] - b[0], a[1] - b[1], a[2] - b[2]} }
func (a Vec) Mul(s float64) Vec { return Vec{a[0] * s, a[1] * s, a[2] * s} }
func (a Vec) Dot(b Vec) float64 { return a[0]*b[0] + a[1]*b[1] + a[2]*b[2] }
func (a Vec) Len() float64      { return math.Sqrt(a.Dot(a)) }
func (a Vec) Cross(b Vec) Vec {
	return Vec{a[1]*b[2] - a[2]*b[1], a[2]*b[0] - a[0]*b[2], a[0]*b[1] - a[1]*b[0]}
}
func (a Vec) Unit() Vec {
	l := a.Len()
	if l == 0 {
		return Vec{}
	}
	return a.Mul(1 / l)
}

// Mat is an affine transform: 3x3 matrix (row major) plus translation.
type Mat struct {
	R [9]float64
	T Vec
}

var identity = Mat{R: [9]float64{1, 0, 0, 0, 1, 0, 0, 0, 1}}

func (m Mat) Dir(v Vec) Vec {
	return Vec{
		m.R[0]*v[0] + m.R[1]*v[1] + m.R[2]*v[2],
		m.R[3]*v[0] + m.R[4]*v[1] + m.R[5]*v[2],
		m.R[6]*v[0] + m.R[7]*v[1] + m.R[8]*v[2],
	}
}
func (m Mat) Apply(v Vec) Vec { return m.Dir(v).Add(m.T) }

// Then returns the transform "first n, then m" (m applied to the result of n).
func (m Mat) Compose(n Mat) Mat {
	var r Mat
	for i := 0; i < 3; i++ {
		for j := 0; j < 3; j++ {
			r.R[i*3+j] = m.R[i*3]*n.R[j] + m.R[i*3+1]*n.R[3+j] + m.R[i*3+2]*n.R[6+j]
		}
	}
	r.T = m.Apply(n.T)
	return r
}
func (m Mat) Det() float64 {
	r := m.R
	return r[0]*(r[4]*r[8]-r[5]*r[7]) - r[1]*(r[3]*r[8]-r[5]*r[6]) + r[2]*(r[3]*r[7]-r[4]*r[6])
}

// Mesh is an indexed triangle mesh in millimetres.
type Mesh struct {
	V []Vec
	F [][3]int32
}

func (m *Mesh) Bounds() (lo, hi Vec) {
	lo = Vec{math.Inf(1), math.Inf(1), math.Inf(1)}
	hi = Vec{math.Inf(-1), math.Inf(-1), math.Inf(-1)}
	for _, v := range m.V {
		for k := 0; k < 3; k++ {
			lo[k] = math.Min(lo[k], v[k])
			hi[k] = math.Max(hi[k], v[k])
		}
	}
	return
}

func (m *Mesh) Volume() float64 {
	s := 0.0
	for _, f := range m.F {
		s += m.V[f[0]].Dot(m.V[f[1]].Cross(m.V[f[2]]))
	}
	return s / 6
}

// MeshProblems counts everything that would make a slicer complain.
type MeshProblems struct {
	OpenEdges, BadEdges, FlippedEdges, ZeroFaces, BadVertices int
}

func (p MeshProblems) OK() bool { return p == MeshProblems{} }

// Check tests that the mesh is a closed, consistently oriented 2-manifold.
func (m *Mesh) Check() MeshProblems {
	var p MeshProblems
	// For every vertex: the list of (next, previous) neighbours of its triangles.
	start := make([]int32, len(m.V)+1)
	for _, f := range m.F {
		if f[0] == f[1] || f[1] == f[2] || f[0] == f[2] {
			p.ZeroFaces++
			continue
		}
		for _, v := range f {
			start[v+1]++
		}
	}
	for i := 1; i < len(start); i++ {
		start[i] += start[i-1]
	}
	type fan struct{ a, b int32 }
	fans := make([]fan, start[len(m.V)])
	fill := append([]int32(nil), start...)
	for _, f := range m.F {
		if f[0] == f[1] || f[1] == f[2] || f[0] == f[2] {
			continue
		}
		for k := 0; k < 3; k++ {
			v := f[k]
			fans[fill[v]] = fan{f[(k+1)%3], f[(k+2)%3]}
			fill[v]++
		}
	}
	count := func(from, to int32) (n int) {
		for _, x := range fans[start[from]:start[from+1]] {
			if x.a == to {
				n++
			}
		}
		return
	}
	for v := range m.V {
		l := fans[start[v]:start[v+1]]
		for _, x := range l {
			n := count(int32(v), x.a)
			o := count(x.a, int32(v))
			switch {
			case o == 0 && n == 1:
				p.OpenEdges++
			case o == 0:
				p.FlippedEdges++
			case n > 1:
				p.BadEdges++
			}
		}
		if len(l) == 0 {
			continue
		}
		// all triangles around a vertex must form one closed ring
		n, c := 0, l[0].a
		for n <= len(l) {
			next := int32(-1)
			for _, x := range l {
				if x.a == c {
					next = x.b
					break
				}
			}
			n++
			c = next
			if c < 0 || c == l[0].a {
				break
			}
		}
		if n != len(l) {
			p.BadVertices++
		}
	}
	return p
}
