package main

import "testing"

func TestParseIDQuery(t *testing.T) {
	for q, w := range map[string]idQuery{
		"1917": {"tmdb", "1917", "", false}, "tmdb:12609": {"tmdb", "12609", "", true}, "tvdbid-81189": {"tvdb", "81189", "", true},
		"tt0944947": {"imdb", "tt0944947", "", true}, "https://www.imdb.com/de/title/tt0944947/?ref_=x": {"imdb", "tt0944947", "", true},
		"https://www.themoviedb.org/tv/1399-game-of-thrones": {"tmdb", "1399", "tv", true},
	} {
		if g, ok := parseIDQuery(q); !ok || g != w {
			t.Errorf("%q: %+v, erwartet %+v", q, g, w)
		}
	}
	for _, q := range []string{"Dark", "2 Broke Girls", "Blade Runner 2049", "tvdb", "tt12"} {
		if g, ok := parseIDQuery(q); ok {
			t.Errorf("%q ist keine ID: %+v", q, g)
		}
	}
}
