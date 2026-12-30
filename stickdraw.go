package main

import (
	"image"
	"image/color"
	"math"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/image/font"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
)

// Vorlage des Poster-Designers und das Zeichnen ihrer Ebenen.
// Alle Maße sind Anteile (0–1) der Bildbreite bzw. -höhe, damit eine Vorlage für jede Postergröße passt.

type pLayer struct {
	Type  string  `json:"type"` // stickers, text
	Off   bool    `json:"off,omitempty"`
	X     float64 `json:"x"` // Ankerpunkt; Align/VAlign sagen, welche Kante dort liegt
	Y     float64 `json:"y"`
	Align string  `json:"align"`  // l, m, r
	VA    string  `json:"valign"` // o, m, u
	Size  float64 `json:"size"`   // Stickerhöhe bzw. Schriftgröße, Anteil der Breite
	// Sticker
	Style string   `json:"style,omitempty"` // glas, farbe, schlicht
	Dir   string   `json:"dir,omitempty"`   // row, col
	Show  []string `json:"show,omitempty"`  // 4k, hd, hdr, dv, audio
	// Text
	Text   string  `json:"text,omitempty"` // mit Platzhaltern {titel} {jahr} …
	Font   string  `json:"font,omitempty"`
	Color  string  `json:"color,omitempty"`
	Width  float64 `json:"width,omitempty"` // größte Textbreite
	Upper  bool    `json:"upper,omitempty"`
	Shadow bool    `json:"shadow,omitempty"`
}

type pTemplate struct {
	Image      string   `json:"image"` // own = vorhandenes Poster, textless = Bild ohne Text von TMDB/TVDB
	GradTop    float64  `json:"grad_top"`
	GradBottom float64  `json:"grad_bottom"`
	Frame      float64  `json:"frame"`
	FrameColor string   `json:"frame_color"`
	Layers     []pLayer `json:"layers"`
}

var posterFonts = [][2]string{{"Montserrat-ExtraBold", "Klar, kräftig"}, {"Montserrat-SemiBold", "Klar, leicht"}, {"BebasNeue-Regular", "Schmal"},
	{"PlayfairDisplaySC-Bold", "Serifen"}, {"Comfortaa-Bold", "Rund"}, {"Bangers-Regular", "Comic"}}

func defaultTemplate() pTemplate {
	return pTemplate{Image: "own", FrameColor: "#0b0d10", Layers: []pLayer{{Type: "stickers", X: .035, Y: .025, Align: "l", VA: "o", Size: .083,
		Style: "glas", Dir: "row", Show: []string{"4k", "hd", "hdr", "dv", "audio"}}}}
}

func oneOf(v, def string, l ...string) string {
	for _, x := range l {
		if v == x {
			return v
		}
	}
	return def
}

func between(v, lo, hi float64) float64 {
	if math.IsNaN(v) {
		return lo
	}
	return math.Max(lo, math.Min(hi, v))
}

// clean bringt Werte aus dem Browser in gültige Grenzen.
func (t pTemplate) clean() pTemplate {
	t.Image = oneOf(t.Image, "own", "own", "textless")
	t.GradTop, t.GradBottom, t.Frame = between(t.GradTop, 0, 1), between(t.GradBottom, 0, 1), between(t.Frame, 0, .05)
	if _, ok := hexColor(t.FrameColor); !ok {
		t.FrameColor = "#0b0d10"
	}
	ls := []pLayer{}
	for _, l := range t.Layers {
		if len(ls) == 12 {
			break
		}
		l.Type = oneOf(l.Type, "text", "stickers", "text")
		l.X, l.Y = between(l.X, 0, 1), between(l.Y, 0, 1)
		l.Align, l.VA = oneOf(l.Align, "l", "l", "m", "r"), oneOf(l.VA, "o", "o", "m", "u")
		if l.Type == "stickers" {
			l.Size, l.Style, l.Dir = between(l.Size, .03, .25), oneOf(l.Style, "glas", "glas", "farbe", "schlicht"), oneOf(l.Dir, "row", "row", "col")
			show := []string{}
			for _, s := range []string{"4k", "hd", "hdr", "dv", "audio"} {
				for _, x := range l.Show {
					if x == s {
						show = append(show, s)
						break
					}
				}
			}
			l.Show = show
			l.Text, l.Font, l.Color, l.Width, l.Upper, l.Shadow = "", "", "", 0, false, false
		} else {
			l.Size, l.Width = between(l.Size, .015, .4), between(l.Width, .1, 1)
			if r := []rune(l.Text); len(r) > 200 {
				l.Text = string(r[:200])
			}
			ok := false
			for _, f := range posterFonts {
				ok = ok || f[0] == l.Font
			}
			if !ok {
				l.Font = posterFonts[0][0]
			}
			if _, ok := hexColor(l.Color); !ok {
				l.Color = "#ffffff"
			}
			l.Style, l.Dir, l.Show = "", "", nil
		}
		ls = append(ls, l)
	}
	t.Layers = ls
	return t
}

