package main

import (
	"net/url"
	"regexp"
	"strings"
)

// Suche nach einer ID statt nach dem Titel: 12609, tmdb:12609, tvdb:81189, tt0944947 oder ein Link von TMDB, IMDb oder TVDB.

var (
	reQID   = regexp.MustCompile(`(?i)^(?:(tmdb|tvdb)(?:id)?\s*[:\-_ ]\s*)?(\d{1,10})$`)
	reQIMDB = regexp.MustCompile(`(?i)(?:^|imdb\.com/(?:\w+/)?title/)(tt\d{6,10})\b`)
	reQTVDB = regexp.MustCompile(`(?i)thetvdb\.com/(?:dereferrer/)?series/([\w-]+)`)
	reQTMDB = regexp.MustCompile(`(?i)themoviedb\.org/(tv|movie)/(\d+)`)
)

type idQuery struct {
	src, id string // src: tmdb, tvdb, imdb
	typ     string // tv oder movie, wenn der Link es sagt
	only    bool   // eindeutig eine ID; eine nackte Zahl kann auch ein Titel sein ("1917")
}

func parseIDQuery(q string) (idQuery, bool) {
	q = strings.TrimSpace(q)
	if m := reQTMDB.FindStringSubmatch(q); m != nil {
		return idQuery{"tmdb", m[2], strings.ToLower(m[1]), true}, true
	}
	if m := reQIMDB.FindStringSubmatch(q); m != nil {
		return idQuery{"imdb", strings.ToLower(m[1]), "", true}, true
	}
	if m := reQTVDB.FindStringSubmatch(q); m != nil { // Nummer oder Kurzname ("breaking-bad")
		return idQuery{"tvdb", strings.ToLower(m[1]), "tv", true}, true
	}
	if m := reQID.FindStringSubmatch(q); m != nil {
		return idQuery{firstNonEmpty(strings.ToLower(m[1]), "tmdb"), m[2], "", m[1] != ""}, true
	}
	return idQuery{}, false
}

func tmdbHit(r map[string]any, typ string) M {
	kt, tk, ok, dk := "Film", "title", "original_title", "release_date"
	if typ == "tv" {
		kt, tk, ok, dk = "Serie", "name", "original_name", "first_air_date"
	}
	return metaHit("tmdb", fstr(r[tk]), fstr(r[ok]), fstr(r[dk]), kt, fstr(r["overview"]), fstr(r["id"]), fstr(r["id"]))
}

// metaByID liefert die Treffer zu einer ID; only sagt, dass eine Titelsuche danach keinen Sinn hat.
func (a *App) metaByID(q, kind string) ([]M, bool) {
	out := []M{}
	x, ok := parseIDQuery(q)
	if !ok {
		return out, false
	}
	c := a.metaConf()
	types := map[string][]string{"movie": {"movie"}, "tv": {"tv"}, "anime": {"tv"}}[kind]
	if types == nil {
		types = []string{"tv", "movie"}
	}
	fits := func(t string) bool { return t == types[0] || t == types[len(types)-1] }
	de := url.Values{"language": {"de-DE"}}
	switch x.src {
	case "tmdb":
		if c.tmdb == "" || x.typ != "" && !fits(x.typ) {
			break
		}
		if x.typ != "" {
			types = []string{x.typ}
		}
		for _, t := range types {
			if r, err := tmdbGet(t+"/"+x.id, url.Values{"language": {"de-DE"}}, c.tmdb); err == nil && fstr(r["id"]) != "" {
				out = append(out, tmdbHit(r, t))
			}
		}
	case "imdb":
		if c.tmdb == "" {
			break
		}
		de.Set("external_source", "imdb_id")
		r, err := tmdbGet("find/"+x.id, de, c.tmdb)
		if err != nil {
			break
		}
		for _, t := range types {
			for _, h := range arr(r[t+"_results"]) {
				out = append(out, tmdbHit(mm(h), t))
			}
		}
	case "tvdb":
		if c.tvdb == "" || !fits("tv") {
			break
		}
		tok, err := tvdbToken(c.tvdb, false)
		if err != nil {
			break
		}
		hdr := map[string]string{"Authorization": "Bearer " + tok}
		p := x.id
		if _, num := toInt(p); !num {
			p = "slug/" + url.PathEscape(p)
		}
		j, err := httpJSON(tvdbAPI+"/series/"+p, nil, hdr)
		d := mm(j["data"])
		if err != nil || fstr(d["id"]) == "" {
			break
		}
		x.id = fstr(d["id"])
		name, ov := fstr(d["name"]), fstr(d["overview"])
		if g, err := httpJSON(tvdbAPI+"/series/"+x.id+"/translations/deu", nil, hdr); err == nil {
			name, ov = firstNonEmpty(fstr(mm(g["data"])["name"]), name), firstNonEmpty(fstr(mm(g["data"])["overview"]), ov)
		}
		out = append(out, metaHit("tvdb", name, fstr(d["name"]), firstNonEmpty(fstr(d["year"]), fstr(d["firstAired"])), "Serie", ov, "tvdb:"+x.id, x.id))
	}
	return out, x.only
}
