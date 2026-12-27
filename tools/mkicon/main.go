// Command mkicon renders the Locksalot logo (Sir Locksalot, a cockatiel in a knight's helm, on a
// rounded blue square) and writes assets/locksalot.ico, assets/locksalot-<size>.png and
// assets/locksalot.svg.
//
// Run it from the repository root:
//
//	cd tools/mkicon && go run . -root ../..
package main

import (
	"bytes"
	"encoding/binary"
	"flag"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"log"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	background = "#17508a"
	bgRadius   = 48
	size       = 256
	smallMax   = 40 // largest icon that uses the simplified drawing
)

type pt struct{ x, y float64 }

// layer is a shape ready to be sampled.
type layer struct {
	polys    [][]pt
	radius   float64 // half of the stroke width, 0 for a filled shape
	r, g, b  float64
	opacity  float64
	min, max pt // box around the shape: most samples are outside it
}

// outlines turns a path into polylines: one for each M, with curves split into short segments.
func outlines(d string) [][]pt {
	var polys [][]pt
	var cur []pt
	args := func(s string) []pt {
		f := strings.Fields(strings.ReplaceAll(s, ",", " "))
		pts := make([]pt, len(f)/2)
		for i := range pts {
			x, errX := strconv.ParseFloat(f[2*i], 64)
			y, errY := strconv.ParseFloat(f[2*i+1], 64)
			if errX != nil || errY != nil {
				log.Fatalf("bad number in path %q", d)
			}
			pts[i] = pt{x, y}
		}
		return pts
	}
	for len(d) > 0 {
		cmd := d[0]
		end := strings.IndexAny(d[1:], "MLCZ") + 1
		if end == 0 {
			end = len(d)
		}
		p := args(d[1:end])
		d = d[end:]
		switch cmd {
		case 'M':
			if cur != nil {
				polys = append(polys, cur)
			}
			cur = p
		case 'L':
			cur = append(cur, p...)
		case 'C':
			a := cur[len(cur)-1]
			for i := 1; i <= 24; i++ {
				t := float64(i) / 24
				u := 1 - t
				k0, k1, k2, k3 := u*u*u, 3*u*u*t, 3*u*t*t, t*t*t
				cur = append(cur, pt{k0*a.x + k1*p[0].x + k2*p[1].x + k3*p[2].x, k0*a.y + k1*p[0].y + k2*p[1].y + k3*p[2].y})
			}
		case 'Z':
			cur = append(cur, cur[0])
		default:
			log.Fatalf("unsupported path command %q", cmd)
		}
	}
	return append(polys, cur)
}

func layers(shapes []shape) []layer {
	out := make([]layer, len(shapes))
	for i, s := range shapes {
		var r, g, b uint8
		if _, err := fmt.Sscanf(s.color, "#%02x%02x%02x", &r, &g, &b); err != nil {
			log.Fatalf("bad colour %q", s.color)
		}
		l := layer{polys: outlines(s.d), radius: s.width / 2, r: float64(r), g: float64(g), b: float64(b), opacity: s.opacity}
		l.min, l.max = pt{math.Inf(1), math.Inf(1)}, pt{math.Inf(-1), math.Inf(-1)}
		for _, poly := range l.polys {
			for _, p := range poly {
				l.min = pt{min(l.min.x, p.x-l.radius), min(l.min.y, p.y-l.radius)}
				l.max = pt{max(l.max.x, p.x+l.radius), max(l.max.y, p.y+l.radius)}
			}
		}
		out[i] = l
	}
	return out
}

// covers reports whether p is inside the shape (even-odd rule), or within its stroke.
func (l *layer) covers(p pt) bool {
	if p.x < l.min.x || p.y < l.min.y || p.x > l.max.x || p.y > l.max.y {
		return false
	}
	in := false
	for _, poly := range l.polys {
		for i := 1; i < len(poly); i++ {
			a, b := poly[i-1], poly[i]
			if l.radius > 0 {
				if segmentDistance(p, a, b) <= l.radius {
					return true
				}
			} else if (a.y > p.y) != (b.y > p.y) && p.x < (b.x-a.x)*(p.y-a.y)/(b.y-a.y)+a.x {
				in = !in
			}
		}
	}
	return in
}

func segmentDistance(p, a, b pt) float64 {
	dx, dy := b.x-a.x, b.y-a.y
	t := 0.0
	if n := dx*dx + dy*dy; n > 0 {
		t = math.Max(0, math.Min(1, ((p.x-a.x)*dx+(p.y-a.y)*dy)/n))
	}
	return math.Hypot(p.x-a.x-t*dx, p.y-a.y-t*dy)
}

func inBackground(p pt) bool {
	if p.x < 0 || p.y < 0 || p.x >= size || p.y >= size {
		return false
	}
	cx := math.Max(bgRadius, math.Min(size-bgRadius, p.x))
	cy := math.Max(bgRadius, math.Min(size-bgRadius, p.y))
	return math.Hypot(p.x-cx, p.y-cy) <= bgRadius
}

