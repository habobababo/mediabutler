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

// Fehlende Staffeln und Folgen in der Mediathek.
// Mit TMDB-/TVDB-ID (aus dem Ordnernamen oder dem Bibliothek-Abgleich) wird gegen die ausgestrahlten Folgen geprüft,
// sonst nur auf Lücken zwischen den vorhandenen Folgen (S01E01, S01E03 -> E02 fehlt; S01, S03 -> Staffel 2 fehlt).
// Die offiziellen Folgenlisten werden im Hintergrund geholt und in episodes.json zwischengespeichert.

const epTTL = 3 * 24 * time.Hour

// epHave: vorhandene Folgen je Staffel.
type epHave map[int]map[int]bool

func (h epHave) add(season int, eps []int) {
	if h[season] == nil {
		h[season] = map[int]bool{}
	}
	for _, e := range eps {
		h[season][e] = true
	}
}

// epFromName erkennt Staffel/Folgen einer Videodatei (S01E02, S01E02-E03, 1x02).
func epFromName(name string) (int, []int, bool) {
	if m := reEPS.FindStringSubmatch(name); m != nil {
		eps := []int{atoi(m[2])}
		for _, x := range reEpTail.FindAllStringSubmatch(m[3], -1) {
			eps = append(eps, atoi(x[1]))
		}
		return atoi(m[1]), eps, true
	}
	if e := episode(stem(name), false); e != nil {
		return e.season, e.eps, true
	}
	return 0, nil, false
}

type epGap struct {
	Seasons int      `json:"seasons"`           // vorhandene Staffeln (ohne Specials)
	Eps     int      `json:"eps"`               // vorhandene Folgen (ohne Specials)
	Missing []string `json:"missing,omitempty"` // "S02" oder "S01E05–E07"
	NMiss   int      `json:"nmiss"`             // fehlende Folgen insgesamt (ganze Staffeln ohne Liste zählen 1)
	Src     string   `json:"src"`               // lokal | TMDB | TVDB
	Ended   bool     `json:"ended,omitempty"`   // Serie abgeschlossen (nur mit ID)
}

// epOff: ausgestrahlte Folgen je Staffel laut API.
type epOff struct {
	T     time.Time   `json:"t"`
	Aired map[int]int `json:"aired"`
	Ended bool        `json:"ended,omitempty"`
	Src   string      `json:"src,omitempty"`
	Err   string      `json:"err,omitempty"`
}

func epRange(s, from, to int) string {
	if from == to {
		return fmt.Sprintf("S%02dE%02d", s, from)
	}
	return fmt.Sprintf("S%02dE%02d–E%02d", s, from, to)
}

// epGaps vergleicht die vorhandenen Folgen mit der offiziellen Liste (off == nil: nur Lücken).
func epGaps(have epHave, off *epOff) *epGap {
	g := &epGap{Src: "lokal"}
	for s, set := range have {
		if s > 0 && len(set) > 0 {
			g.Seasons++
			g.Eps += len(set)
		}
	}
	want := map[int]int{} // Staffel -> erwartete Folgenzahl
	if off != nil && len(off.Aired) > 0 {
		for s, n := range off.Aired {
			if s > 0 && n > 0 {
				want[s] = n
			}
		}
		g.Ended = off.Ended
	} else {
		maxS := 0
		for s, set := range have {
			if s > 0 && len(set) > 0 && s > maxS {
				maxS = s
			}
		}
		if maxS == 0 {
			return nil
		}
		for s := 1; s <= maxS; s++ {
			n := 0
			for e := range have[s] {
				n = max(n, e)
			}
			want[s] = n // 0 = ganze Staffel fehlt, Folgenzahl unbekannt
		}
	}
	seasons := make([]int, 0, len(want))
	for s := range want {
		seasons = append(seasons, s)
	}
	sort.Ints(seasons)
	for _, s := range seasons {
		n, set := want[s], have[s]
		if len(set) == 0 {
			g.Missing = append(g.Missing, fmt.Sprintf("S%02d", s))
			g.NMiss += max(n, 1)
			continue
		}
		start := 0
		for e := 1; e <= n+1; e++ {
			miss := e <= n && !set[e]
			if miss && start == 0 {
				start = e
			} else if !miss && start > 0 {
				g.Missing = append(g.Missing, epRange(s, start, e-1))
				g.NMiss += e - start
				start = 0
			}
		}
	}
	if off != nil && len(off.Aired) > 0 {
		g.Src = off.Src
	}
	return g
}

// ---------- Offizielle Folgenlisten ----------

type epStore struct {
	mu      sync.Mutex
	loaded  bool
	m       map[string]epOff // ID ("123" = TMDB, "tvdb:123") -> Liste
	pending map[string]bool
	running bool
}

func (a *App) epGet(id string) *epOff {
	es := &a.eps
	es.mu.Lock()
	defer es.mu.Unlock()
	if !es.loaded {
		es.m = map[string]epOff{}
		a.load("episodes.json", &es.m)
		es.loaded = true
	}
	if o, ok := es.m[id]; ok {
		return &o
	}
	return nil
}

