package main

import (
	"bytes"
	"embed"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"image/png"
	"math"
	"regexp"
	"sync"
)

// Bildarbeit für den Poster-Designer: Sticker (4K, HDR, Dolby Vision, Atmos …), Texte, Verlauf, Rahmen.
// Die Schriftzüge der Sticker liegen als weiße PNGs in stickers/, Flächen und Verläufe zeichnet der Code in Postergröße.

//go:embed stickers/*.png stickers/fonts/*
var stickFS embed.FS

const (
	stickVersion = 1        // hochzählen, wenn sich das Aussehen ändert: alle Poster werden dann neu gezeichnet
	maxPixels    = 60 << 20 // Schutz vor riesigen Bildern
)

type glyph struct {
	w, h int
	a    []uint8
}

var (
	glyphMu  sync.Mutex
	glyphMem = map[string]*glyph{}
)

// loadGlyph liest einen Schriftzug und schneidet den leeren Rand ab.
func loadGlyph(id string) *glyph {
	glyphMu.Lock()
	defer glyphMu.Unlock()
	if g, ok := glyphMem[id]; ok {
		return g
	}
	var g *glyph
	if b, err := stickFS.ReadFile("stickers/" + id + ".png"); err == nil {
		if im, err := png.Decode(bytes.NewReader(b)); err == nil {
			r := im.Bounds()
			box := image.Rectangle{}
			for y := r.Min.Y; y < r.Max.Y; y++ {
				for x := r.Min.X; x < r.Max.X; x++ {
					if _, _, _, a := im.At(x, y).RGBA(); a > 0x0800 {
						box = box.Union(image.Rect(x, y, x+1, y+1))
					}
				}
			}
			if !box.Empty() {
				g = &glyph{box.Dx(), box.Dy(), make([]uint8, box.Dx()*box.Dy())}
				for y := 0; y < g.h; y++ {
					for x := 0; x < g.w; x++ {
						_, _, _, a := im.At(box.Min.X+x, box.Min.Y+y).RGBA()
						g.a[y*g.w+x] = uint8(a >> 8)
					}
				}
			}
		}
	}
	glyphMem[id] = g
	return g
}

// spans liefert je Zielpixel die Quellpixel mit Gewicht (Flächenmittel).
func spans(src, dst int) [][]struct {
	i int
	w float64
} {
	out := make([][]struct {
		i int
		w float64
	}, dst)
	f := float64(src) / float64(dst)
	for d := range out {
		lo, hi := float64(d)*f, float64(d+1)*f
		for i := int(lo); i < src && float64(i) < hi; i++ {
			if w := math.Min(hi, float64(i+1)) - math.Max(lo, float64(i)); w > 1e-9 {
				out[d] = append(out[d], struct {
					i int
					w float64
				}{i, w / f})
			}
		}
	}
	return out
}

func (g *glyph) scale(w, h int) *glyph {
	tmp := make([]float64, w*g.h)
	for d, sp := range spans(g.w, w) {
		for y := 0; y < g.h; y++ {
			for _, s := range sp {
				tmp[y*w+d] += float64(g.a[y*g.w+s.i]) * s.w
			}
		}
	}
	o := &glyph{w, h, make([]uint8, w*h)}
	for d, sp := range spans(g.h, h) {
		for x := 0; x < w; x++ {
			v := 0.0
			for _, s := range sp {
				v += tmp[s.i*w+x] * s.w
			}
			o.a[d*w+x] = uint8(math.Min(255, v+.5))
		}
	}
	return o
}

// shrink verkleinert ein Bild auf die Breite w (Flächenmittel); kleinere Bilder bleiben unverändert.
func shrink(im *image.RGBA, w int) *image.RGBA {
	sw, sh := im.Rect.Dx(), im.Rect.Dy()
	if sw <= w {
		return im
	}
	h := max(1, (sh*w+sw/2)/sw)
	tmp := make([]float64, w*sh*3)
	for d, sp := range spans(sw, w) {
		for y := 0; y < sh; y++ {
			for _, s := range sp {
				p := im.Pix[y*im.Stride+s.i*4:]
				for c := 0; c < 3; c++ {
					tmp[(y*w+d)*3+c] += float64(p[c]) * s.w
				}
			}
		}
	}
	out := image.NewRGBA(image.Rect(0, 0, w, h))
	for d, sp := range spans(sh, h) {
		for x := 0; x < w; x++ {
			var v [3]float64
			for _, s := range sp {
				for c := range v {
					v[c] += tmp[(s.i*w+x)*3+c] * s.w
				}
			}
			p := out.Pix[d*out.Stride+x*4:]
			for c := range v {
				p[c] = uint8(math.Min(255, v[c]+.5))
			}
			p[3] = 255
		}
	}
	return out
}

