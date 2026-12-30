package main

import "testing"

func TestTitleIndex(t *testing.T) {
	for in, want := range map[string]string{"Der Teufel traegt Prada": "Der Teufel trägt Prada", "Die neue Quelle": "Die neue Quelle", "Ueber Baeume": "Über Bäume"} {
		if got := withUml(in); got != want {
			t.Errorf("withUml(%q) = %q, erwartet %q", in, got, want)
		}
	}
	for _, x := range [][4]string{
		{"Filme", "Der.Teufel.traegt.Prada.2006.German.DTS.1080p.BluRay.x264-SightHD - by X", "Der Teufel traegt Prada", "2006"},
		{"Serien", "3 Body Problem S01 German EAC3 5 1", "3 Body Problem", ""},
		{"Serien", "Black Mirror (2011)", "Black Mirror", "2011"},
		{"Filme", "Conjuring.Die.Heimsuchung.German.DL.1080p.BluRay.x264-EXQUiSiTE", "Conjuring Die Heimsuchung", ""},
	} {
		if a, b := searchName(x[0], x[1]); a != x[2] || b != x[3] {
			t.Errorf("searchName(%q) = %q, %q", x[1], a, b)
		}
	}
	h := func(id, title, year string) M {
		return M{"src": "tmdb", "title": title, "orig": title, "year": year, "kind": "Film", "idval": id, "id": id}
	}
	for i, x := range []struct {
		title, year string
		res         []M
		want        string
	}{
		{"Bird", "2024", []M{h("1", "Bird", "2024"), h("2", "White Bird", "2023")}, "1"},
		{"Bird", "2024", []M{h("1", "Bird", "2024"), h("2", "Bird", "2024")}, ""},
		{"Boese Tat", "2023", []M{h("1", "Böse Tat", "2024")}, "1"},
		{"Bird", "2020", []M{h("1", "Bird", "2024")}, ""},
		{"Bird", "", []M{h("1", "Bird", "2024")}, ""},
	} {
		if id, _ := pickTitle("movie", x.title, x.year, x.res); id != x.want {
			t.Errorf("Fall %d: %q statt %q", i, id, x.want)
		}
	}
}
