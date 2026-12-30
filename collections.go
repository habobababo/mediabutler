package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

// Filmreihen (TMDB-Collections): welche Teile einer angefangenen Reihe fehlen. Cache: collections.json.
// Auf Knopfdruck entstehen passende Sammlungen in Jellyfin, vorhandene werden nur ergänzt.

const collBatch = 80

type collMovie struct {
	T    int64 `json:"t"`
	Coll int   `json:"c,omitempty"`
}

type collPart struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Date   string `json:"date"`
	Poster string `json:"poster"`
}

type collInfo struct {
	T     int64      `json:"t"`
	Name  string     `json:"name"`
	Parts []collPart `json:"parts"`
}

type collFile struct {
	Movies map[string]collMovie `json:"movies"`
	Colls  map[int]collInfo     `json:"colls"`
}

type collStore struct {
	mu     sync.Mutex
	loaded bool
	f      collFile
}

func (a *App) collSnap() collFile {
	a.coll.mu.Lock()
	defer a.coll.mu.Unlock()
	f := &a.coll.f
	if !a.coll.loaded {
		a.load("collections.json", f)
		if f.Movies == nil {
			f.Movies = map[string]collMovie{}
		}
		if f.Colls == nil {
			f.Colls = map[int]collInfo{}
		}
		a.coll.loaded = true
	}
	out := collFile{make(map[string]collMovie, len(f.Movies)), make(map[int]collInfo, len(f.Colls))}
	for k, v := range f.Movies {
		out.Movies[k] = v
	}
	for k, v := range f.Colls {
		out.Colls[k] = v
	}
	return out
}

func olderThan(t int64, days int) bool {
	return time.Since(time.Unix(t, 0)) > time.Duration(days)*24*time.Hour
}

func (a *App) collRefresh() bool {
	c := a.metaConf()
	if c.tmdb == "" || !c.on["tmdb"] {
		return false
	}
	f, n, more := a.collSnap(), 0, false
	live, need := map[string]bool{}, map[int]bool{}
	for _, it := range a.libTitles() {
		if libKind(it.Cat) != "movie" || it.ID == "" || strings.HasPrefix(it.ID, "tvdb:") || live[it.ID] {
			continue
		}
		live[it.ID] = true
		m, ok := f.Movies[it.ID]
		if !ok || olderThan(m.T, 60) {
			if n >= collBatch {
				more = true
				continue
			}
			n++
			j, err := tmdbGet("movie/"+url.PathEscape(it.ID), url.Values{"language": {"de-DE"}}, c.tmdb)
			if err != nil {
				log.Printf("Filmreihen: %s (%s): %v", it.Path, it.ID, err)
				if !strings.Contains(err.Error(), "404") { // 404: ID gibt es nicht mehr, nicht ständig fragen
					continue
				}
			}
			m = collMovie{T: time.Now().Unix()}
			m.Coll, _ = toInt(mm(j["belongs_to_collection"])["id"])
			a.coll.mu.Lock()
			a.coll.f.Movies[it.ID] = m
			a.coll.mu.Unlock()
			time.Sleep(120 * time.Millisecond)
		}
		if m.Coll > 0 {
			need[m.Coll] = true
		}
	}
	for id := range need {
		if old, ok := f.Colls[id]; ok && !olderThan(old.T, 7) {
			continue
		}
		if n >= collBatch*2 {
			more = true
			break
		}
		n++
		j, err := tmdbGet(fmt.Sprintf("collection/%d", id), url.Values{"language": {"de-DE"}}, c.tmdb)
		if err != nil {
			log.Printf("Filmreihen: Reihe %d: %v", id, err)
			continue
		}
		x := collInfo{T: time.Now().Unix(), Name: fstr(j["name"])}
		for _, p := range arr(j["parts"]) {
			q := mm(p)
			x.Parts = append(x.Parts, collPart{fstr(q["id"]), fstr(q["title"]), fstr(q["release_date"]), fstr(q["poster_path"])})
		}
		sort.SliceStable(x.Parts, func(i, j int) bool { // ohne Termin ans Ende
			a, b := x.Parts[i].Date, x.Parts[j].Date
			return a != "" && (b == "" || a < b)
		})
		a.coll.mu.Lock()
		a.coll.f.Colls[id] = x
		a.coll.mu.Unlock()
		time.Sleep(120 * time.Millisecond)
	}
	if n > 0 {
		a.save("collections.json", a.collSnap())
	}
	return more
}