// origin: linke obere Ecke eines w×h großen Blocks am Ankerpunkt, innerhalb des Bildes gehalten.
func (l pLayer) origin(W, H, w, h float64) (float64, float64) {
	x, y := l.X*W, l.Y*H
	switch l.Align {
	case "m":
		x -= w / 2
	case "r":
		x -= w
	}
	switch l.VA {
	case "m":
		y -= h / 2
	case "u":
		y -= h
	}
	return math.Max(0, math.Min(W-w, x)), math.Max(0, math.Min(H-h, y))
}

func hexColor(s string) (rgb, bool) {
	v, err := strconv.ParseUint(strings.TrimPrefix(s, "#"), 16, 32)
	if err != nil || len(s) != 7 || s[0] != '#' {
		return rgb{}, false
	}
	return rgb{float64(v >> 16), float64(v >> 8 & 255), float64(v & 255)}, true
}

// stickGroup ordnet einen Sticker seinem Schalter in der Ebene zu.
func stickGroup(tag string) string {
	switch tag {
	case "1080p", "720p":
		return "hd"
	case "hdr10p":
		return "hdr"
	case "atmos", "dtsx":
		return "audio"
	}
	return tag
}

func (l pLayer) pick(tags []string) (out []string) {
	for _, t := range tags {
		for _, s := range l.Show {
			if s == stickGroup(t) {
				out = append(out, t)
			}
		}
	}
	return
}

// ---------- Text ----------

var (
	fontMu  sync.Mutex
	fontMem = map[string]*opentype.Font{}
)

func loadFont(name string) *opentype.Font {
	fontMu.Lock()
	defer fontMu.Unlock()
	if f, ok := fontMem[name]; ok {
		return f
	}
	var f *opentype.Font
	if b, err := stickFS.ReadFile("stickers/fonts/" + name + ".ttf"); err == nil {
		f, _ = opentype.Parse(b)
	}
	fontMem[name] = f
	return f
}

// wrapText bricht an Leerzeichen und vorgegebenen Zeilenenden um; ok ist false, wenn ein Wort nicht in die Breite passt.
func wrapText(face font.Face, txt string, maxW float64) (lines []string, ok bool) {
	ok = true
	width := func(s string) float64 { return float64(font.MeasureString(face, s)) / 64 }
	for _, para := range strings.Split(txt, "\n") {
		cur := ""
		for _, w := range strings.Fields(para) {
			if width(w) > maxW {
				ok = false
			}
			if cur != "" && width(cur+" "+w) > maxW {
				lines = append(lines, cur)
				cur = w
			} else {
				cur = strings.TrimSpace(cur + " " + w)
			}
		}
		if cur != "" {
			lines = append(lines, cur)
		}
	}
	return
}

