package main

// check.go: Abgleich für das Browser-Plugin. Das Plugin schickt Titel bzw. Release-Namen,
// die es auf einer Seite gefunden hat; die Antwort sagt je Titel, ob er schon in der Mediathek ist.

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

var (
	reCkSeason = regexp.MustCompile(`(?i)(?:^|[\s._\-\[(])(?:s(\d{1,2})|staffel[\s._]*(\d{1,2})|season[\s._]*(\d{1,2}))(?:$|[\s._\-\])])`)
	reCkRes    = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])(?:(2160|1080|720|576|480)[pi]|(4k|uhd))(?:[^a-z0-9]|$)`)
)

// resOf: höchste Auflösung im Namen (2160, 1080 …), 0 = unbekannt.
func resOf(s string) int {
	best := 0
	for _, m := range reCkRes.FindAllStringSubmatch(s, -1) {
		r := 2160
		if m[1] != "" {
			r = atoi(m[1])
		}
		if r > best {
			best = r
		}
	}
	return best
}

type ckFolder struct {
	t    time.Time
	res  int // höchste Auflösung der Videos laut Dateiname
	have epHave
}

type ckIndex struct {
	mu      sync.Mutex
	t       time.Time
	byKey   map[string][]LibItem
	folders map[string]*ckFolder
}

var ckIdx = ckIndex{folders: map[string]*ckFolder{}}

func ckKey(title string) string { return cmpKey(skey(title)) }

// index: Ordner der Mediathek nach Vergleichsschlüssel, 2 Minuten zwischengespeichert.
func (a *App) ckLookup(key string) []LibItem {
	ckIdx.mu.Lock()
	defer ckIdx.mu.Unlock()
	if ckIdx.byKey == nil || time.Since(ckIdx.t) > 2*time.Minute {
		m := map[string][]LibItem{}
		for _, it := range a.libFolders(nil) {
			k := ckKey(it.Title)
			m[k] = append(m[k], it)
		}
		ckIdx.byKey, ckIdx.t = m, time.Now()
	}
	return ckIdx.byKey[key]
}

// ckScan: Auflösung und Folgen eines Ordners, 10 Minuten zwischengespeichert.
func (a *App) ckScan(it LibItem) *ckFolder {
	ckIdx.mu.Lock()
	f := ckIdx.folders[it.Path]
	ckIdx.mu.Unlock()
	if f != nil && time.Since(f.t) < 10*time.Minute {
		return f
	}
	f = &ckFolder{t: time.Now(), have: epHave{}}
	root := filepath.Join(a.target, it.Cat, it.Folder)
	_ = filepath.WalkDir(root, func(fp string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		n := d.Name()
		ext := lowerExt(n)
		if !videoExt[ext] || subExt[ext] || reSample.MatchString(n) {
			return nil
		}
		if r := resOf(n); r > f.res {
			f.res = r
		}
		if it.Cat != "Filme" {
			if s, l, ok := epFromName(n); ok {
				f.have.add(s, l)
			}
		}
		return nil
	})
	ckIdx.mu.Lock()
	ckIdx.folders[it.Path] = f
	ckIdx.mu.Unlock()
	return f
}

type ckResult struct {
	Q    string `json:"q"`
	St   string `json:"st"`             // have | better | part | missing | "" (kein Titel erkannt)
	Name string `json:"name,omitempty"` // Kategorie/Ordner des Treffers
	Info string `json:"info,omitempty"`
}

// ckPick: passenden Ordner wählen; series = nur Serien/Anime/Dokus, sonst Filme bevorzugt.
func ckPick(items []LibItem, year string, series bool) *LibItem {
	var best *LibItem
	score := -1
	for i := range items {
		it := &items[i]
		if series && it.Cat == "Filme" {
			continue
		}
		if !yearsOK(year, it.Year, false) {
			continue
		}
		s := 0
		if year != "" && it.Year == year {
			s += 2
		}
		if (it.Cat == "Filme") != series {
			s++
		}
		if s > score {
			best, score = it, s
		}
	}
	return best
}

func (a *App) checkTitle(q string) ckResult {
	res := ckResult{Q: q}
	s := strings.TrimSpace(q)
	if len([]rune(s)) < 2 || len(s) > 300 {
		return res
	}
	// einzelne Folge: S01E02, 1x02 …
	if ep := episode(s, false); ep != nil && ep.title != "" {
		k := ckKey(ep.title)
		if len(k) < 2 {
			return res
		}
		it := ckPick(a.ckLookup(k), ep.year, true)
		if it == nil {
			res.St = "missing"
			return res
		}
		res.Name = it.Path
		have := a.ckScan(*it).have
		var miss []string
		for _, e := range ep.eps {
			if !have[ep.season][e] {
				miss = append(miss, fmt.Sprintf("S%02dE%02d", ep.season, e))
			}
		}
		if len(miss) == 0 {
			res.St, res.Info = "have", fmt.Sprintf("Folge vorhanden (%s)", it.Folder)
		} else {
			res.St, res.Info = "part", fmt.Sprintf("Serie vorhanden, %s fehlt", strings.Join(miss, ", "))
		}
		return res
	}
	// ganze Staffel: S02, Staffel 2, Season 2
	if m := reCkSeason.FindStringSubmatchIndex(s); m != nil {
		var season int
		for g := 1; g <= 3; g++ {
			if m[2*g] >= 0 {
				season = atoi(s[m[2*g]:m[2*g+1]])
			}
		}
		title, year := titleYear(s[:m[0]])
		k := ckKey(title)
		if len(k) >= 2 {
			it := ckPick(a.ckLookup(k), year, true)
			if it == nil {
				res.St = "missing"
				return res
			}
			res.Name = it.Path
			n := len(a.ckScan(*it).have[season])
			if n > 0 {
				res.St, res.Info = "have", fmt.Sprintf("Staffel %d vorhanden (%d Folgen)", season, n)
			} else {
				res.St, res.Info = "part", fmt.Sprintf("Serie vorhanden, Staffel %d fehlt", season)
			}
			return res
		}
	}
	// Film (oder Serie als Ganzes)
	title, year := titleYear(s)
	k := ckKey(title)
	if len(k) < 2 {
		return res
	}
	items := a.ckLookup(k)
	it := ckPick(items, year, false)
	if it == nil {
		it = ckPick(items, year, true)
	}
	if it == nil {
		res.St = "missing"
		return res
	}
	res.Name, res.St = it.Path, "have"
	res.Info = "vorhanden: " + it.Cat + "/" + it.Folder
	if it.Cat == "Filme" {
		if want := resOf(s); want > 0 {
			if have := a.ckScan(*it).res; have > 0 && have < want {
				res.St = "better"
				res.Info = fmt.Sprintf("vorhanden in %dp, hier %dp", have, want)
			} else if have > 0 {
				res.Info += fmt.Sprintf(" (%dp)", have)
			}
		}
	}
	return res
}

func (a *App) checkRoutes(get, post func(string, http.HandlerFunc)) {
	post("/api/library/check", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Titles []string `json:"titles"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in); err != nil {
			js(w, 400, M{"error": "Ungültige Anfrage"})
			return
		}
		if len(in.Titles) > 500 {
			in.Titles = in.Titles[:500]
		}
		out := make([]ckResult, 0, len(in.Titles))
		for _, t := range in.Titles {
			out = append(out, a.checkTitle(t))
		}
		js(w, 200, M{"items": out})
	})
}
