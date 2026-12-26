// Conversion d'un PDF en image d'impression : PWG Raster (IPP Everywhere) ou URF (AirPrint).
// Poppler (pdftoppm) dessine les pages, le reste est fait ici. Norme : PWG 5102.4.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"os/exec"
	"strconv"
	"strings"
)

type rasterMode struct {
	Format string // application/pdf, image/pwg-raster ou image/urf ; vide : rien d'utilisable
	DPI    int
	Color  bool // l'imprimante accepte la couleur dans ce format
	Gray   bool
	Back   string // sens du verso : normal, flipped, rotated, manual-tumble
}

// Meilleure résolution : 300, sinon 360 (Epson), sinon la plus petite à partir de 200
func bestDPI(l []int) int {
	best := 0
	for _, d := range l {
		switch {
		case d == 300:
			return 300
		case d < 150 || d > 1200:
		case d == 360, best == 0, best < 200 && d > best, d >= 200 && d < best && best != 360:
			best = d
		}
	}
	return best
}

func chooseMode(a attrs) rasterMode {
	has := func(k, v string) bool {
		for _, x := range a[k] {
			if strings.EqualFold(x, v) {
				return true
			}
		}
		return false
	}
	if has("document-format-supported", "application/pdf") {
		return rasterMode{Format: "application/pdf"}
	}
	if has("document-format-supported", "image/pwg-raster") {
		m := rasterMode{Format: "image/pwg-raster", Color: has("pwg-raster-document-type-supported", "srgb_8"), Gray: has("pwg-raster-document-type-supported", "sgray_8"), Back: "normal"}
		var l []int
		for _, r := range a["pwg-raster-document-resolution-supported"] {
			if d, err := strconv.Atoi(strings.TrimSuffix(r, "dpi")); err == nil {
				l = append(l, d)
			}
		}
		if b := a["pwg-raster-document-sheet-back"]; len(b) > 0 {
			m.Back = b[0]
		}
		if m.DPI = bestDPI(l); m.DPI > 0 && (m.Color || m.Gray) {
			return m
		}
	}
	if has("document-format-supported", "image/urf") {
		m := rasterMode{Format: "image/urf", Back: "normal"}
		var l []int
		for _, k := range a["urf-supported"] {
			switch {
			case k == "SRGB24":
				m.Color = true
			case k == "W8", strings.HasPrefix(k, "W8-"):
				m.Gray = true
			case strings.HasPrefix(k, "RS"):
				for _, d := range strings.Split(k[2:], "-") {
					if n, err := strconv.Atoi(d); err == nil {
						l = append(l, n)
					}
				}
			case k == "DM2":
				m.Back = "flipped"
			case k == "DM3":
				m.Back = "rotated"
			case k == "DM4":
				m.Back = "manual-tumble"
			}
		}
		if m.DPI = bestDPI(l); m.DPI > 0 && (m.Color || m.Gray) {
			return m
		}
	}
	return rasterMode{}
}

// Image en lignes de haut en bas, 1 ou 3 octets par point
type picture struct {
	w, h, n int
	p       []byte
}

func readPNM(r *bufio.Reader) (*picture, error) {
	m := make([]byte, 2)
	if _, err := io.ReadFull(r, m); err != nil {
		return nil, err // io.EOF : plus de page
	}
	n := map[string]int{"P5": 1, "P6": 3}[string(m)]
	if n == 0 {
		return nil, errors.New("page illisible")
	}
	var v [3]int
	for i := range v {
		if _, err := fmt.Fscan(r, &v[i]); err != nil {
			return nil, err
		}
	}
	if _, err := r.ReadByte(); err != nil {
		return nil, err
	}
	if v[0] < 1 || v[1] < 1 || v[0] > 20000 || v[1] > 20000 || v[2] != 255 {
		return nil, errors.New("page trop grande")
	}
	x := &picture{v[0], v[1], n, make([]byte, v[0]*v[1]*n)}
	_, err := io.ReadFull(r, x.p)
	return x, err
}

func (x *picture) quarter() *picture {
	o := &picture{x.h, x.w, x.n, make([]byte, len(x.p))}
	for i := 0; i < x.h; i++ {
		for j := 0; j < x.w; j++ {
			copy(o.p[(j*o.w+o.w-1-i)*x.n:][:x.n], x.p[(i*x.w+j)*x.n:])
		}
	}
	return o
}

