package main

import (
	"archive/zip"
	"bufio"
	"compress/flate"
	"encoding/xml"
	"io"
	"os"
	"strconv"
	"strings"
)

type plateObject struct {
	Name  string
	Model *Model
}

func xmlText(s string) string {
	var b strings.Builder
	xml.EscapeText(&b, []byte(s))
	return b.String()
}

// write3MF saves one build plate. Each different brick is stored once and placed many
// times, which keeps the files small.
func write3MF(path, title string, objs []plateObject, items []placed) error {
	tmp := path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	err = func() error {
		defer f.Close()
		z := zip.NewWriter(f)
		z.RegisterCompressor(zip.Deflate, func(w io.Writer) (io.WriteCloser, error) { return flate.NewWriter(w, flate.BestSpeed) })
		add := func(name, text string) error {
			w, err := z.Create(name)
			if err == nil {
				_, err = io.WriteString(w, text)
			}
			return err
		}
		if err := add("[Content_Types].xml", `<?xml version="1.0" encoding="UTF-8"?>
<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">
 <Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/>
 <Default Extension="config" ContentType="application/xml"/>
 <Default Extension="model" ContentType="application/vnd.ms-package.3dmanufacturing-3dmodel+xml"/>
</Types>
`); err != nil {
			return err
		}
		if err := add("_rels/.rels", `<?xml version="1.0" encoding="UTF-8"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
 <Relationship Target="/3D/3dmodel.model" Id="rel-1" Type="http://schemas.microsoft.com/3dmanufacturing/2013/01/3dmodel"/>
</Relationships>
`); err != nil {
			return err
		}
		// Bambu Studio reads this file and switches on supports only for the bricks that need
		// them, so normal bricks stay clean underneath. Other programs ignore it.
		var cfg strings.Builder
		cfg.WriteString("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<config>\n")
		for i, o := range objs {
			cfg.WriteString(`  <object id="` + strconv.Itoa(i+1) + "\">\n" +
				`    <metadata key="name" value="` + xmlText(o.Name) + "\"/>\n" +
				"    <metadata key=\"extruder\" value=\"1\"/>\n")
			if o.Model.NeedsSupport() {
				cfg.WriteString("    <metadata key=\"enable_support\" value=\"1\"/>\n    <metadata key=\"support_type\" value=\"tree(auto)\"/>\n")
			}
			cfg.WriteString("  </object>\n")
		}
		cfg.WriteString("</config>\n")
		if err := add("Metadata/model_settings.config", cfg.String()); err != nil {
			return err
		}
		zw, err := z.Create("3D/3dmodel.model")
		if err != nil {
			return err
		}
		w := bufio.NewWriterSize(zw, 1<<18)
		w.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<model unit="millimeter" xml:lang="en-US" xmlns="http://schemas.microsoft.com/3dmanufacturing/core/2015/02">
 <metadata name="Title">` + xmlText(title) + `</metadata>
 <metadata name="Application">LEGO Set Printer</metadata>
 <resources>
`)
		num := func(v float64, prec int) {
			var b [32]byte
			s := strconv.AppendFloat(b[:0], v, 'f', prec, 64)
			for len(s) > 1 && s[len(s)-1] == '0' {
				s = s[:len(s)-1]
			}
			if s[len(s)-1] == '.' {
				s = s[:len(s)-1]
			}
			if string(s) == "-0" {
				s = s[1:]
			}
			w.Write(s)
		}
		for i, o := range objs {
			w.WriteString(`  <object id="` + strconv.Itoa(i+1) + `" type="model" name="` + xmlText(o.Name) + "\">\n   <mesh>\n    <vertices>\n")
			for _, v := range o.Model.Mesh.V {
				w.WriteString(`<vertex x="`)
				num(v[0], 5)
				w.WriteString(`" y="`)
				num(v[1], 5)
				w.WriteString(`" z="`)
				num(v[2], 5)
				w.WriteString("\"/>\n")
			}
			w.WriteString("    </vertices>\n    <triangles>\n")
			for _, t := range o.Model.Mesh.F {
				w.WriteString(`<triangle v1="` + strconv.Itoa(int(t[0])) + `" v2="` + strconv.Itoa(int(t[1])) + `" v3="` + strconv.Itoa(int(t[2])) + "\"/>\n")
			}
			w.WriteString("    </triangles>\n   </mesh>\n  </object>\n")
		}
		w.WriteString(" </resources>\n <build>\n")
		// 3MF matrices are written row by row for row vectors: quarter turns around Z
		turns := [4]string{"1 0 0 0 1 0 0 0 1 ", "0 1 0 -1 0 0 0 0 1 ", "-1 0 0 0 -1 0 0 0 1 ", "0 -1 0 1 0 0 0 0 1 "}
		for _, p := range items {
			w.WriteString(`  <item objectid="` + strconv.Itoa(p.id+1) + `" transform="` + turns[p.turn])
			num(p.x, 4)
			w.WriteString(" ")
			num(p.y, 4)
			w.WriteString(" 0\"/>\n")
		}
		w.WriteString(" </build>\n</model>\n")
		if err := w.Flush(); err != nil {
			return err
		}
		return z.Close()
	}()
	if err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}
