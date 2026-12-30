package main

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"testing"
)

func testPoster(t *testing.T, asPNG bool) []byte {
	im := image.NewRGBA(image.Rect(0, 0, 500, 750))
	for i := range im.Pix {
		im.Pix[i] = uint8(i * 7)
	}
	im.Set(1, 1, color.White)
	var b bytes.Buffer
	var err error
	if asPNG {
		err = png.Encode(&b, im)
	} else {
		err = jpeg.Encode(&b, im, nil)
	}
	if err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func designApp(t *testing.T, name string) (*App, string) {
	a := &App{Store: NewStore(t.TempDir()), target: t.TempDir(), scanPath: map[string]bool{}}
	dir := filepath.Join(a.target, "Filme", name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// keine echte Videodatei: Qualität kommt aus dem Namen
	os.WriteFile(filepath.Join(dir, "Film 2160p HDR.mkv"), []byte("x"), 0o644)
	return a, dir
}

func TestPosterHinUndZurueck(t *testing.T) {
	for _, asPNG := range []bool{false, true} {
		a, dir := designApp(t, "Film (2020)")
		p := filepath.Join(dir, "poster.jpg")
		if asPNG {
			p = filepath.Join(dir, "poster.png")
		}
		orig := testPoster(t, asPNG)
		os.WriteFile(p, orig, 0o644)
		conf := a.posterConf()
		if n, _, err := a.makeTitle("Filme", "Film (2020)", conf); n != 1 || err != nil {
			t.Fatalf("erster Lauf: %d %v", n, err)
		}
		m := readHead(p)
		if m == nil || m.Tags != "4k,hdr" {
			t.Fatalf("Marke: %+v", m)
		}
		b, _ := os.ReadFile(p)
		if _, _, err := decodePoster(b); err != nil {
			t.Fatal("Ergebnis nicht lesbar:", err)
		}
		if n, _, err := a.makeTitle("Filme", "Film (2020)", conf); n != 0 || err != nil {
			t.Fatalf("zweiter Lauf darf nichts ändern: %d %v", n, err)
		}
		conf.Tpl.Layers[0].Style = "farbe" // neue Vorlage: vom Original aus, nicht doppelt kleben
		if n, _, _ := a.makeTitle("Filme", "Film (2020)", conf); n != 1 {
			t.Fatal("neue Vorlage nicht angewendet")
		}
		if n, err := a.restoreTitle("Filme", "Film (2020)"); n != 1 || err != nil {
			t.Fatalf("zurück: %d %v", n, err)
		}
		if b, _ = os.ReadFile(p); !bytes.Equal(b, orig) {
			t.Fatal("Original nicht bytegleich zurück")
		}
	}
}

func TestPosterOhneSicherungNichtUeberschreiben(t *testing.T) {
	a, dir := designApp(t, "Film (2020)")
	a.persist = false
	p, orig := filepath.Join(dir, "poster.jpg"), testPoster(t, false)
	os.WriteFile(p, orig, 0o644)
	if _, _, err := a.makeTitle("Filme", "Film (2020)", a.posterConf()); err == nil {
		t.Fatal("Fehler erwartet")
	}
	if b, _ := os.ReadFile(p); !bytes.Equal(b, orig) {
		t.Fatal("Poster ohne Sicherung verändert")
	}
}

func TestPosterEigeneNachUmbenennen(t *testing.T) {
	a, dir := designApp(t, "Film (2020)")
	os.WriteFile(filepath.Join(dir, "poster.jpg"), testPoster(t, false), 0o644)
	tags := []string{"dv"}
	a.save("poster_own.json", map[string]posterOwn{"Filme/Film (2020)": {ID: "abc123", Tags: &tags}})
	a.makeTitle("Filme", "Film (2020)", a.posterConf())
	os.Rename(dir, filepath.Join(a.target, "Filme", "Neu (2020)"))
	if n, _, err := a.makeTitle("Filme", "Neu (2020)", a.posterConf()); n != 0 || err != nil {
		t.Fatalf("Gestaltung nach Umbenennen verloren: %d %v", n, err)
	}
	if _, ok := a.owns()["Filme/Neu (2020)"]; !ok {
		t.Fatal("Eintrag nicht umgezogen")
	}
}

func TestFillText(t *testing.T) {
	n := nfoInfo{Title: "Film", Year: "2020", Rating: "7.5"}
	for in, want := range map[string]string{"{jahr} · {genre} · {laufzeit}": "2020", "{titel} ({jahr})": "Film (2020)", "★ {bewertung}": "★ 7,5",
		"{titel}\n{genre} | {jahr}": "Film\n2020", "{quatsch}": "{quatsch}"} {
		if got := fillText(in, n); got != want {
			t.Errorf("%q: %q statt %q", in, got, want)
		}
	}
}

func TestNameTags(t *testing.T) {
	for in, want := range map[string]string{"A.2024.2160p.DV.HDR10Plus.Atmos.mkv": "[4k hdr10p dv atmos]", "B (2020) 1080p DTS.mkv": "[1080p]", "Advance.720p.mkv": "[720p]"} {
		if got := nameTags(in); "["+join(got)+"]" != want {
			t.Errorf("%s: %v statt %s", in, got, want)
		}
	}
}

func join(l []string) (s string) {
	for i, x := range l {
		if i > 0 {
			s += " "
		}
		s += x
	}
	return
}
