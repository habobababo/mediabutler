package main

import (
	"fmt"
	"log"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

// Serienkalender: Ausstrahlungstermine aller Serien der Mediathek mit bekannter ID, dazu, ob die Folge schon da ist.
// Die Termine sind die der Erstausstrahlung (TMDB/TVDB), nicht die der deutschen Fassung. Cache: calendar.json.

const (
	calBack  = 60 // Tage zurück
	calAhead = 120
	calBatch = 40
)

type calEp struct {
	S int    `json:"s"`
	E int    `json:"e"`
	D string `json:"d"`
	N string `json:"n,omitempty"`
}

type calShow struct {
	T     int64   `json:"t"`
	Ended bool    `json:"ended,omitempty"`
	Eps   []calEp `json:"eps,omitempty"`
	Err   string  `json:"err,omitempty"`
}

func (s calShow) stale() bool {
	ttl := 12 * time.Hour
	switch {
	case s.Err != "":
		ttl = 2 * time.Hour
	case s.Ended:
		ttl = 14 * 24 * time.Hour
	}
	return time.Since(time.Unix(s.T, 0)) > ttl
}

type calStore struct {
	mu     sync.Mutex
	loaded bool
	m      map[string]calShow
}

func (a *App) calAll() map[string]calShow {
	a.cal.mu.Lock()
	defer a.cal.mu.Unlock()
	if !a.cal.loaded {
		a.cal.m = map[string]calShow{}
		a.load("calendar.json", &a.cal.m)
		if a.cal.m == nil {
			a.cal.m = map[string]calShow{}
		}
		a.cal.loaded = true
	}
	out := make(map[string]calShow, len(a.cal.m))
	for k, v := range a.cal.m {
		out[k] = v
	}
	return out
}

func calDay(days int) string { return time.Now().AddDate(0, 0, days).Format("2006-01-02") }

// calRefresh holt fehlende oder alte Termine; liefert, ob noch welche offen sind.
func (a *App) calRefresh() bool {
	c := a.metaConf()
	if !(c.tmdb != "" && c.on["tmdb"]) && !(c.tvdb != "" && c.on["tvdb"]) {
		return false
	}
	have, live, n, more := a.calAll(), map[string]bool{}, 0, false
	for _, it := range a.libTitles() {
		if it.ID == "" || libKind(it.Cat) == "movie" || live[it.ID] {
			continue
		}
		live[it.ID] = true
		old, ok := have[it.ID]
		if ok && !old.stale() {
			continue
		}
		if n >= calBatch {
			more = true
			continue
		}
		n++
		s, err := calFetch(it.ID, c)
		s.T = time.Now().Unix()
		if err != nil {
			log.Printf("Kalender: %s (%s): %v", it.Path, it.ID, err)
			s = old // alte Termine behalten
			s.T, s.Err = time.Now().Unix(), err.Error()
		}
		a.cal.mu.Lock()
		a.cal.m[it.ID] = s
		a.cal.mu.Unlock()
		time.Sleep(150 * time.Millisecond)
	}
	if n > 0 {
		a.cal.mu.Lock()
		for id := range a.cal.m {
			if !live[id] {
				delete(a.cal.m, id)
			}
		}
		a.cal.mu.Unlock()
		a.save("calendar.json", a.calAll())
	}
	return more
}

func calFetch(id string, c metaConf) (calShow, error) {
	if tv, ok := strings.CutPrefix(id, "tvdb:"); ok {
		if c.tvdb != "" && c.on["tvdb"] {
			return calTVDB(tv, c)
		}
		j, err := tmdbGet("find/"+url.PathEscape(tv), url.Values{"external_source": {"tvdb_id"}}, c.tmdb)
		if err != nil {
			return calShow{}, err
		}
		l := arr(j["tv_results"])
		if len(l) == 0 {
			return calShow{}, fmt.Errorf("bei TMDB nicht gefunden")
		}
		id = fstr(mm(l[0])["id"])
	}
	if c.tmdb == "" || !c.on["tmdb"] {
		return calShow{}, fmt.Errorf("kein API-Key für TMDB hinterlegt")
	}
	return calTMDB(id, c)
}

func calTMDB(id string, c metaConf) (calShow, error) {
	var out calShow
	de := func() url.Values { return url.Values{"language": {"de-DE"}} }
	j, err := tmdbGet("tv/"+url.PathEscape(id), de(), c.tmdb)
	if err != nil {
		return out, err
	}
	st := fstr(j["status"])
	out.Ended = st == "Ended" || st == "Canceled"
	from := calDay(-calBack - 7)
	var seasons []int
	for _, k := range []string{"last_episode_to_air", "next_episode_to_air"} {
		e := mm(j[k])
		s, ok := toInt(e["season_number"])
		if !ok || s == 0 || fstr(e["air_date"]) < from {
			continue
		}
		// Staffelwechsel im Zeitraum: die vorige Staffel zählt mit
		if n, _ := toInt(e["episode_number"]); k == "last_episode_to_air" && s > 1 && n <= 10 {
			seasons = append(seasons, s-1)
		}
		seasons = append(seasons, s)
	}
	seen := map[int]bool{}
	for _, s := range seasons {
		if seen[s] {
			continue
		}
		seen[s] = true
		r, err := tmdbGet(fmt.Sprintf("tv/%s/season/%d", url.PathEscape(id), s), de(), c.tmdb)
		if err != nil {
			return out, err
		}
		for _, x := range arr(r["episodes"]) {
			e := mm(x)
			n, _ := toInt(e["episode_number"])
			if d := fstr(e["air_date"]); n > 0 && d >= from {
				out.Eps = append(out.Eps, calEp{s, n, d, fstr(e["name"])})
			}
		}
	}
	return out, nil
}

func calTVDB(id string, c metaConf) (calShow, error) {
	var out calShow
	tok, err := tvdbToken(c.tvdb, false)
	if err != nil {
		return out, err
	}
	h := map[string]string{"Authorization": "Bearer " + tok}
	from := calDay(-calBack - 7)
	for page := 0; page < 20; page++ {
		j, err := httpJSON(fmt.Sprintf("%s/series/%s/episodes/default?page=%d", tvdbAPI, url.PathEscape(id), page), nil, h)
		if err != nil {
			return out, err
		}
		d := mm(j["data"])
		if page == 0 {
			out.Ended = strings.EqualFold(fstr(mm(mm(d["series"])["status"])["name"]), "Ended")
		}
		for _, x := range arr(d["episodes"]) {
			e := mm(x)
			s, _ := toInt(e["seasonNumber"])
			n, _ := toInt(e["number"])
			if a := fstr(e["aired"]); s > 0 && n > 0 && a >= from {
				out.Eps = append(out.Eps, calEp{s, n, a, fstr(e["name"])})
			}
		}
		if fstr(mm(j["links"])["next"]) == "" {
			break
		}
	}
	return out, nil
}

func (a *App) calendar() M {
	shows, hid := a.calAll(), a.hidden()
	from, to, today := calDay(-calBack), calDay(calAhead), calDay(0)
	byID, noID, open := map[string][]LibItem{}, 0, 0
	var ids []string
	for _, it := range a.libTitles() {
		if libKind(it.Cat) == "movie" {
			continue
		}
		if it.ID == "" {
			noID++
			continue
		}
		if byID[it.ID] == nil {
			ids = append(ids, it.ID)
			if _, ok := shows[it.ID]; !ok {
				open++
			}
		}
		byID[it.ID] = append(byID[it.ID], it)
	}
	type one struct {
		id  string
		eps []calEp
	}
	var act []one
	for _, id := range ids {
		var l []calEp
		for _, e := range shows[id].Eps {
			if e.D >= from && e.D <= to {
				l = append(l, e)
			}
		}
		if len(l) > 0 {
			act = append(act, one{id, l})
		}
	}
	res := make([][]M, len(act))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 6)
	for i, o := range act {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			dirs := byID[o.id] // mehrere Ordner derselben Serie zählen zusammen
			have := epHave{}
			for _, it := range dirs {
				for s, set := range a.ckScan(it).have {
					for e := range set {
						have.add(s, []int{e})
					}
				}
			}
			main := dirs[0]
			for _, it := range dirs {
				if it.Year != "" && main.Year == "" {
					main = it
				}
			}
			title, _ := searchName(main.Cat, main.Folder)
			for _, e := range o.eps {
				st := "kommt"
				if have[e.S][e.E] {
					st = "da"
				} else if e.D < today {
					st = "fehlt"
				} else if e.D == today {
					st = "heute"
				}
				res[i] = append(res[i], M{"id": o.id, "cat": main.Cat, "name": main.Folder, "title": title, "s": e.S, "e": e.E, "d": e.D, "n": e.N,
					"st": st, "hid": hid["cal:"+o.id]})
			}
		}()
	}
	wg.Wait()
	eps := []M{}
	for _, l := range res {
		eps = append(eps, l...)
	}
	sort.SliceStable(eps, func(i, j int) bool {
		x, y := eps[i], eps[j]
		if x["d"] != y["d"] {
			return x["d"].(string) < y["d"].(string)
		}
		if x["title"] != y["title"] {
			return x["title"].(string) < y["title"].(string)
		}
		return x["s"].(int)*1000+x["e"].(int) < y["s"].(int)*1000+y["e"].(int)
	})
	return M{"today": today, "eps": eps, "shows": len(ids), "open": open, "noid": noID}
}