// render draws the logo at n x n pixels, averaging ss x ss samples per pixel.
func render(n int) *image.NRGBA {
	const ss = 8
	shapes := knight
	if n <= smallMax {
		shapes = knightSmall
	}
	all := append(layers([]shape{{"M0 0L256 0L256 256L0 256Z", background, 0, 1}}), layers(shapes)...)
	img := image.NewNRGBA(image.Rect(0, 0, n, n))
	step := float64(size) / float64(n*ss)
	for y := range n {
		for x := range n {
			var r, g, b, a float64
			for sy := range ss {
				for sx := range ss {
					p := pt{(float64(x*ss+sx) + 0.5) * step, (float64(y*ss+sy) + 0.5) * step}
					if !inBackground(p) {
						continue
					}
					var cr, cg, cb float64
					for i := range all {
						if l := &all[i]; l.covers(p) {
							cr, cg, cb = cr+(l.r-cr)*l.opacity, cg+(l.g-cg)*l.opacity, cb+(l.b-cb)*l.opacity
						}
					}
					r, g, b, a = r+cr, g+cg, b+cb, a+1
				}
			}
			if a > 0 {
				img.SetNRGBA(x, y, color.NRGBA{uint8(math.Round(r / a)), uint8(math.Round(g / a)), uint8(math.Round(b / a)), uint8(math.Round(a / (ss * ss) * 255))})
			}
		}
	}
	return img
}

// dib encodes an icon entry as a 32-bit BMP (BITMAPINFOHEADER, XOR image, empty AND mask),
// the most compatible format for the small sizes.
func dib(img *image.NRGBA) []byte {
	n := img.Bounds().Dx()
	var buf bytes.Buffer
	maskRow := (n + 31) / 32 * 4
	hdr := struct {
		Size                   uint32
		Width, Height          int32
		Planes, BitCount       uint16
		Compression, SizeImage uint32
		XPels, YPels           int32
		ClrUsed, ClrImportant  uint32
	}{40, int32(n), int32(2 * n), 1, 32, 0, uint32(n*n*4 + maskRow*n), 0, 0, 0, 0}
	binary.Write(&buf, binary.LittleEndian, hdr)
	for y := n - 1; y >= 0; y-- {
		for x := range n {
			c := img.NRGBAAt(x, y)
			buf.Write([]byte{c.B, c.G, c.R, c.A})
		}
	}
	buf.Write(make([]byte, maskRow*n))
	return buf.Bytes()
}

func pngBytes(img image.Image) []byte {
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		log.Fatal(err)
	}
	return buf.Bytes()
}

func writeICO(path string, sizes []int, imgs map[int]*image.NRGBA) error {
	var dir, data bytes.Buffer
	binary.Write(&dir, binary.LittleEndian, [3]uint16{0, 1, uint16(len(sizes))})
	offset := 6 + 16*len(sizes)
	for _, n := range sizes {
		var b []byte
		if n >= 256 {
			b = pngBytes(imgs[n])
		} else {
			b = dib(imgs[n])
		}
		dim := uint8(n)
		if n >= 256 {
			dim = 0
		}
		dir.Write([]byte{dim, dim, 0, 0})
		binary.Write(&dir, binary.LittleEndian, [2]uint16{1, 32})
		binary.Write(&dir, binary.LittleEndian, [2]uint32{uint32(len(b)), uint32(offset)})
		offset += len(b)
		data.Write(b)
	}
	return os.WriteFile(path, append(dir.Bytes(), data.Bytes()...), 0o644)
}

// svg returns the logo as SVG.
func svg() string {
	var b strings.Builder
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %d %d"><!-- Copyright (c) 2026 Kei333x. All rights reserved, see BRAND.md. --><clipPath id="tile"><rect width="%d" height="%d" rx="%d"/></clipPath><g clip-path="url(#tile)"><path fill="%s" d="M0 0H%dV%dH0Z"/>`,
		size, size, size, size, bgRadius, background, size, size)
	for _, s := range knight {
		if s.width > 0 {
			fmt.Fprintf(&b, `<path fill="none" stroke="%s" stroke-width="%g" stroke-linecap="round" stroke-opacity="%g" d="%s"/>`, s.color, s.width, s.opacity, s.d)
		} else {
			fmt.Fprintf(&b, `<path fill="%s" fill-opacity="%g" d="%s"/>`, s.color, s.opacity, s.d)
		}
	}
	return strings.ReplaceAll(b.String(), ` fill-opacity="1"`, "") + "</g></svg>\n"
}

func main() {
	root := flag.String("root", "../..", "repository root")
	flag.Parse()
	assets := filepath.Join(*root, "assets")
	if err := os.MkdirAll(assets, 0o755); err != nil {
		log.Fatal(err)
	}
	sizes := []int{16, 20, 24, 32, 40, 48, 64, 256}
	imgs := map[int]*image.NRGBA{}
	for _, n := range sizes {
		imgs[n] = render(n)
		if err := os.WriteFile(filepath.Join(assets, fmt.Sprintf("locksalot-%d.png", n)), pngBytes(imgs[n]), 0o644); err != nil {
			log.Fatal(err)
		}
	}
	if err := writeICO(filepath.Join(assets, "locksalot.ico"), sizes, imgs); err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(assets, "locksalot.svg"), []byte(svg()), 0o644); err != nil {
		log.Fatal(err)
	}
}