// Pose la page au centre d'une feuille A4, réduite si elle dépasse
func (x *picture) onA4(w, h int) *picture {
	if (x.w > x.h) != (w > h) {
		x = x.quarter()
	}
	if x.w == w && x.h == h {
		return x
	}
	o := &picture{w, h, x.n, bytes.Repeat([]byte{255}, w*h*x.n)}
	s := 1.0
	if x.w > w+w/50 || x.h > h+h/50 { // un écart de 2 % ou moins vient des arrondis ou d'un format Letter : on rogne
		s = math.Max(float64(x.w)/float64(w), float64(x.h)/float64(h))
	}
	nw, nh := int(float64(x.w)/s), int(float64(x.h)/s)
	dx, dy := (w-nw)/2, (h-nh)/2
	for i := 0; i < nh; i++ {
		if i+dy < 0 || i+dy >= h {
			continue
		}
		y0 := int(float64(i) * s)
		y1 := min(max(y0+1, int(float64(i+1)*s)), x.h)
		for j := 0; j < nw; j++ {
			if j+dx < 0 || j+dx >= w {
				continue
			}
			x0 := int(float64(j) * s)
			x1 := min(max(x0+1, int(float64(j+1)*s)), x.w)
			for c := 0; c < x.n; c++ {
				t := 0
				for y := y0; y < y1; y++ {
					for z := x0; z < x1; z++ {
						t += int(x.p[(y*x.w+z)*x.n+c])
					}
				}
				o.p[((i+dy)*w+j+dx)*x.n+c] = byte(t / ((y1 - y0) * (x1 - x0)))
			}
		}
	}
	return o
}

func (x *picture) flip(cross, feed bool) {
	if feed {
		l := x.w * x.n
		t := make([]byte, l)
		for i := 0; i < x.h/2; i++ {
			a, b := x.p[i*l:][:l], x.p[(x.h-1-i)*l:][:l]
			copy(t, a)
			copy(a, b)
			copy(b, t)
		}
	}
	if cross {
		for i := 0; i < x.h; i++ {
			r := x.p[i*x.w*x.n:][:x.w*x.n]
			for a, b := 0, x.w-1; a < b; a, b = a+1, b-1 {
				for c := 0; c < x.n; c++ {
					r[a*x.n+c], r[b*x.n+c] = r[b*x.n+c], r[a*x.n+c]
				}
			}
		}
	}
}

// Lignes identiques regroupées, puis suites de points identiques ou différents
func (x *picture) pack(o *bytes.Buffer) {
	l, n := x.w*x.n, x.n
	for y := 0; y < x.h; {
		r, k := x.p[y*l:][:l], 1
		for k < 256 && y+k < x.h && bytes.Equal(r, x.p[(y+k)*l:][:l]) {
			k++
		}
		y += k
		o.WriteByte(byte(k - 1))
		same := func(a, b int) bool { return bytes.Equal(r[a*n:a*n+n], r[b*n:b*n+n]) }
		for i := 0; i < x.w; {
			e := i + 1
			for e < x.w && e-i < 128 && same(e, i) {
				e++
			}
			if e-i > 1 || e == x.w {
				o.WriteByte(byte(e - i - 1))
				o.Write(r[i*n : i*n+n])
				i = e
				continue
			}
			for e < x.w && e-i < 128 && (e+1 >= x.w || !same(e, e+1)) {
				e++
			}
			if e-i == 1 {
				o.WriteByte(0)
			} else {
				o.WriteByte(byte(257 - (e - i)))
			}
			o.Write(r[i*n : e*n])
			i = e
		}
	}
}

func sheetBack(m rasterMode, tumble bool) (cross, feed bool) {
	switch m.Back {
	case "flipped":
		return tumble, !tumble
	case "rotated":
		return !tumble, !tumble
	case "manual-tumble":
		return tumble, tumble
	}
	return false, false
}

