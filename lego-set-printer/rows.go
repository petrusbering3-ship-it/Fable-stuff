package main

import "sort"

// packRows lays the bricks out in neat, straight rows: big bricks at the front, equal
// bricks next to each other. It needs a few more plates than packPlates.
func packRows(items []packItem) [][]placed {
	type kind struct {
		packItem
		s *shape
	}
	var list []kind
	for _, it := range items {
		// lay the long side along the row
		var s *shape
		for _, c := range it.shapes {
			if s == nil || c.h < s.h {
				s = c
			}
		}
		list = append(list, kind{it, s})
	}
	sort.SliceStable(list, func(i, j int) bool {
		a, b := list[i].s, list[j].s
		if a.h != b.h {
			return a.h > b.h
		}
		return a.w > b.w
	})

	type spot struct {
		id int
		s  *shape
	}
	type row struct {
		w, h  int
		spots []spot
	}
	var rows []*row
	var cur *row
	for _, k := range list {
		for n := 0; n < k.n; n++ {
			if cur == nil || cur.w+gapCells+k.s.w > gridW {
				cur = &row{w: -gapCells, h: k.s.h}
				rows = append(rows, cur)
			}
			cur.w += gapCells + k.s.w
			cur.spots = append(cur.spots, spot{k.id, k.s})
		}
	}

	type sheet struct {
		h    int
		rows []*row
	}
	var sheets []*sheet
	for _, r := range rows {
		var to *sheet
		for _, s := range sheets { // low rows may fill the space left on an earlier plate
			if s.h+gapCells+r.h <= gridH {
				to = s
				break
			}
		}
		if to == nil {
			to = &sheet{h: -gapCells}
			sheets = append(sheets, to)
		}
		to.h += gapCells + r.h
		to.rows = append(to.rows, r)
	}

	// spread shares free cells over n gaps, but never makes a gap look like a hole
	spread := func(free, n, limit int) func(i int) int {
		if n <= 0 || free > n*limit {
			return func(int) int { return 0 }
		}
		return func(i int) int { return free * i / n }
	}
	var out [][]placed
	for _, s := range sheets {
		wide := 0
		for _, r := range s.rows {
			wide = max(wide, r.w)
		}
		if wide > gridW*3/4 {
			wide = gridW
		}
		up := spread(gridH-s.h, len(s.rows)-1, 16)
		tall := s.h + up(len(s.rows)-1)
		left, y := (gridW-wide)/2, (gridH-tall)/2
		var p []placed
		for ri, r := range s.rows {
			along := spread(wide-r.w, len(r.spots)-1, 24)
			x := left
			for i, sp := range r.spots {
				px, py := x+along(i), y+up(ri)+(r.h-sp.s.h)/2
				p = append(p, placed{sp.id, sp.s.turn, edgeFree + float64(px)*cellMM + sp.s.dx, edgeFree + float64(py)*cellMM + sp.s.dy})
				x += sp.s.w + gapCells
			}
			y += r.h + gapCells
		}
		out = append(out, p)
	}
	return out
}