func (a *App) collections() M {
	f, hid, today := a.collSnap(), a.hidden(), calDay(0)
	own, open, noID, seen := map[string]LibItem{}, 0, 0, map[int]bool{}
	for _, it := range a.libTitles() {
		if libKind(it.Cat) != "movie" {
			continue
		}
		if it.ID == "" {
			noID++
			continue
		}
		if _, dup := own[it.ID]; dup {
			continue
		}
		own[it.ID] = it
		if m, ok := f.Movies[it.ID]; !ok {
			open++
		} else if m.Coll > 0 {
			seen[m.Coll] = true
		}
	}
	out := []M{}
	for id := range seen {
		c, ok := f.Colls[id]
		if !ok || len(c.Parts) < 2 {
			continue
		}
		parts, have, miss := []M{}, 0, 0
		for _, p := range c.Parts {
			st := "fehlt"
			x := M{"id": p.ID, "title": p.Title, "date": p.Date, "poster": p.Poster}
			if it, ok := own[p.ID]; ok {
				st = "da"
				x["cat"], x["name"] = it.Cat, it.Folder
				have++
			} else if p.Date == "" || p.Date > today {
				st = "kommt"
			} else {
				miss++
			}
			x["st"] = st
			parts = append(parts, x)
		}
		out = append(out, M{"id": id, "name": c.Name, "parts": parts, "have": have, "miss": miss, "hid": hid[fmt.Sprintf("coll:%d", id)]})
	}
	sort.Slice(out, func(i, j int) bool {
		return strings.ToLower(out[i]["name"].(string)) < strings.ToLower(out[j]["name"].(string))
	})
	c := a.cfg()
	return M{"items": out, "open": open, "noid": noID, "jellyfin": c.JfURL != "" && c.JfKey != ""}
}

func jfGet(base, path, key string, v any) error {
	req, err := http.NewRequest("GET", strings.TrimRight(strings.TrimSpace(base), "/")+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-Emby-Token", key)
	req.Header.Set("Authorization", fmt.Sprintf(`MediaBrowser Token="%s"`, key))
	resp, err := (&http.Client{Timeout: 60 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(v)
}

// collJellyfin legt Sammlungen für eine Reihe (only) oder alle Reihen mit mindestens zwei Filmen an.
func (a *App) collJellyfin(only int) (M, error) {
	c := a.cfg()
	if c.JfURL == "" || c.JfKey == "" {
		return nil, errors.New("Jellyfin-Adresse oder API-Key fehlt (Einstellungen › Verarbeitung).")
	}
	type item struct {
		ID, Name    string
		ProviderIds map[string]string
	}
	var movies, sets struct{ Items []item }
	if err := jfGet(c.JfURL, "/Items?Recursive=true&IncludeItemTypes=Movie&Fields=ProviderIds", c.JfKey, &movies); err != nil {
		return nil, fmt.Errorf("Jellyfin: %v", err)
	}
	if err := jfGet(c.JfURL, "/Items?Recursive=true&IncludeItemTypes=BoxSet&Fields=ProviderIds", c.JfKey, &sets); err != nil {
		return nil, fmt.Errorf("Jellyfin: %v", err)
	}
	prov := func(i item, k string) string {
		for n, v := range i.ProviderIds {
			if strings.EqualFold(n, k) {
				return v
			}
		}
		return ""
	}
	byID := map[string][]string{}
	for _, m := range movies.Items {
		if t := prov(m, "Tmdb"); t != "" {
			byID[t] = append(byID[t], m.ID)
		}
	}
	made, added, fails := 0, 0, []string{}
	for _, x := range a.collections()["items"].([]M) {
		id, name := x["id"].(int), x["name"].(string)
		if only > 0 && id != only || only == 0 && x["hid"] == true {
			continue
		}
		var ids []string
		films := 0
		for _, p := range x["parts"].([]M) {
			if l := byID[p["id"].(string)]; p["st"] == "da" && len(l) > 0 {
				ids = append(ids, l...)
				films++
			}
		}
		if films < 2 {
			if only > 0 {
				return nil, errors.New("In Jellyfin sind weniger als zwei Filme dieser Reihe mit TMDB-ID vorhanden.")
			}
			continue
		}
		set := ""
		for _, s := range sets.Items {
			if prov(s, "Tmdb") == fmt.Sprint(id) || strings.EqualFold(strings.TrimSpace(s.Name), name) {
				set = s.ID
				break
			}
		}
		q := url.Values{"ids": {strings.Join(ids, ",")}}
		path := "/Collections/" + url.PathEscape(set) + "/Items?" + q.Encode()
		if set == "" {
			q.Set("name", name)
			path = "/Collections?" + q.Encode()
		}
		if _, err := jfDo(c.JfURL, path, nil, c.JfKey, ""); err != nil {
			fails = append(fails, name+": "+err.Error())
		} else if set == "" {
			made++
		} else {
			added++
		}
	}
	return M{"made": made, "added": added, "failed": fails}, nil
}
