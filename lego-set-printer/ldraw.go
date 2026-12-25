package main

import (
	"archive/zip"
	"bufio"
	"bytes"
	"fmt"
	"io"
	"path"
	"strconv"
	"strings"
	"sync"
)

// LDraw reads official part shapes straight out of complete.zip.
type LDraw struct {
	zr    *zip.ReadCloser
	files map[string]*zip.File // "parts/3001.dat", "p/stud.dat", lower case
	mu    sync.Mutex
	cache map[string]*ldFile
}

type ldRef struct {
	color  int
	m      Mat
	name   string // lower case, forward slashes
	invert bool
	ccw    bool
}
type ldPoly struct {
	color int
	n     int
	p     [4]Vec
	ccw   bool
}
type ldFile struct {
	name      string // key in files
	desc      string
	org       string // !LDRAW_ORG line
	certified bool
	refs      []ldRef
	polys     []ldPoly
}

func openLDraw(zipPath string) (*LDraw, error) {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return nil, fmt.Errorf("the LDraw library file is damaged: %w", err)
	}
	l := &LDraw{zr: zr, files: map[string]*zip.File{}, cache: map[string]*ldFile{}}
	for _, f := range zr.File {
		n := strings.ToLower(strings.ReplaceAll(f.Name, "\\", "/"))
		n = strings.TrimPrefix(n, "ldraw/")
		if strings.HasSuffix(n, ".dat") {
			l.files[n] = f
		}
	}
	if len(l.files) < 1000 {
		zr.Close()
		return nil, fmt.Errorf("the LDraw library file does not look right (only %d parts inside)", len(l.files))
	}
	return l, nil
}

func (l *LDraw) Close() { l.zr.Close() }

// HasPart says whether parts/<id>.dat exists.
func (l *LDraw) HasPart(id string) bool {
	_, ok := l.files["parts/"+strings.ToLower(id)+".dat"]
	return ok
}

func (l *LDraw) locate(ref string) string {
	ref = path.Clean(strings.ToLower(strings.ReplaceAll(ref, "\\", "/")))
	for _, d := range []string{"parts/", "p/"} {
		if _, ok := l.files[d+ref]; ok {
			return d + ref
		}
	}
	return ""
}

func (l *LDraw) raw(key string) ([]byte, error) {
	f, ok := l.files[key]
	if !ok {
		return nil, fmt.Errorf("%s is not in the LDraw library", key)
	}
	r, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return io.ReadAll(r)
}

func (l *LDraw) load(key string) (*ldFile, error) {
	l.mu.Lock()
	c := l.cache[key]
	l.mu.Unlock()
	if c != nil {
		return c, nil
	}
	b, err := l.raw(key)
	if err != nil {
		return nil, err
	}
	f := parseLDraw(key, b)
	l.mu.Lock()
	l.cache[key] = f
	l.mu.Unlock()
	return f, nil
}

func parseLDraw(key string, b []byte) *ldFile {
	f := &ldFile{name: key}
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(nil, 1<<20)
	ccw, invert, first := true, false, true
	for sc.Scan() {
		w := strings.Fields(sc.Text())
		if len(w) == 0 {
			continue
		}
		if w[0] == "0" {
			if first {
				f.desc = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(strings.TrimPrefix(sc.Text(), "\ufeff")), "0"))
				first = false
				continue
			}
			if len(w) < 2 {
				continue
			}
			switch w[1] {
			case "!LDRAW_ORG", "LDRAW_ORG":
				f.org = strings.Join(w[2:], " ")
			case "BFC":
				for _, t := range w[2:] {
					switch t {
					case "CERTIFY":
						f.certified = true
					case "NOCERTIFY":
						f.certified = false
					case "CCW":
						ccw = true
					case "CW":
						ccw = false
					case "INVERTNEXT":
						invert = true
					}
				}
			}
			continue
		}
		first = false
		num := func(i int) float64 { v, _ := strconv.ParseFloat(w[i], 64); return v }
		color := func() int { c, _ := strconv.ParseInt(w[1], 0, 64); return int(c) }
		switch w[0] {
		case "1":
			if len(w) >= 15 {
				f.refs = append(f.refs, ldRef{
					color: color(), invert: invert, ccw: ccw,
					name: strings.ToLower(strings.ReplaceAll(strings.Join(w[14:], " "), "\\", "/")),
					m: Mat{T: Vec{num(2), num(3), num(4)},
						R: [9]float64{num(5), num(6), num(7), num(8), num(9), num(10), num(11), num(12), num(13)}},
				})
			}
			invert = false
		case "3", "4":
			n := 3
			if w[0] == "4" {
				n = 4
			}
			if len(w) >= 2+3*n {
				p := ldPoly{color: color(), n: n, ccw: ccw}
				for i := 0; i < n; i++ {
					p.p[i] = Vec{num(2 + 3*i), num(3 + 3*i), num(4 + 3*i)}
				}
				f.polys = append(f.polys, p)
			}
		}
	}
	return f
}

