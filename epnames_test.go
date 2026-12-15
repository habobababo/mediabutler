package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEpisodeNames(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/tv/2691/season/1") {
			http.NotFound(w, r)
			return
		}
		three := "Episode 3"
		if r.URL.Query().Get("language") == "en-US" {
			three = "Go East: On Sunset?"
		}
		w.Write([]byte(`{"episodes":[{"episode_number":1,"name":"Sein oder nicht sein","id":11,"overview":"A & B"},{"episode_number":2,"name":"Web of Lies","id":12},{"episode_number":3,"name":"` + three + `","id":13}]}`))
	}))
	defer srv.Close()
	old := tmdbAPI
	tmdbAPI = srv.URL
	defer func() { tmdbAPI = old }()
	t.Setenv("TMDB_KEY", "x")
	tgt := t.TempDir()
	a := &App{Store: NewStore(t.TempDir()), source: t.TempDir(), target: tgt, lib: &libIndex{}, scanPath: map[string]bool{}}
	show := "Two and a Half Men (2003) [tmdbid-2691]"
	dir := filepath.Join(tgt, "Serien", show, "Season 01")
	os.MkdirAll(dir, 0o755)
	for _, f := range []string{"Two.and.a.Half.Men.S01E01.German.1080p.WEB.mkv", "Two.and.a.Half.Men.S01E01.German.1080p.WEB.de.srt",
		"Two and a Half Men (2003) S01E02 - Web of Lies - 720p.mkv", "Two.and.a.Half.Men.S01E03.mkv", "Two.and.a.Half.Men.S01E09.mkv"} {
		os.WriteFile(filepath.Join(dir, f), []byte(f), 0o644)
	}
	pl, err := a.epPlan("Serien", show, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{}
	for _, r := range pl.Rows {
		want[r.From] = r.To
	}
	n, nf, fails, err := a.epApply("Serien", show, nil, want, true, false)
	if n != 2 || nf != 3 || len(fails) > 0 || err != nil {
		t.Errorf("umbenannt %d, NFO %d, %v, %v", n, nf, fails, err)
	}
	b := "Two and a Half Men (2003) S01E0"
	for _, f := range []string{b + "1 - Sein oder nicht sein - German.1080p.WEB.mkv", b + "1 - Sein oder nicht sein - German.1080p.WEB.de.srt",
		b + "1 - Sein oder nicht sein - German.1080p.WEB.nfo", b + "2 - Web of Lies - 720p.mkv", b + "3 - Go East - On Sunset.mkv", "Two.and.a.Half.Men.S01E09.mkv"} {
		if !exists(filepath.Join(dir, f)) {
			t.Errorf("fehlt: %s", f)
		}
	}
	pl, _ = a.epPlan("Serien", show, nil, false) // zweiter Lauf ändert nichts
	for _, r := range pl.Rows {
		if r.From != r.To {
			t.Errorf("nicht stabil: %s -> %s", r.From, r.To)
		}
	}
	p := "Serien/" + show + "/Season 01/" + b
	if got := a.autoEpTitle(item{"x.mkv", p + "1-E02 - 2160p.mkv"}); got != p+"1-E02 - Sein oder nicht sein & Web of Lies - 2160p.mkv" {
		t.Errorf("beim Kopieren: %s", got)
	}
	// zwei Fassungen mit gleichem Zielnamen bleiben liegen
	os.WriteFile(filepath.Join(dir, "a.S01E03.mkv"), nil, 0o644)
	pl, _ = a.epPlan("Serien", show, nil, false)
	for _, r := range pl.Rows {
		if r.From != r.To {
			t.Errorf("Konflikt übersehen: %s -> %s", r.From, r.To)
		}
	}
}
