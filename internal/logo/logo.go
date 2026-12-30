// SPDX-License-Identifier: AGPL-3.0-or-later

// Package logo describes the project logo (a scoop of vanilla ice cream whose cone
// is made of Wi-Fi arcs, on a rounded tile) as geometry and generates SVG, PNG and the Windows icon from it. That way
// there is only one source and no third-party graphics tools (D-01). The files under docs/ and the
// web interface's favicon are generated with "go run ./internal/logo/mklogo", a test checks that they
// match the code.
package logo

import (
	"fmt"
	"image/color"
	"math"
	"strings"
)

// The logo's colors.
var (
	TileTop    = color.NRGBA{0xFB, 0xD9, 0x8D, 0xFF} // tile, a gradient from top to bottom
	TileBottom = color.NRGBA{0xEE, 0xB0, 0x4A, 0xFF}
	Scoop      = color.NRGBA{0xFF, 0xFF, 0xFF, 0xFF}
	Cone       = color.NRGBA{0x7A, 0x4C, 0x20, 0xFF}
)

// Colors for interfaces in the logo's style (stick creator).
var (
	Vanilla = color.NRGBA{0xF0, 0xC8, 0x6A, 0xFF} // lines
	Brown   = color.NRGBA{0x8B, 0x5A, 0x2B, 0xFF} // 5.8:1 on white, also good enough for text
	Dark    = color.NRGBA{0x4A, 0x30, 0x18, 0xFF} // Text
	Cream   = color.NRGBA{0xFD, 0xF3, 0xDC, 0xFF} // light areas
)

// Pt is a point in design space.
type Pt struct{ X, Y float64 }

// Seg is a path command: 'M', 'L', 'C' (three points) or 'Z'.
type Seg struct {
	Op  byte
	Pts []Pt
}

// Path is a path made of segments.
type Path []Seg

// Layer is a layer: fill and/or stroke.
type Layer struct {
	Path   Path
	Fill   color.NRGBA // A == 0: no fill
	Fill2  color.NRGBA // A != 0: gradient over the whole canvas, from Fill at the top to Fill2 at the bottom
	Stroke color.NRGBA // A == 0: no stroke
	Width  float64
}

// Size is the edge length of the canvas, and SmallMax the largest icon that gets the simpler drawing.
const (
	Size     = 256
	SmallMax = 24
)

func p(x, y float64) Pt { return Pt{x, y} }

// arc appends a circular arc around c from angle a0 to a1 (radians, 0 is up, clockwise) as curves.
func (pa Path) arc(c Pt, r, a0, a1 float64) Path {
	at := func(a float64) Pt { return p(c.X+r*math.Sin(a), c.Y-r*math.Cos(a)) }
	dir := func(a float64) Pt { return p(math.Cos(a), math.Sin(a)) }
	op := byte('L')
	if len(pa) == 0 {
		op = 'M'
	}
	pa = append(pa, Seg{op, []Pt{at(a0)}})
	n := int(math.Ceil(math.Abs(a1-a0) / (math.Pi / 4)))
	d := (a1 - a0) / float64(n)
	k := 4.0 / 3 * math.Tan(d/4) * r
	for i := range n {
		u, v := a0+float64(i)*d, a0+float64(i+1)*d
		p0, p1, d0, d1 := at(u), at(v), dir(u), dir(v)
		pa = append(pa, Seg{'C', []Pt{p(p0.X+k*d0.X, p0.Y+k*d0.Y), p(p1.X-k*d1.X, p1.Y-k*d1.Y), p1}})
	}
	return pa
}

// tile is a superellipse: a square whose rounding has no visible beginning.
func tile() Path {
	const n = 160
	var out Path
	pow := func(v float64) float64 { return math.Copysign(math.Pow(math.Abs(v), 0.4), v) }
	for i := range n {
		sin, cos := math.Sincos(2 * math.Pi * float64(i) / n)
		op := byte('L')
		if i == 0 {
			op = 'M'
		}
		out = append(out, Seg{op, []Pt{p(Size/2*(1+pow(cos)), Size/2*(1+pow(sin)))}})
	}
	return append(out, Seg{'Z', nil})
}

// The tip of the cone is the center of all arcs, as in the Wi-Fi symbol. Radii are for a canvas of 256.
var tip = p(128, 214.6)