func decodePoster(b []byte) (*image.RGBA, string, error) {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(b))
	if err != nil {
		return nil, "", errors.New("Bild nicht lesbar (nur JPG und PNG)")
	}
	if cfg.Width < 100 || cfg.Height < 100 || cfg.Width*cfg.Height > maxPixels {
		return nil, "", fmt.Errorf("Bildgröße %d×%d wird nicht unterstützt", cfg.Width, cfg.Height)
	}
	im, _, err := image.Decode(bytes.NewReader(b))
	if err != nil {
		return nil, "", errors.New("Bild beschädigt")
	}
	out := image.NewRGBA(image.Rect(0, 0, cfg.Width, cfg.Height))
	draw.Draw(out, out.Rect, image.NewUniform(color.Black), image.Point{}, draw.Src)
	draw.Draw(out, out.Rect, im, im.Bounds().Min, draw.Over)
	return out, format, nil
}

// ---------- Zeichnen ----------

type rgb [3]float64

func mix(a, b rgb, t float64) rgb {
	return rgb{a[0] + (b[0]-a[0])*t, a[1] + (b[1]-a[1])*t, a[2] + (b[2]-a[2])*t}
}

func blend(im *image.RGBA, x, y int, c rgb, a float64) {
	if a <= 0 || !(image.Point{X: x, Y: y}).In(im.Rect) {
		return
	}
	p := im.Pix[im.PixOffset(x, y):]
	for i := range c {
		p[i] = uint8(float64(p[i])*(1-a) + c[i]*a + .5)
	}
}

// sdf: Abstand zum Rand eines abgerundeten Rechtecks, innen negativ.
func sdf(px, py, x, y, w, h, r float64) float64 {
	dx, dy := math.Abs(px-x-w/2)-w/2+r, math.Abs(py-y-h/2)-h/2+r
	return math.Hypot(math.Max(dx, 0), math.Max(dy, 0)) + math.Min(math.Max(dx, dy), 0) - r
}

func clamp01(v float64) float64 { return math.Max(0, math.Min(1, v)) }

// blurred liefert eine weichgezeichnete Kopie des Ausschnitts (drei Durchgänge Mittelwert).
func blurred(im *image.RGBA, r image.Rectangle, rad int) *image.RGBA {
	r = r.Intersect(im.Rect)
	a := image.NewRGBA(r)
	draw.Draw(a, r, im, r.Min, draw.Src)
	w, h := r.Dx(), r.Dy()
	pass := func(n, lines, step, line int) {
		buf := make([]int, n)
		for l := 0; l < lines; l++ {
			for c := 0; c < 3; c++ {
				o := l*line + c
				sum := 0
				for i := range buf {
					buf[i] = int(a.Pix[o+i*step])
				}
				at := func(i int) int { return buf[max(0, min(n-1, i))] }
				for i := -rad; i <= rad; i++ {
					sum += at(i)
				}
				for i := 0; i < n; i++ {
					a.Pix[o+i*step] = uint8(sum / (2*rad + 1))
					sum += at(i+rad+1) - at(i-rad)
				}
			}
		}
	}
	for i := 0; i < 3 && w > 0 && h > 0; i++ {
		pass(w, h, 4, a.Stride)
		pass(h, w, a.Stride, 4)
	}
	return a
}

func drawGlyph(im *image.RGBA, g *glyph, x, y int, top, bot rgb, alpha float64) {
	for j := 0; j < g.h; j++ {
		c := mix(top, bot, float64(j)/float64(max(1, g.h-1)))
		for i := 0; i < g.w; i++ {
			if a := g.a[j*g.w+i]; a > 0 {
				blend(im, x+i, y+j, c, alpha*float64(a)/255)
			}
		}
	}
}

type paint struct{ a, b, ink rgb }

// Farben je Sticker: Verlauf links oben -> rechts unten, dazu die Schriftfarbe.
var paints = map[string]paint{
	"4k":     {rgb{255, 214, 112}, rgb{226, 150, 34}, rgb{38, 24, 4}},
	"1080p":  {rgb{226, 232, 240}, rgb{160, 172, 190}, rgb{22, 27, 36}},
	"720p":   {rgb{206, 210, 216}, rgb{146, 152, 162}, rgb{26, 29, 34}},
	"hdr":    {rgb{255, 122, 69}, rgb{190, 48, 170}, rgb{255, 255, 255}},
	"hdr10p": {rgb{255, 122, 69}, rgb{190, 48, 170}, rgb{255, 255, 255}},
	"dv":     {rgb{34, 36, 44}, rgb{8, 9, 13}, rgb{255, 255, 255}},
	"atmos":  {rgb{44, 122, 240}, rgb{24, 58, 168}, rgb{255, 255, 255}},
	"dtsx":   {rgb{44, 122, 240}, rgb{24, 58, 168}, rgb{255, 255, 255}},
}

