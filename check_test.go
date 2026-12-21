package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCheckTitle(t *testing.T) {
	root := t.TempDir()
	mkf := func(p string) {
		p = filepath.Join(root, p)
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte("x"), 0o644)
	}
	mkf("Filme/Dune Part Two (2024) [tmdbid-693134]/Dune Part Two (2024) 1080p.mkv")
	mkf("Filme/Der Pate (1972)/Der Pate (1972).mkv")
	mkf("Serien/Breaking Bad (2008)/Season 01/Breaking Bad S01E01.mkv")
	mkf("Serien/Breaking Bad (2008)/Season 01/Breaking Bad S01E02.mkv")
	ckIdx = ckIndex{folders: map[string]*ckFolder{}}
	a := &App{target: root}
	cases := map[string]string{
		"Dune.Part.Two.2024.German.DL.1080p.BluRay.x264-GRP":     "have",
		"Dune: Part Two (2024)":                                  "have",
		"Dune.Part.Two.2024.German.DL.2160p.UHD.BluRay.x265-GRP": "better",
		"Der Pate":                 "have",
		"The.Godfather.1972.1080p": "missing",
		"Dune.1984.1080p":          "missing",
		"Breaking.Bad.S01E02.German.720p.WEB.x264": "have",
		"Breaking.Bad.S01E03.German.720p.WEB.x264": "part",
		"Breaking Bad Staffel 1":                   "have",
		"Breaking.Bad.S02.German.DL.1080p":         "part",
		"Better.Call.Saul.S01E01.1080p":            "missing",
		"x":                                        "",
	}
	for q, want := range cases {
		if got := a.checkTitle(q); got.St != want {
			t.Errorf("%q: %q (%s), erwartet %q", q, got.St, got.Info, want)
		}
	}
}