const (
	coneAngle = 34 * math.Pi / 180
	scoopY    = 100.3
	scoopR    = 60.2
	scoopCut  = 107.1 // the scoop ends in an arc around the tip as well
)

// rounded draws an area with rounded corners: made smaller by r and outlined with the width 2r.
func rounded(pa Path, c color.NRGBA, r float64) Layer {
	return Layer{Path: append(pa, Seg{'Z', nil}), Fill: c, Stroke: c, Width: 2 * r}
}

// band is one arc of the cone between the radii r0 and r1.
func band(r0, r1, round float64) Layer {
	r0, r1 = r0+round, r1-round
	in := func(r float64) float64 { return math.Max(0, coneAngle-math.Asin(math.Min(1, round/r))) }
	return rounded(Path(nil).arc(tip, r1, -in(r1), in(r1)).arc(tip, r0, in(r0), -in(r0)), Cone, round)
}

func scoop(round float64) Layer {
	r, cut, d := scoopR-round, scoopCut+round, tip.Y-scoopY
	// Where the circle of the scoop meets the arc around the tip
	y := (cut*cut - r*r + d*d) / (2 * d)
	x := math.Sqrt(cut*cut - y*y)
	c := p(tip.X, scoopY)
	end := math.Atan2(x, -(d - y)) // seen from the center of the scoop
	a := math.Atan2(x, y)          // seen from the tip
	return rounded(Path(nil).arc(c, r, -end, end).arc(tip, cut, a, -a), Scoop, round)
}

// Layers returns the logo: a tile, on it the scoop and below it the cone of arcs. The small drawing has
// one arc fewer, so that it stays clear at the size of a tab icon.
func Layers(small bool) []Layer {
	out := []Layer{{Path: tile(), Fill: TileTop, Fill2: TileBottom}, scoop(4.8)}
	if small {
		return append(out, band(60.2, 98.7, 6), band(7.2, 49.3, 6))
	}
	return append(out, band(74.6, 98.7, 4.8), band(42.1, 66.2, 4.8), band(7.2, 33.7, 4.8))
}

// tr places a point of the canvas in an image of px pixels.
func tr(q Pt, px float64) Pt { return p(q.X*px/Size, q.Y*px/Size) }

func hexColor(c color.NRGBA) string { return fmt.Sprintf("#%02x%02x%02x", c.R, c.G, c.B) }

func (pa Path) svg() string {
	var b strings.Builder
	num := func(v float64) string {
		s := fmt.Sprintf("%.2f", v)
		s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
		if s == "-0" {
			s = "0"
		}
		return s
	}
	for i, s := range pa {
		if i > 0 {
			b.WriteByte(' ')
		}
		b.WriteByte(s.Op)
		for _, q := range s.Pts {
			b.WriteString(" " + num(q.X) + " " + num(q.Y))
		}
	}
	return b.String()
}

// SVG returns the logo as SVG (256 × 256, transparent corners).
func SVG() []byte { return svg(false) }

// SmallSVG is the simpler drawing for tab icons.
func SmallSVG() []byte { return svg(true) }

func svg(small bool) []byte {
	var b strings.Builder
	b.WriteString(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 256 256" stroke-linejoin="round">` + "\n")
	b.WriteString("<!-- vanilla-router, SPDX-License-Identifier: AGPL-3.0-or-later, generated by internal/logo -->\n")
	for i, l := range Layers(small) {
		fill := hexColor(l.Fill)
		if l.Fill2.A != 0 {
			fmt.Fprintf(&b, `<linearGradient id="g%d" gradientUnits="userSpaceOnUse" x1="0" y1="0" x2="0" y2="%d"><stop stop-color="%s"/><stop offset="1" stop-color="%s"/></linearGradient>`+"\n",
				i, Size, fill, hexColor(l.Fill2))
			fill = fmt.Sprintf("url(#g%d)", i)
		}
		attr := `fill="` + fill + `"`
		if l.Stroke.A != 0 {
			attr += fmt.Sprintf(` stroke="%s" stroke-width="%g"`, hexColor(l.Stroke), l.Width)
		}
		fmt.Fprintf(&b, `<path d="%s" %s/>`+"\n", l.Path.svg(), attr)
	}
	b.WriteString("</svg>\n")
	return []byte(b.String())
}