func pwgHeader(x *picture, m rasterMode, duplex, cross, feed bool, pages int) []byte {
	h := make([]byte, 1796)
	u := func(at int, v int32) { binary.BigEndian.PutUint32(h[at:], uint32(v)) }
	sign := func(f bool) int32 {
		if f {
			return -1
		}
		return 1
	}
	copy(h, "PwgRaster")
	if duplex {
		u(272, 1)
	}
	u(276, int32(m.DPI))
	u(280, int32(m.DPI))
	u(340, 1)
	u(352, 595)
	u(356, 842)
	u(372, int32(x.w))
	u(376, int32(x.h))
	u(384, 8)
	u(388, int32(8*x.n))
	u(392, int32(x.w*x.n))
	if x.n == 3 {
		u(400, 19) // sRGB
	} else {
		u(400, 18) // gris
	}
	u(420, int32(x.n))
	u(452, int32(pages))
	u(456, sign(cross))
	u(460, sign(feed))
	u(472, int32(x.w))
	u(476, int32(x.h))
	u(480, 0xffffff)
	u(484, 4) // qualité normale
	copy(h[1732:], "iso_a4_210x297mm")
	return h
}

const maxPages = 200

// Rend le document prêt à envoyer à l'imprimante
func toRaster(ctx context.Context, pdf []byte, m rasterMode, mono, duplex bool) ([]byte, error) {
	color := m.Color && !(mono && m.Gray)
	args := []string{"-r", strconv.Itoa(m.DPI), "-l", strconv.Itoa(maxPages + 1)}
	if !color {
		args = append(args, "-gray")
	}
	cmd := exec.CommandContext(ctx, "pdftoppm", append(args, "-")...)
	cmd.Stdin = bytes.NewReader(pdf)
	var bad bytes.Buffer
	cmd.Stderr = &bad
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, errors.New("convertisseur PDF absent du relais")
	}
	fail := func(e error) ([]byte, error) { cmd.Process.Kill(); cmd.Wait(); return nil, e }
	w, h := int(math.Round(210/25.4*float64(m.DPI))), int(math.Round(297/25.4*float64(m.DPI)))
	r := bufio.NewReaderSize(out, 1<<20)
	type sheet struct {
		x           *picture
		cross, feed bool
		data        []byte
	}
	var l []sheet
	total := 0
	for {
		x, err := readPNM(r)
		if err == io.EOF {
			break
		}
		if err != nil {
			return fail(errors.New("PDF impossible à convertir"))
		}
		if len(l) == maxPages {
			return fail(fmt.Errorf("document de plus de %d pages", maxPages))
		}
		x = x.onA4(w, h)
		s := sheet{x: x}
		if duplex && len(l)%2 == 1 {
			s.cross, s.feed = sheetBack(m, false)
			x.flip(s.cross, s.feed)
		}
		var b bytes.Buffer
		x.pack(&b)
		x.p, s.data = nil, b.Bytes()
		if total += len(s.data); total > 400<<20 {
			return fail(errors.New("document trop lourd une fois converti"))
		}
		l = append(l, s)
	}
	if err := cmd.Wait(); err != nil || len(l) == 0 {
		log.Printf("pdftoppm : %v %s", err, bytes.TrimSpace(bad.Bytes()[:min(bad.Len(), 500)]))
		return nil, errors.New("PDF impossible à convertir (abîmé ou protégé)")
	}
	var o bytes.Buffer
	o.Grow(total + len(l)*1800 + 16)
	if m.Format == "image/pwg-raster" {
		o.WriteString("RaS2")
		for _, s := range l {
			o.Write(pwgHeader(s.x, m, duplex, s.cross, s.feed, len(l)))
			o.Write(s.data)
		}
		return o.Bytes(), nil
	}
	o.WriteString("UNIRAST\x00")
	binary.Write(&o, binary.BigEndian, uint32(len(l)))
	for _, s := range l {
		q := make([]byte, 32)
		q[0], q[2], q[3] = byte(8*s.x.n), 1, 4
		if s.x.n == 3 {
			q[1] = 1
		}
		if duplex {
			q[2] = 3 // recto verso, bord long
		}
		binary.BigEndian.PutUint32(q[12:], uint32(s.x.w))
		binary.BigEndian.PutUint32(q[16:], uint32(s.x.h))
		binary.BigEndian.PutUint32(q[20:], uint32(m.DPI))
		o.Write(q)
		o.Write(s.data)
	}
	return o.Bytes(), nil
}