// Höhe des Schriftzugs im Verhältnis zur Stickerhöhe; zweizeilige brauchen mehr Platz.
var glyphH = map[string]float64{"4k": .66, "dv": .60, "atmos": .60, "hdr": .43, "hdr10p": .40, "dtsx": .40, "1080p": .47, "720p": .47}

// drawStickers legt die Sticker einer Ebene aus und zeichnet sie. Rückgabe: belegter Bereich.
func drawStickers(im *image.RGBA, ids []string, l pLayer) image.Rectangle {
	W, H := float64(im.Rect.Dx()), float64(im.Rect.Dy())
	plain := l.Style == "schlicht"
	type box struct {
		id                string
		g                 *glyph
		w, gw, gh, dx, dy float64
	}
	var row []box
	for _, id := range ids {
		if g := loadGlyph(id); g != nil {
			row = append(row, box{id: id, g: g})
		}
	}
	if len(row) == 0 {
		return image.Rectangle{}
	}
	col := l.Dir == "col"
	h, gap := W*l.Size, .16
	if plain && !col {
		gap = .62
	}
	var tw, th float64
	layout := func() {
		tw, th = 0, 0
		for i := range row {
			b := &row[i]
			b.gh = h * glyphH[b.id]
			if plain {
				b.gh *= 1.1
			}
			b.gw = b.gh * float64(b.g.w) / float64(b.g.h)
			b.w = b.gw
			if !plain {
				b.w += h * .56
			}
			if col {
				b.dy = float64(i) * h * (1 + gap)
				tw, th = math.Max(tw, b.w), b.dy+h
			} else {
				if i > 0 {
					tw += gap * h
				}
				b.dx = tw
				tw, th = tw+b.w, h
			}
		}
	}
	layout()
	if f := math.Min(W*.94/tw, H*.94/th); f < 1 { // zu groß: alles gleichmäßig kleiner
		h *= f
		layout()
	}
	x, y := l.origin(W, H, tw, th)
	rad := h * .26
	for i, b := range row {
		bw := b.w
		if col && !plain { // untereinander: alle gleich breit
			bw = tw
		} else if col {
			b.dx = map[string]float64{"m": (tw - b.w) / 2, "r": tw - b.w}[l.Align]
		}
		bx, by := math.Round(x+b.dx), math.Round(y+b.dy)
		if !plain {
			drawPill(im, b.id, bx, by, bw, h, rad, l.Style)
		} else if i > 0 && !col { // feiner Trennstrich
			lw := math.Max(1, W*.002)
			lx := bx - gap*h/2
			for yy := int(by + h*.24); yy < int(by+h*.76); yy++ {
				for xx := int(lx); float64(xx) < lx+lw; xx++ {
					blend(im, xx, yy, rgb{255, 255, 255}, .45)
				}
			}
		}
		g := b.g.scale(max(1, int(b.gw+.5)), max(1, int(b.gh+.5)))
		gx, gy := int(bx+(bw-b.gw)/2+.5), int(by+(h-b.gh)/2+.5)
		ink, ink2 := rgb{255, 255, 255}, rgb{255, 255, 255}
		if l.Style == "farbe" {
			ink, ink2 = paints[b.id].ink, paints[b.id].ink
		} else if b.id == "4k" { // 4K auch in den ruhigen Stilen golden
			ink, ink2 = rgb{255, 232, 170}, rgb{246, 190, 82}
		}
		if plain {
			drawShadow(im, g, gx, gy, h*.10)
		}
		drawGlyph(im, g, gx, gy, ink, ink2, 1)
	}
	return image.Rect(int(x), int(y), int(math.Ceil(x+tw)), int(math.Ceil(y+th)))
}

// drawShadow legt einen weichen dunklen Schein unter eine Maske, damit sie auf hellen Bildern lesbar bleibt.
func drawShadow(im *image.RGBA, g *glyph, x, y int, r float64) {
	rad := max(1, int(r))
	pad := rad * 3
	w, h := g.w+2*pad, g.h+2*pad
	a := make([]int, w*h)
	for j := 0; j < g.h; j++ {
		for i := 0; i < g.w; i++ {
			a[(j+pad)*w+i+pad] = int(g.a[j*g.w+i])
		}
	}
	buf := make([]int, max(w, h))
	pass := func(n, lines, step, line int) {
		for l := 0; l < lines; l++ {
			sum := 0
			for i := 0; i < n; i++ {
				buf[i] = a[l*line+i*step]
			}
			for i := 0; i <= rad && i < n; i++ {
				sum += buf[i]
			}
			for i := 0; i < n; i++ {
				a[l*line+i*step] = sum / (2*rad + 1)
				if i+rad+1 < n {
					sum += buf[i+rad+1]
				}
				if i-rad >= 0 {
					sum -= buf[i-rad]
				}
			}
		}
	}
	for i := 0; i < 2; i++ {
		pass(w, h, 1, w)
		pass(h, w, w, 1)
	}
	for j := 0; j < h; j++ {
		for i := 0; i < w; i++ {
			if v := a[j*w+i]; v > 0 {
				blend(im, x-pad+i, y-pad+rad/2+j, rgb{0, 0, 0}, math.Min(.85, float64(v)/255*1.5))
			}
		}
	}
}