func drawText(im *image.RGBA, txt string, l pLayer) image.Rectangle {
	W, H := float64(im.Rect.Dx()), float64(im.Rect.Dy())
	ft := loadFont(l.Font)
	if ft == nil {
		return image.Rectangle{}
	}
	if l.Upper {
		txt = strings.ToUpper(txt)
	}
	size := W * l.Size
	var face font.Face
	var lines []string
	for try := 0; ; try++ { // zu lang: Schrift schrittweise verkleinern, höchstens 3 Zeilen je Absatz
		var err error
		if face, err = opentype.NewFace(ft, &opentype.FaceOptions{Size: size, DPI: 72, Hinting: font.HintingNone}); err != nil {
			return image.Rectangle{}
		}
		if try == 0 { // Zeichen, die die Schrift nicht kennt, weglassen statt Kästchen zu malen
			txt = strings.Map(func(r rune) rune {
				if r == '\n' || r == ' ' {
					return r
				}
				if _, ok := face.GlyphAdvance(r); !ok {
					return -1
				}
				return r
			}, txt)
		}
		var ok bool
		lines, ok = wrapText(face, txt, W*l.Width)
		if ok && len(lines) <= 3+strings.Count(txt, "\n") || try > 30 {
			break
		}
		face.Close()
		size *= .93
	}
	defer face.Close()
	if len(lines) == 0 {
		return image.Rectangle{}
	}
	cap := size * .72 // Höhe der Großbuchstaben, wenn die Schrift sie nicht nennt
	if c := float64(face.Metrics().CapHeight) / 64; c > 0 {
		cap = c
	}
	lead := cap * 1.38
	low := cap * .30 // Platz für Unterlängen
	if l.Upper {
		low = cap * .06
	}
	tw := 0.0
	ws := make([]float64, len(lines))
	for i, s := range lines {
		ws[i] = float64(font.MeasureString(face, s)) / 64
		tw = math.Max(tw, ws[i])
	}
	th := cap + lead*float64(len(lines)-1) + low
	x, y := l.origin(W, H, tw, th)
	pad := int(size*.4) + 2 // Akzente und Überhänge
	mask := image.NewAlpha(image.Rect(0, 0, int(tw)+2*pad, int(th)+2*pad))
	d := font.Drawer{Dst: mask, Src: image.NewUniform(color.Alpha{A: 255}), Face: face}
	for i, s := range lines {
		lx := map[string]float64{"m": (tw - ws[i]) / 2, "r": tw - ws[i]}[l.Align]
		d.Dot = fixed.Point26_6{X: fixed.Int26_6((float64(pad) + lx) * 64), Y: fixed.Int26_6((float64(pad) + cap + lead*float64(i)) * 64)}
		d.DrawString(s)
	}
	g := &glyph{mask.Rect.Dx(), mask.Rect.Dy(), mask.Pix}
	c, _ := hexColor(l.Color)
	if l.Shadow {
		drawShadow(im, g, int(x)-pad, int(y)-pad, size*.09)
	}
	drawGlyph(im, g, int(x)-pad, int(y)-pad, c, c, 1)
	return image.Rect(int(x), int(y), int(math.Ceil(x+tw)), int(math.Ceil(y+th)))
}

// ---------- Vorlage anwenden ----------

type plan struct {
	Texts []string   // je Ebene der fertige Text ("" = nicht zeichnen)
	Ids   [][]string // je Ebene die Sticker
	Text  bool       // Texte und Verlauf zeichnen
}

// filled: mindestens eine Ebene zeigt etwas.
func (p plan) filled() bool {
	for i := range p.Texts {
		if p.Texts[i] != "" || len(p.Ids[i]) > 0 {
			return true
		}
	}
	return false
}

// empty: Vorlage würde an diesem Titel nichts ändern (ein Verlauf allein zählt nicht).
func (t pTemplate) empty(p plan) bool { return t.Frame == 0 && !p.filled() }

func (t pTemplate) draw(im *image.RGBA, p plan) []image.Rectangle {
	W, H := im.Rect.Dx(), im.Rect.Dy()
	if p.Text && p.filled() {
		for _, g := range []struct {
			a   float64
			top bool
		}{{t.GradTop, true}, {t.GradBottom, false}} {
			depth := float64(H) * (.25 + .3*g.a)
			for j := 0; g.a > 0 && j < int(depth); j++ {
				v := 1 - float64(j)/depth
				a := g.a * v * v * (3 - 2*v)
				y := j
				if !g.top {
					y = H - 1 - j
				}
				for i := 0; i < W; i++ {
					blend(im, i, y, rgb{6, 7, 10}, a)
				}
			}
		}
	}
	if t.Frame > 0 {
		c, _ := hexColor(t.FrameColor)
		f := max(1, int(float64(W)*t.Frame+.5))
		for y := 0; y < H; y++ {
			for x := 0; x < W; x++ {
				if x == f && y >= f && y < H-f {
					x = W - f
				}
				blend(im, x, y, c, 1)
			}
		}
	}
	out := make([]image.Rectangle, len(t.Layers))
	for i, l := range t.Layers {
		if len(p.Ids[i]) > 0 {
			out[i] = drawStickers(im, p.Ids[i], l)
		} else if p.Texts[i] != "" {
			out[i] = drawText(im, p.Texts[i], l)
		}
	}
	return out
}
