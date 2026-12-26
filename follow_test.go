package main

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func followApp(t *testing.T) *App {
	t.Helper()
	a := &App{Store: NewStore(t.TempDir()), source: t.TempDir(), target: t.TempDir(), minAge: time.Minute,
		ex: &exState{m: map[string]*exEntry{}}, lib: &libIndex{memo: map[string]M{}}, scanPath: map[string]bool{}, alerts: map[string]bool{}}
	a.qcond = sync.NewCond(&a.qmu)
	return a
}

func put(t *testing.T, root, rel string, age time.Duration) {
	t.Helper()
	p := filepath.Join(root, rel)
	os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(rel), 0o644); err != nil {
		t.Fatal(err)
	}
	m := time.Now().Add(-age)
	os.Chtimes(p, m, m)
}

func TestExBlockedPerEpisode(t *testing.T) {
	a := followApp(t)
	d := "Harry Potter (2026) [tmdbid-224377]"
	e1, e2 := d+"/Harry.Potter.2026.S01E01.x/a.mkv", d+"/Harry.Potter.2026.S01E02.x/Harry.Potter.2026.S01E02.x.mkv"
	e := &exEntry{Name: "tscc-harrypotter-2160p-dv-hdr-s01e01", Dir: d, State: "unvollständig", Newest: now()}
	a.ex.m["1"] = e
	bl := a.exBlocks()
	if !exBlocked(e1, bl) || exBlocked(e2, bl) || !exBlocked(d+"/film.mkv", bl) {
		t.Error("nur E01 und Unbekanntes dürfen warten")
	}
	e.Newest = now() - 7200 // Rest von gestern
	if bl = a.exBlocks(); exBlocked(e1, bl) || !exBlocked(d+"/film.mkv", bl) {
		t.Error("liegen gebliebener Rest darf E01 nicht sperren")
	}
	e.Name, e.State = "abc123", "läuft"
	if bl = a.exBlocks(); !exBlocked(e2, bl) {
		t.Error("Archiv ohne erkennbare Folge sperrt alles")
	}
}

func TestPartialPerEpisode(t *testing.T) {
	a := followApp(t)
	put(t, a.source, "Show/Show.S01E02.rar", time.Hour)
	put(t, a.source, "Show/Show.S01E03.rar", time.Hour)
	put(t, a.source, "Show/Show.S01E03.r00.part", 0)
	for _, ar := range a.findArchives() {
		if want := ar.base == "Show.S01E03"; ar.partial != want {
			t.Errorf("%s partial=%v", ar.base, ar.partial)
		}
	}
}

func TestFollow(t *testing.T) {
	a := followApp(t)
	put(t, a.target, "Serien/Show (2026) [tmdbid-5]/Season 01/Show (2026) S01E01 - Eins.mkv", time.Hour)
	put(t, a.target, "Serien/Show (2026) [tmdbid-5]/Season 01/Show (2026) S01E04.de.srt", time.Hour)
	for _, f := range []string{"Show.2026.S01E01.German.720p.mkv", "Show.2026.S01E03.German.1080p.mkv", "Show.2026.S01E03.German.1080p.srt",
		"Show.2026.S01E04.German.1080p.mkv", "Show.2026.S01E05.German.1080p.srt",
		"Show.2026.S01E06.German.1080p.mkv", "Show.2026.S01E06.German.2160p.mkv", "Neu.2026.S01E01.German.1080p.mkv", "Film.2026.German.1080p.mkv"} {
		put(t, a.source, f, time.Hour)
	}
	put(t, a.source, "Show.2026.S01E07.German.1080p.mkv", 0) // wird noch geschrieben
	tried := map[string]bool{}
	if n := a.followOnce(tried); n != 3 {
		t.Errorf("eingereiht: %d", n)
	}
	got := map[string]bool{}
	for _, b := range a.pending {
		for _, it := range b.Items {
			got[it.src] = true
			if d := filepath.Dir(it.dst); d != "Serien/Show (2026) [tmdbid-5]/Season 01" {
				t.Errorf("Ziel %s", it.dst)
			}
		}
	}
	for _, f := range []string{"Show.2026.S01E03.German.1080p.mkv", "Show.2026.S01E03.German.1080p.srt", "Show.2026.S01E04.German.1080p.mkv"} {
		if !got[f] {
			t.Errorf("fehlt: %s", f)
		}
	}
	a.pending = nil // abgebrochen: nicht erneut starten
	if n := a.followOnce(tried); n != 0 {
		t.Errorf("erneut eingereiht: %d", n)
	}
	a.saveCfg(func(c *Config) { c.FollowEps = false })
	if n := a.followOnce(map[string]bool{}); n != 0 {
		t.Error("Schalter aus")
	}
}