// Soup is a pile of loose triangles in millimetres, print axes (Z up).
type Soup struct {
	T     [][3]Vec
	Known []bool // true when the outside direction of the triangle is certified
	Studs []Vec  // "up" direction of every stud
}

// ldrawToPrint turns LDraw axes (-Y up, 0.4 mm units) into print axes (Z up, mm).
var ldrawToPrint = Mat{R: [9]float64{0.4, 0, 0, 0, 0, 0.4, 0, -0.4, 0}}

// Flatten collects every triangle of a part, following all sub-files.
func (l *LDraw) Flatten(key string) (*Soup, error) {
	s := &Soup{}
	if err := l.flatten(key, ldrawToPrint, false, true, 0, s); err != nil {
		return nil, err
	}
	if len(s.T) == 0 {
		return nil, fmt.Errorf("%s contains no 3D shape", key)
	}
	return s, nil
}

func isStud(key string) bool {
	if !strings.HasPrefix(key, "p/stu") {
		return false
	}
	b := strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(key, "p/"), "stud"), ".dat")
	switch b {
	// real studs that stick out; stud3/stud4/... are the tubes underneath
	case "", "2", "2a", "a", "6", "6a", "10", "13", "15", "17a", "20", "p01", "26", "2s", "2s2", "2s2e", "h", "9", "8":
		return true
	}
	return false
}

func (l *LDraw) flatten(key string, m Mat, inv, cert bool, depth int, s *Soup) error {
	if depth > 30 {
		return fmt.Errorf("%s: files refer to each other in a circle", key)
	}
	f, err := l.load(key)
	if err != nil {
		return err
	}
	cert = cert && f.certified
	flip := inv != (m.Det() < 0)
	if isStud(key) {
		s.Studs = append(s.Studs, m.Dir(Vec{0, -1, 0}).Unit())
	} else if strings.HasPrefix(key, "p/stug") {
		// groups of studs refer to stud files, which are counted there
	}
	add := func(a, b, c Vec, fl bool) {
		if b.Sub(a).Cross(c.Sub(a)).Len() < 1e-9 {
			return
		}
		if fl {
			b, c = c, b
		}
		s.T = append(s.T, [3]Vec{a, b, c})
		s.Known = append(s.Known, cert)
	}
	for i := range f.polys {
		p := &f.polys[i]
		fl := flip != !p.ccw
		var q [4]Vec
		for k := 0; k < p.n; k++ {
			q[k] = m.Apply(p.p[k])
		}
		if p.n == 3 {
			add(q[0], q[1], q[2], fl)
			continue
		}
		// split the quad along the diagonal that keeps both halves facing the same way
		n1 := q[1].Sub(q[0]).Cross(q[2].Sub(q[0]))
		n2 := q[2].Sub(q[0]).Cross(q[3].Sub(q[0]))
		if n1.Dot(n2) >= 0 {
			add(q[0], q[1], q[2], fl)
			add(q[0], q[2], q[3], fl)
		} else {
			add(q[1], q[2], q[3], fl)
			add(q[1], q[3], q[0], fl)
		}
	}
	for i := range f.refs {
		r := &f.refs[i]
		k := l.locate(r.name)
		if k == "" {
			return fmt.Errorf("%s needs %s, which is missing from the LDraw library", key, r.name)
		}
		if err := l.flatten(k, m.Compose(r.m), inv != r.invert, cert, depth+1, s); err != nil {
			return err
		}
	}
	return nil
}