func drawPill(im *image.RGBA, id string, x, y, w, h, r float64, style string) {
	sh := h * .22 // weicher Schatten
	area := image.Rect(int(x-sh)-1, int(y-sh)-1, int(x+w+sh)+2, int(y+h+sh*1.6)+2).Intersect(im.Rect)
	var bl *image.RGBA
	if style != "farbe" {
		pad := int(h * .3)
		bl = blurred(im, image.Rect(int(x)-pad, int(y)-pad, int(x+w)+pad, int(y+h)+pad), max(1, int(h*.09)))
	}
	line := math.Max(1, h*.024)
	pt := paints[id]
	for j := area.Min.Y; j < area.Max.Y; j++ {
		for i := area.Min.X; i < area.Max.X; i++ {
			px, py := float64(i)+.5, float64(j)+.5
			d := sdf(px, py, x, y, w, h, r)
			if ds := sdf(px, py, x, y+sh*.35, w, h, r); d > -1 && ds < sh {
				t := clamp01(1 - math.Max(ds, 0)/sh)
				blend(im, i, j, rgb{0, 0, 0}, .38*t*t)
			}
			in := clamp01(.5 - d)
			if in == 0 {
				continue
			}
			v := clamp01((py - y) / h)
			if bl != nil {
				p := bl.Pix[bl.PixOffset(min(max(i, bl.Rect.Min.X), bl.Rect.Max.X-1), min(max(j, bl.Rect.Min.Y), bl.Rect.Max.Y-1)):]
				blend(im, i, j, mix(rgb{float64(p[0]), float64(p[1]), float64(p[2])}, rgb{14, 16, 22}, .64+.10*v), in)
			} else {
				t := clamp01((px-x)/w*.55 + v*.45)
				blend(im, i, j, mix(pt.a, pt.b, t), in)
			}
			edge := in * clamp01(line+.5+d) // heller Innenrand, oben stärker
			blend(im, i, j, rgb{255, 255, 255}, edge*(.42-.26*v))
		}
	}
}

// ---------- Kennzeichnung ----------
// Jedes beklebte Bild trägt eine Marke mit der Prüfsumme des Originals. So wird nie doppelt
// geklebt, und das Original ist auch nach Umbenennen oder Zusammenführen wieder auffindbar.

type stickMark struct {
	Look, Orig, Own, Tags string // Orig "-" = vorher gab es kein Bild, Own = eigene Gestaltung des Titels
}

var reMark = regexp.MustCompile(`mediabutler:sticker look=(\w+) orig=([0-9a-f]{40}|-) own=(\w+|-) tags=([\w,]*);`)

func (m stickMark) String() string {
	return fmt.Sprintf("mediabutler:sticker look=%s orig=%s own=%s tags=%s;", m.Look, m.Orig, firstNonEmpty(m.Own, "-"), m.Tags)
}

func readMark(b []byte) *stickMark {
	m := reMark.FindSubmatch(b[:min(len(b), 600)])
	if m == nil {
		return nil
	}
	r := &stickMark{string(m[1]), string(m[2]), string(m[3]), string(m[4])}
	if r.Own == "-" {
		r.Own = ""
	}
	return r
}

func encodePoster(im *image.RGBA, asPNG bool, m stickMark) ([]byte, error) {
	var b bytes.Buffer
	txt := m.String()
	if asPNG {
		if err := png.Encode(&b, im); err != nil {
			return nil, err
		}
		data := append([]byte("tEXtComment\x00"), txt...)
		ch := binary.BigEndian.AppendUint32(nil, uint32(len(data)-4))
		ch = append(ch, data...)
		ch = binary.BigEndian.AppendUint32(ch, crc32.ChecksumIEEE(data))
		return splice(b.Bytes(), 33, ch), nil // nach Signatur (8) und IHDR (25)
	}
	if err := jpeg.Encode(&b, im, &jpeg.Options{Quality: 93}); err != nil {
		return nil, err
	}
	ch := binary.BigEndian.AppendUint16([]byte{0xff, 0xfe}, uint16(len(txt)+2))
	return splice(b.Bytes(), 2, append(ch, txt...)), nil // nach SOI
}

func splice(b []byte, at int, ins []byte) []byte {
	out := make([]byte, 0, len(b)+len(ins))
	return append(append(append(out, b[:at]...), ins...), b[at:]...)
}