// epFetchLater reiht IDs ohne frische Liste zum Laden ein; liefert die Zahl der noch offenen.
func (a *App) epFetchLater(ids []string) int {
	c := a.metaConf()
	canTMDB, canTVDB := c.tmdb != "" && c.on["tmdb"], c.tvdb != "" && c.on["tvdb"]
	es := &a.eps
	var todo []string
	for _, id := range ids {
		if strings.HasPrefix(id, "tvdb:") && !canTVDB && !canTMDB || !strings.HasPrefix(id, "tvdb:") && !canTMDB {
			continue
		}
		if o := a.epGet(id); o == nil || time.Since(o.T) > epTTL {
			todo = append(todo, id)
		}
	}
	es.mu.Lock()
	defer es.mu.Unlock()
	if es.pending == nil {
		es.pending = map[string]bool{}
	}
	for _, id := range todo {
		es.pending[id] = true
	}
	if len(es.pending) > 0 && !es.running {
		es.running = true
		go a.epWorker(c)
	}
	return len(es.pending)
}

func (a *App) epWorker(c metaConf) {
	es := &a.eps
	n := 0
	for {
		es.mu.Lock()
		var batch []string
		for id := range es.pending {
			batch = append(batch, id)
			if len(batch) == 4 {
				break
			}
		}
		if len(batch) == 0 {
			es.running = false
			snap := make(map[string]epOff, len(es.m))
			for k, v := range es.m {
				snap[k] = v
			}
			es.mu.Unlock()
			if n > 0 {
				a.save("episodes.json", snap)
			}
			return
		}
		es.mu.Unlock()
		res := make([]epOff, len(batch))
		var wg sync.WaitGroup
		for i, id := range batch {
			wg.Add(1)
			go func() { defer wg.Done(); res[i] = epFetch(id, c) }()
		}
		wg.Wait()
		es.mu.Lock()
		for i, id := range batch {
			delete(es.pending, id)
			if old, ok := es.m[id]; ok && res[i].Err != "" && len(old.Aired) > 0 {
				old.T = time.Now() // API gerade nicht erreichbar: alte Liste behalten
				es.m[id] = old
			} else {
				es.m[id] = res[i]
			}
		}
		n += len(batch)
		save := n%40 == 0
		es.mu.Unlock()
		if save {
			es.mu.Lock()
			snap := make(map[string]epOff, len(es.m))
			for k, v := range es.m {
				snap[k] = v
			}
			es.mu.Unlock()
			a.save("episodes.json", snap)
		}
		time.Sleep(250 * time.Millisecond) // API schonen
	}
}

func epFetch(id string, c metaConf) epOff {
	o := epOff{T: time.Now(), Aired: map[int]int{}, Src: "TMDB"}
	var err error
	if tv, ok := strings.CutPrefix(id, "tvdb:"); ok {
		if c.tvdb != "" && c.on["tvdb"] {
			o.Ended, err = tvdbAired(tv, c, o.Aired)
			o.Src = "TVDB"
		} else { // TVDB-ID über TMDB auflösen
			var j map[string]any
			if j, err = tmdbGet("find/"+url.PathEscape(tv), url.Values{"external_source": {"tvdb_id"}}, c.tmdb); err == nil {
				if r := arr(j["tv_results"]); len(r) > 0 {
					o.Ended, err = tmdbAired(fstr(mm(r[0])["id"]), c, o.Aired)
				} else {
					err = fmt.Errorf("bei TMDB nicht gefunden")
				}
			}
		}
	} else {
		o.Ended, err = tmdbAired(id, c, o.Aired)
	}
	if err != nil {
		o.Err = err.Error()
		log.Printf("Mediathek: Folgenliste %s: %v", id, err)
	}
	return o
}

// tmdbAired: Folgenzahl je Staffel bis zur zuletzt ausgestrahlten Folge.
func tmdbAired(id string, c metaConf, out map[int]int) (bool, error) {
	j, err := tmdbGet("tv/"+url.PathEscape(id), nil, c.tmdb)
	if err != nil {
		return false, err
	}
	last := mm(j["last_episode_to_air"])
	ls, _ := toInt(last["season_number"])
	le, _ := toInt(last["episode_number"])
	if len(last) == 0 {
		return false, nil // noch nichts ausgestrahlt
	}
	for _, x := range arr(j["seasons"]) {
		s := mm(x)
		sn, _ := toInt(s["season_number"])
		n, _ := toInt(s["episode_count"])
		switch {
		case sn == 0 || sn > ls:
		case sn == ls:
			out[sn] = le
		default:
			out[sn] = n
		}
	}
	st := fstr(j["status"])
	return st == "Ended" || st == "Canceled", nil
}

// tvdbAired: ausgestrahlte Folgen je Staffel (Standard-Reihenfolge).
func tvdbAired(id string, c metaConf, out map[int]int) (bool, error) {
	tok, err := tvdbToken(c.tvdb, false)
	if err != nil {
		return false, err
	}
	h := map[string]string{"Authorization": "Bearer " + tok}
	today, ended := time.Now().Format("2006-01-02"), false
	for page := 0; page < 20; page++ {
		j, err := httpJSON(fmt.Sprintf("%s/series/%s/episodes/default?page=%d", tvdbAPI, url.PathEscape(id), page), nil, h)
		if err != nil {
			return false, err
		}
		d := mm(j["data"])
		if page == 0 {
			ended = strings.EqualFold(fstr(mm(mm(d["series"])["status"])["name"]), "Ended")
		}
		for _, x := range arr(d["episodes"]) {
			e := mm(x)
			s, _ := toInt(e["seasonNumber"])
			n, _ := toInt(e["number"])
			if aired := fstr(e["aired"]); s > 0 && n > 0 && aired != "" && aired <= today {
				out[s] = max(out[s], n)
			}
		}
		if fstr(mm(j["links"])["next"]) == "" {
			break
		}
	}
	return ended, nil
}
