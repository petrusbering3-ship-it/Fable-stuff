package main

import (
	"archive/zip"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// box makes a simple closed block, standing on the plate and centred.
func box(x, y, z float64) *Model {
	m := &Model{Size: Vec{x, y, z}, Volume: x * y * z, Contact: x * y}
	for i := 0; i < 8; i++ {
		m.Mesh.V = append(m.Mesh.V, Vec{x * (float64(i&1) - 0.5), y * (float64(i>>1&1) - 0.5), z * float64(i>>2)})
	}
	for _, q := range [][4]int32{{0, 2, 3, 1}, {4, 5, 7, 6}, {0, 1, 5, 4}, {2, 6, 7, 3}, {0, 4, 6, 2}, {1, 3, 7, 5}} {
		m.Mesh.F = append(m.Mesh.F, [3]int32{q[0], q[1], q[2]}, [3]int32{q[0], q[2], q[3]})
	}
	return m
}

func TestPlates(t *testing.T) {
	kinds := []*Model{box(32, 16, 9.6), box(8, 8, 3.2), box(64, 8, 9.6), box(128, 128, 3.2), box(5, 21, 4), box(300, 12, 5)}
	counts := []int{140, 400, 60, 7, 33, 9}
	var items []packItem
	for i, m := range kinds {
		items = append(items, packItem{i, counts[i], shapesOf(m)})
	}
	for name, pack := range map[string]func([]packItem) [][]placed{"full": packPlates, "rows": packRows} {
		got := make([]int, len(kinds))
		for _, plate := range pack(items) {
			type rect struct{ x0, y0, x1, y1 float64 }
			var l []rect
			for _, p := range plate {
				got[p.id]++
				w, h := kinds[p.id].Size[0]/2, kinds[p.id].Size[1]/2
				if p.turn%2 == 1 {
					w, h = h, w
				}
				r := rect{p.x - w, p.y - h, p.x + w, p.y + h}
				if r.x0 < edgeFree-0.01 || r.y0 < edgeFree-0.01 || r.x1 > bedX-edgeFree+0.01 || r.y1 > bedY-edgeFree+0.01 {
					t.Fatalf("%s: a brick is too close to the edge: %v", name, r)
				}
				for _, o := range l {
					dx, dy := math.Max(0, math.Max(o.x0-r.x1, r.x0-o.x1)), math.Max(0, math.Max(o.y0-r.y1, r.y0-o.y1))
					if math.Hypot(dx, dy) < brickGap-0.02 {
						t.Fatalf("%s: bricks are only %.2f mm apart", name, math.Hypot(dx, dy))
					}
				}
				l = append(l, r)
			}
		}
		for i := range counts {
			if got[i] != counts[i] {
				t.Errorf("%s: %d bricks of kind %d, want %d", name, got[i], i, counts[i])
			}
		}
	}
	if shapesOf(box(384, 384, 3)) != nil {
		t.Error("a 48x48 baseplate cannot fit")
	}
}

func TestColors(t *testing.T) {
	// a published CIEDE2000 test pair
	if d := deltaE(lab{50, 2.6772, -79.7751}, lab{50, 0, -82.7485}); math.Abs(d-2.0425) > 1e-4 {
		t.Errorf("colour difference %.4f, want 2.0425", d)
	}
	pick := matcher(defaultSettings().Filaments)
	for rgb, want := range map[string]int{"05131D": 0, "FFFFFF": 1, "F2CD37": 2, "3F3691": 3, "A0A5A9": 1, "6C6E68": 0} {
		if m := pick(Color{RGB: rgb}); m.To != want {
			t.Errorf("%s goes to %d, want %d", rgb, m.To, want)
		}
	}
	if matcher(nil)(Color{RGB: "FFFFFF"}).To != -1 {
		t.Error("no filament must give no match")
	}
}

func TestSettings(t *testing.T) {
	d := t.TempDir()
	if s := loadSettings(d); len(s.Filaments) != 4 || s.Layout != "rows" {
		t.Fatal("wrong defaults", s)
	}
	saveSettings(d, Settings{Filaments: []Filament{{"Red", "ff0000", false}, {"red", "00ff00", false}, {"Odd", "xyz", false}}, Layout: "full", Hard: true}.clean())
	s := loadSettings(d)
	if len(s.Filaments) != 1 || s.Filaments[0].RGB != "FF0000" || s.Layout != "full" || !s.Hard {
		t.Fatal("wrong settings", s)
	}
}

func TestMergeWants(t *testing.T) {
	c := Color{ID: -1000}
	l := mergeWants([]want{{file: "a", color: c, qty: 2}, {file: "b", color: c, qty: 1}, {file: "a", color: c, qty: 3}, {file: "a", color: c, tpu: true, qty: 4}})
	if len(l) != 3 || l[0].qty != 5 {
		t.Fatal(l)
	}
}

func TestSafeName(t *testing.T) {
	for in, want := range map[string]string{`75192 "A/B": C?`: "75192 A B C", "con": "_con", " . ": "set", "end.": "end"} {
		if got := safeName(in); got != want {
			t.Errorf("%q became %q, want %q", in, got, want)
		}
	}
}

func TestWrite3MF(t *testing.T) {
	m := box(32, 16, 9.6)
	if p := m.Mesh.Check(); !p.OK() {
		t.Fatal("the test block is not closed", p)
	}
	hang := box(8, 8, 8)
	hang.Overhang = 50
	f := filepath.Join(t.TempDir(), "x.3mf")
	if err := write3MF(f, "A & B", []plateObject{{"Brick <2x4>", m}, {"Hook", hang}}, []placed{{0, 0, 50, 50}, {1, 1, 100, 50}}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(f + ".tmp"); err == nil {
		t.Error("temporary file left behind")
	}
	z, err := zip.OpenReader(f)
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	all := map[string]string{}
	for _, e := range z.File {
		r, _ := e.Open()
		b, _ := io.ReadAll(r)
		all[e.Name] = string(b)
	}
	if s := all["3D/3dmodel.model"]; strings.Count(s, "<item ") != 2 || !strings.Contains(s, `unit="millimeter"`) || !strings.Contains(s, "Brick &lt;2x4&gt;") {
		t.Error("the plate file is wrong")
	}
	if strings.Count(all["Metadata/model_settings.config"], "enable_support") != 1 {
		t.Error("supports must be on for the hanging brick only")
	}
}
