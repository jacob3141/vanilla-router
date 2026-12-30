// SPDX-License-Identifier: AGPL-3.0-or-later

package logo

import (
	"bytes"
	"encoding/binary"
	"encoding/xml"
	"image/color"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"testing"
)

// The files in the repo must match the code (otherwise: go run ./internal/logo/mklogo).
func TestFilesUpToDate(t *testing.T) {
	for _, f := range Files() {
		got, err := os.ReadFile(filepath.Join("..", "..", f.Path))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, f.Data()) {
			t.Errorf("%s is out of date: go run ./internal/logo/mklogo", f.Path)
		}
	}
}

func TestSVGWellFormed(t *testing.T) {
	for _, data := range [][]byte{SVG(), SmallSVG()} {
		d := xml.NewDecoder(bytes.NewReader(data))
		for {
			_, err := d.Token()
			if err != nil {
				if err != io.EOF {
					t.Fatal(err)
				}
				break
			}
		}
	}
}

func TestRender(t *testing.T) {
	for _, n := range []int{16, SmallMax, 64, 256} {
		img := Render(n)
		if img.NRGBAAt(0, 0).A != 0 || img.NRGBAAt(n-1, n-1).A != 0 {
			t.Errorf("%d: corners not transparent", n)
		}
		at := func(x, y float64) color.NRGBA {
			q := tr(Pt{x, y}, float64(n))
			return img.NRGBAAt(int(q.X), int(q.Y))
		}
		if c := at(128, 80); c != Scoop {
			t.Errorf("%d: scoop: %v", n, c)
		}
		// The outermost arc of the cone, and the tile next to it
		if c := at(128, 135); c != Cone {
			t.Errorf("%d: cone: %v", n, c)
		}
		if c := at(30, 128); c.A != 0xFF || c.R < TileBottom.R || c.B < TileBottom.B || c.B > TileTop.B {
			t.Errorf("%d: tile: %v", n, c)
		}
	}
	if _, err := png.Decode(bytes.NewReader(PNG(32))); err != nil {
		t.Fatal(err)
	}
}

func TestICO(t *testing.T) {
	b := ICO()
	le := binary.LittleEndian
	if le.Uint16(b[2:]) != 1 || int(le.Uint16(b[4:])) != len(IconSizes) {
		t.Fatal("header")
	}
	for i, n := range IconSizes {
		e := b[6+16*i:]
		size, off := le.Uint32(e[8:]), le.Uint32(e[12:])
		img := b[off : off+size]
		if n == 256 {
			if e[0] != 0 || !bytes.HasPrefix(img, []byte("\x89PNG")) {
				t.Errorf("%d: not a PNG", n)
			}
			continue
		}
		if int(e[0]) != n || le.Uint32(img) != 40 || int(le.Uint32(img[8:])) != 2*n {
			t.Errorf("%d: DIB header", n)
		}
		if want := 40 + 4*n*n + (n+31)/32*4*n; len(img) != want {
			t.Errorf("%d: %d bytes, expected %d", n, len(img), want)
		}
	}
}
