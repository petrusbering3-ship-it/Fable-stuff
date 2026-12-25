package main

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"math"
)

const (
	pictureScale = 3 // pixels per millimetre
	fine         = 2 // drawn twice as big, then made smaller for smooth edges
)

// picture draws a finished plate from above, the way it will lie in the printer.
func picture(p *PlateInfo) ([]byte, error) {
	const k = pictureScale * fine
	w, h := int(bedX)*k, int(bedY)*k
	z := make([]float32, w*h)
	light := make([]float32, w*h)
	sun := Vec{-0.42, 0.52, 0.74} // from the back left
	for _, it := range p.Items {
		m := &p.Objects[it.id].Model.Mesh
		c, s := [4]float64{1, 0, -1, 0}[it.turn], [4]float64{0, 1, 0, -1}[it.turn]
		pt := make([]Vec, len(m.V))
		for i, v := range m.V {
			pt[i] = Vec{(c*v[0] - s*v[1] + it.x) * k, float64(h) - (s*v[0]+c*v[1]+it.y)*k, v[2]}
		}
		for _, f := range m.F {
			a, b, d := pt[f[0]], pt[f[1]], pt[f[2]]
			det := (b[0]-a[0])*(d[1]-a[1]) - (d[0]-a[0])*(b[1]-a[1])
			if det >= -1e-9 { // image y points down, so faces seen from above are negative
				continue
			}
			// slope of the face gives its direction
			zx := ((b[2]-a[2])*(d[1]-a[1]) - (d[2]-a[2])*(b[1]-a[1])) / det
			zy := ((b[0]-a[0])*(d[2]-a[2]) - (d[0]-a[0])*(b[2]-a[2])) / det
			nx, ny := -zx*k, zy*k
			l := (nx*sun[0] + ny*sun[1] + sun[2]) / math.Sqrt(nx*nx+ny*ny+1)
			shade := float32(0.52 + 0.65*math.Max(0, l))
			y0, y1 := max(0, int(math.Ceil(min(a[1], b[1], d[1])-0.5))), min(h-1, int(math.Floor(max(a[1], b[1], d[1])-0.5)))
			e := [3][2]Vec{{a, b}, {b, d}, {d, a}}
			for y := y0; y <= y1; y++ {
				yy := float64(y) + 0.5
				lo, hi := 1e18, -1e18
				for _, g := range e {
					u, v := g[0], g[1]
					if (u[1] <= yy) != (v[1] <= yy) {
						x := u[0] + (yy-u[1])/(v[1]-u[1])*(v[0]-u[0])
						lo, hi = min(lo, x), max(hi, x)
					}
				}
				for x := max(0, int(math.Ceil(lo-0.5))); x < w && float64(x)+0.5 <= hi; x++ {
					q := float32(a[2] + (float64(x)+0.5-a[0])*zx + (yy-a[1])*zy)
					if i := y*w + x; q > z[i] {
						z[i], light[i] = q, shade
					}
				}
			}
		}
	}

	rgb := parseRGB(p.RGB)
	bright := (0.3*rgb[0] + 0.59*rgb[1] + 0.11*rgb[2]) / 255
	for i := range rgb { // pure black or white would hide the studs
		rgb[i] = 46 + rgb[i]*(238-46)/255
	}
	edge := 26 + 30*(1-bright)
	at := func(x, y int) float32 {
		if x < 0 || y < 0 || x >= w || y >= h {
			return 0
		}
		return z[y*w+x]
	}
	img := image.NewRGBA(image.Rect(0, 0, w/fine, h/fine))
	parallel(h/fine, func(oy int) {
		for ox := 0; ox < w/fine; ox++ {
			var sum [3]float64
			for t := 0; t < fine*fine; t++ {
				x, y := ox*fine+t%fine, oy*fine+t/fine
				q := z[y*w+x]
				var c [3]float64
				if q <= 0 {
					c = [3]float64{196, 164, 104}
					if x%(10*k) < 2 || y%(10*k) < 2 { // a line every centimetre
						c = [3]float64{186, 154, 95}
					}
				} else {
					for i := range c {
						c[i] = rgb[i] * float64(light[y*w+x])
					}
					if q-at(x-2, y-2) > 0.35 {
						for i := range c {
							c[i] += edge
						}
					} else if q-at(x+2, y+2) > 0.35 {
						for i := range c {
							c[i] -= 30
						}
					}
				}
				for d := 2; d <= 20; d += 2 { // shadow of something higher towards the light
					if at(x-d, y-d)-q > float32(d)*0.3 {
						for i := range c {
							c[i] *= 0.74
						}
						break
					}
				}
				for i := range c {
					sum[i] += min(255, max(0, c[i]))
				}
			}
			n := float64(fine * fine)
			img.SetRGBA(ox, oy, color.RGBA{uint8(sum[0] / n), uint8(sum[1] / n), uint8(sum[2] / n), 255})
		}
	})
	var b bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.BestSpeed}
	if err := enc.Encode(&b, img); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}
