package main

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// Filament is one roll the user owns.
type Filament struct {
	Name  string `json:"name"`
	RGB   string `json:"rgb"`
	Trans bool   `json:"trans"`
}

// Settings are remembered between visits.
type Settings struct {
	Filaments []Filament `json:"filaments"`
	Mine      bool       `json:"mine"`   // print in the user's own colours
	Layout    string     `json:"layout"` // "rows" or "full"
	Hard      bool       `json:"hard"`   // no TPU: print rubber parts in normal plastic
}

func defaultSettings() Settings {
	return Settings{Mine: true, Layout: "rows", Filaments: []Filament{
		{"Black", "1C1C1E", false}, {"White", "FFFFFF", false}, {"Yellow", "F7D21E", false}, {"Purple", "7B3FA8", false}}}
}

var rgbPattern = regexp.MustCompile(`^[0-9A-Fa-f]{6}$`)

// clean repairs anything odd, for example a settings file that was edited by hand.
func (s Settings) clean() Settings {
	out := Settings{Mine: s.Mine, Hard: s.Hard, Layout: "rows"}
	if s.Layout == "full" {
		out.Layout = "full"
	}
	seen := map[string]bool{}
	for _, f := range s.Filaments {
		f.Name = safeName(f.Name)
		if r := []rune(f.Name); len(r) > 24 {
			f.Name = strings.TrimSpace(string(r[:24]))
		}
		k := strings.ToLower(f.Name)
		if !rgbPattern.MatchString(f.RGB) || seen[k] || len(out.Filaments) >= 40 {
			continue
		}
		seen[k] = true
		f.RGB = strings.ToUpper(f.RGB)
		out.Filaments = append(out.Filaments, f)
	}
	return out
}

func loadSettings(dir string) Settings {
	b, err := os.ReadFile(filepath.Join(dir, "settings.json"))
	var s Settings
	if err != nil || json.Unmarshal(b, &s) != nil {
		return defaultSettings()
	}
	return s.clean()
}

func saveSettings(dir string, s Settings) error {
	b, err := json.MarshalIndent(s, "", " ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, "settings.json.tmp")
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, "settings.json"))
}

// ---- how alike two colours look -------------------------------------------------

type lab [3]float64

func parseRGB(s string) [3]float64 {
	n, _ := strconv.ParseUint(s, 16, 32)
	return [3]float64{float64(n >> 16 & 255), float64(n >> 8 & 255), float64(n & 255)}
}

func toLab(rgb string) lab {
	c := parseRGB(rgb)
	for i := range c {
		c[i] /= 255
		if c[i] > 0.04045 {
			c[i] = math.Pow((c[i]+0.055)/1.055, 2.4)
		} else {
			c[i] /= 12.92
		}
	}
	f := func(t float64) float64 {
		if t > 216.0/24389 {
			return math.Cbrt(t)
		}
		return (24389.0/27*t + 16) / 116
	}
	x := f((0.4124564*c[0] + 0.3575761*c[1] + 0.1804375*c[2]) / 0.95047)
	y := f(0.2126729*c[0] + 0.7151522*c[1] + 0.0721750*c[2])
	z := f((0.0193339*c[0] + 0.1191920*c[1] + 0.9503041*c[2]) / 1.08883)
	return lab{116*y - 16, 500 * (x - y), 200 * (y - z)}
}

// deltaE is the CIEDE2000 colour difference: 0 is equal, about 100 is black against white.
func deltaE(p, q lab) float64 {
	const rad = math.Pi / 180
	c1, c2 := math.Hypot(p[1], p[2]), math.Hypot(q[1], q[2])
	m7 := math.Pow((c1+c2)/2, 7)
	g := 0.5 * (1 - math.Sqrt(m7/(m7+6103515625)))
	a1, a2 := p[1]*(1+g), q[1]*(1+g)
	c1, c2 = math.Hypot(a1, p[2]), math.Hypot(a2, q[2])
	hue := func(b, a float64) float64 {
		if a == 0 && b == 0 {
			return 0
		}
		h := math.Atan2(b, a) / rad
		if h < 0 {
			h += 360
		}
		return h
	}
	h1, h2 := hue(p[2], a1), hue(q[2], a2)
	dh, hm := 0.0, h1+h2
	if c1*c2 != 0 {
		dh = h2 - h1
		if dh > 180 {
			dh -= 360
		} else if dh < -180 {
			dh += 360
		}
		if math.Abs(h1-h2) <= 180 {
			hm /= 2
		} else if hm < 360 {
			hm = (hm + 360) / 2
		} else {
			hm = (hm - 360) / 2
		}
	}
	dL, dC, dH := q[0]-p[0], c2-c1, 2*math.Sqrt(c1*c2)*math.Sin(dh/2*rad)
	lm, cm := (p[0]+q[0])/2, (c1+c2)/2
	t := 1 - 0.17*math.Cos((hm-30)*rad) + 0.24*math.Cos(2*hm*rad) + 0.32*math.Cos((3*hm+6)*rad) - 0.20*math.Cos((4*hm-63)*rad)
	sl := 1 + 0.015*(lm-50)*(lm-50)/math.Sqrt(20+(lm-50)*(lm-50))
	sc, sh := 1+0.045*cm, 1+0.015*cm*t
	cm7 := math.Pow(cm, 7)
	rt := -2 * math.Sqrt(cm7/(cm7+6103515625)) * math.Sin(60*math.Exp(-(hm-275)/25*(hm-275)/25)*rad)
	return math.Sqrt(dL*dL/sl/sl + dC*dC/sc/sc + dH*dH/sh/sh + rt*dC/sc*dH/sh)
}

const sameColor = 14.0 // closer than this, people call it the same colour

// match is the best filament for a LEGO colour.
type match struct {
	To   int     // place in the filament list, -1 if there is none
	Dist float64 // colour difference
}

func (m match) good() bool { return m.To >= 0 && m.Dist <= sameColor }

func matcher(fil []Filament) func(c Color) match {
	labs := make([]lab, len(fil))
	for i, f := range fil {
		labs[i] = toLab(f.RGB)
	}
	return func(c Color) match {
		best := match{-1, 1e9}
		l := toLab(c.RGB)
		for i, f := range fil {
			d := deltaE(l, labs[i])
			if f.Trans != c.Trans {
				d += 25 // see-through and solid never look the same
			}
			if d < best.Dist {
				best = match{i, d}
			}
		}
		return best
	}
}

// filamentColor turns a roll into a colour the plate maker can group by.
func filamentColor(i int, f Filament) Color {
	return Color{ID: -1000 - i, Name: f.Name, RGB: f.RGB, Trans: f.Trans}
}
