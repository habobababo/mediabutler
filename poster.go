package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// Poster und Detailansicht der Mediathek.
// Poster kommen zuerst aus dem Ordner selbst (poster.jpg, folder.jpg, cover.jpg, <Name>-poster.jpg, wie Jellyfin sie ablegt),
// sonst mit TMDB-/TVDB-ID von der API; die geladenen Bilder liegen in DATA_DIR/posters.

var (
	rePoster  = regexp.MustCompile(`(?i)^(?:poster|folder|cover|.+-poster)\.(?:jpe?g|png|webp)$`)
	tmdbImg   = strings.TrimRight(env("TMDB_IMG", "https://image.tmdb.org/t/p/w342"), "/")
	imgClient = &http.Client{Timeout: 20 * time.Second}
)

const posterRetry = 3 * 24 * time.Hour

type posterJob struct{ kind, id string }

type posterQueue struct {
	mu      sync.Mutex
	pending map[string]posterJob
	running bool
}

func posterKey(kind, id string) string { return kind + "-" + strings.ReplaceAll(id, ":", "_") }

func (a *App) posterDir() string { return filepath.Join(a.Store.dir, "posters") }

func (a *App) posterCache(kind, id string) string {
	return filepath.Join(a.posterDir(), posterKey(kind, id)+".jpg")
}

// localPoster sucht ein Bild direkt im Titel-Ordner.
func localPoster(dir string) string {
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if !e.IsDir() && rePoster.MatchString(e.Name()) {
			return filepath.Join(dir, e.Name())
		}
	}
	return ""
}

// folderID: ID aus dem Ordnernamen, sonst aus dem Bibliothek-Abgleich.
func (a *App) folderID(cat, name string, items map[string]LibItem) string {
	if _, _, id := parseLibFolder(name); id != "" {
		return id
	}
	if items == nil {
		items = a.lmLoad().Items
	}
	if it, ok := items[cat+"/"+name]; ok {
		return firstNonEmpty(it.ID, idNorm(it.PID))
	}
	return ""
}

func posterKind(cat string) string {
	if libKind(cat) == "movie" {
		return "movie"
	}
	return "tv"
}

// posterFetchLater reiht fehlende Poster ein; liefert die Zahl der offenen.
func (a *App) posterFetchLater(jobs []posterJob) int {
	c := a.metaConf()
	canTMDB, canTVDB := c.tmdb != "" && c.on["tmdb"], c.tvdb != "" && c.on["tvdb"]
	q := &a.posters
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.pending == nil {
		q.pending = map[string]posterJob{}
	}
	for _, j := range jobs {
		if !canTMDB && !(canTVDB && strings.HasPrefix(j.id, "tvdb:")) {
			continue
		}
		f := a.posterCache(j.kind, j.id)
		if exists(f) {
			continue
		}
		if st, err := os.Stat(f + ".none"); err == nil && time.Since(st.ModTime()) < posterRetry {
			continue
		}
		q.pending[posterKey(j.kind, j.id)] = j
	}
	if len(q.pending) > 0 && !q.running {
		q.running = true
		go a.posterWorker(c)
	}
	return len(q.pending)
}

func (a *App) posterWorker(c metaConf) {
	q := &a.posters
	os.MkdirAll(a.posterDir(), 0o755)
	for {
		q.mu.Lock()
		var batch []posterJob
		for k, j := range q.pending {
			batch = append(batch, j)
			delete(q.pending, k)
			if len(batch) == 4 {
				break
			}
		}
		if len(batch) == 0 {
			q.running = false
			q.mu.Unlock()
			return
		}
		q.mu.Unlock()
		var wg sync.WaitGroup
		for _, j := range batch {
			wg.Add(1)
			go func() {
				defer wg.Done()
				f := a.posterCache(j.kind, j.id)
				if err := posterFetch(j, c, f); err != nil {
					os.WriteFile(f+".none", []byte(err.Error()), 0o644)
					log.Printf("Mediathek: Poster %s %s: %v", j.kind, j.id, err)
				} else {
					os.Remove(f + ".none")
				}
			}()
		}
		wg.Wait()
		time.Sleep(200 * time.Millisecond)
	}
}

func posterFetch(j posterJob, c metaConf, dst string) error {
	u, err := posterURL(j, c)
	if err != nil {
		return err
	}
	if u == "" {
		return errors.New("kein Poster vorhanden")
	}
	req, _ := http.NewRequest("GET", u, nil)
	req.Header.Set("User-Agent", "MediaButler")
	resp, err := imgClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("Fehler %d", resp.StatusCode)
	}
	tmp := dst + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, io.LimitReader(resp.Body, 10<<20))
	if e := f.Close(); err == nil {
		err = e
	}
	if err == nil {
		err = os.Rename(tmp, dst)
	}
	if err != nil {
		os.Remove(tmp)
	}
	return err
}

func posterURL(j posterJob, c metaConf) (string, error) {
	tmdbPath := func(v any) string {
		if p := fstr(v); p != "" {
			return tmdbImg + p
		}
		return ""
	}
	if tv, ok := strings.CutPrefix(j.id, "tvdb:"); ok {
		if c.tvdb != "" && c.on["tvdb"] {
			tok, err := tvdbToken(c.tvdb, false)
			if err != nil {
				return "", err
			}
			r, err := httpJSON(tvdbAPI+"/series/"+url.PathEscape(tv), nil, map[string]string{"Authorization": "Bearer " + tok})
			if err != nil {
				return "", err
			}
			return fstr(mm(r["data"])["image"]), nil
		}
		r, err := tmdbGet("find/"+url.PathEscape(tv), url.Values{"external_source": {"tvdb_id"}}, c.tmdb)
		if err != nil {
			return "", err
		}
		if l := arr(r["tv_results"]); len(l) > 0 {
			return tmdbPath(mm(l[0])["poster_path"]), nil
		}
		return "", nil
	}
	r, err := tmdbGet(j.kind+"/"+url.PathEscape(j.id), url.Values{"language": {"de-DE"}}, c.tmdb)
	if err != nil {
		return "", err
	}
	if u := tmdbPath(r["poster_path"]); u != "" {
		return u, nil
	}
	// kein deutsches Poster: ohne Sprache noch einmal
	if r, err = tmdbGet(j.kind+"/"+url.PathEscape(j.id), nil, c.tmdb); err == nil {
		return tmdbPath(r["poster_path"]), nil
	}
	return "", err
}

// ---------- Detailansicht ----------

type detailCache struct {
	mu sync.Mutex
	m  map[string]struct {
		t time.Time
		n nfoInfo
	}
}

func (a *App) details(id string, movie bool) nfoInfo {
	k := fmt.Sprint(id, movie)
	dc := &a.detail
	dc.mu.Lock()
	if e, ok := dc.m[k]; ok && time.Since(e.t) < 24*time.Hour {
		dc.mu.Unlock()
		return e.n
	}
	dc.mu.Unlock()
	n := a.nfoDetails(id, movie)
	dc.mu.Lock()
	if dc.m == nil {
		dc.m = map[string]struct {
			t time.Time
			n nfoInfo
		}{}
	}
	dc.m[k] = struct {
		t time.Time
		n nfoInfo
	}{time.Now(), n}
	dc.mu.Unlock()
	return n
}

// seasonDetail: je Staffel vorhandene, erwartete und fehlende Folgen.
func seasonDetail(have epHave, off *epOff) []M {
	set := map[int]bool{}
	for s, e := range have {
		if len(e) > 0 {
			set[s] = true
		}
	}
	official := off != nil && len(off.Aired) > 0
	if official {
		for s, n := range off.Aired {
			if s > 0 && n > 0 {
				set[s] = true
			}
		}
	} else { // ohne Liste: fehlende Staffeln zwischen 1 und der höchsten
		maxS := 0
		for s := range set {
			maxS = max(maxS, s)
		}
		for s := 1; s < maxS; s++ {
			set[s] = true
		}
	}
	seasons := make([]int, 0, len(set))
	for s := range set {
		seasons = append(seasons, s)
	}
	sort.Ints(seasons)
	out := []M{}
	for _, s := range seasons {
		hv := []int{}
		top := 0
		for e := range have[s] {
			hv = append(hv, e)
			top = max(top, e)
		}
		sort.Ints(hv)
		aired := 0
		if official {
			aired = off.Aired[s]
		}
		want := max(aired, top)
		if !official && s == 0 {
			want = 0
		}
		miss := []int{}
		if s > 0 {
			limit := top
			if official {
				limit = aired
			}
			for e := 1; e <= limit; e++ {
				if !have[s][e] {
					miss = append(miss, e)
				}
			}
		}
		out = append(out, M{"s": s, "have": hv, "aired": aired, "total": want, "missing": miss})
	}
	return out
}

func (a *App) libItem(cat, name string) (M, error) {
	dir, err := a.libPath(cat, name)
	if err != nil {
		return nil, err
	}
	id := a.folderID(cat, name, nil)
	movie := libKind(cat) == "movie"
	have := epHave{}
	files := []M{}
	var size int64
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.HasPrefix(d.Name(), ".") {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(dir, p)
		f := M{"path": filepath.ToSlash(rel), "size": info.Size()}
		size += info.Size()
		if ext := lowerExt(d.Name()); videoExt[ext] && !subExt[ext] {
			f["video"] = true
			if s, l, ok := epFromName(d.Name()); ok && !movie {
				have.add(s, l)
				f["s"], f["e"] = s, l
			}
		}
		if len(files) < 3000 {
			files = append(files, f)
		}
		return nil
	})
	sort.Slice(files, func(i, j int) bool { return natLess(files[i]["path"].(string), files[j]["path"].(string)) })
	out := M{"cat": cat, "name": name, "id": id, "files": files, "size": size, "movie": movie}
	title, year, _ := parseLibFolder(name)
	out["title"], out["year"] = title, year
	out["poster"] = localPoster(dir) != "" || (id != "" && exists(a.posterCache(posterKind(cat), id)))
	var off *epOff
	if id != "" {
		if o := a.epGet(id); o != nil && o.Err == "" {
			off = o
		}
		c := a.metaConf()
		if (c.tmdb != "" && c.on["tmdb"]) || (strings.HasPrefix(id, "tvdb:") && c.tvdb != "" && c.on["tvdb"]) {
			n := a.details(id, movie)
			out["info"] = M{"title": n.Title, "orig": n.Orig, "year": n.Year, "plot": n.Plot, "genres": n.Genres, "rating": n.Rating, "runtime": n.Runtime}
		}
	}
	if len(have) > 0 || off != nil {
		out["seasons"] = seasonDetail(have, off)
		if g := epGaps(have, off); g != nil {
			out["eps"] = g
		}
	}
	return out, nil
}

func globEsc(s string) string {
	return strings.NewReplacer(`\`, `\\`, "[", `\[`, "*", `\*`, "?", `\?`).Replace(s)
}

func (a *App) posterRoutes(get, post func(string, http.HandlerFunc)) {
	get("/api/library/poster", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		cat, name := q.Get("cat"), q.Get("name")
		dir, err := a.libPath(cat, name)
		if err != nil {
			http.Error(w, err.Error(), 404)
			return
		}
		p := localPoster(dir)
		if p == "" && posterKind(cat) == "movie" { // Film in einem Unterordner
			if subs, _ := filepath.Glob(filepath.Join(globEsc(dir), "*", "poster.jpg")); len(subs) > 0 {
				p = subs[0]
			}
		}
		if p == "" {
			if id := a.folderID(cat, name, nil); id != "" {
				p = a.posterCache(posterKind(cat), id)
			}
		}
		f, err := os.Open(p)
		if p == "" || err != nil {
			http.Error(w, "Kein Poster", 404)
			return
		}
		defer f.Close()
		st, _ := f.Stat()
		w.Header().Set("Cache-Control", "private, no-cache")
		http.ServeContent(w, r, filepath.Base(p), st.ModTime(), f)
	})
	get("/api/library/names", func(w http.ResponseWriter, r *http.Request) { // für die Suche: nur Namen, ohne Zählen
		out := []M{}
		for _, c := range a.libCats() {
			ents, _ := os.ReadDir(filepath.Join(a.target, c.Name))
			for _, e := range ents {
				if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
					out = append(out, M{"cat": c.Name, "name": e.Name()})
				}
			}
		}
		js(w, 200, M{"items": out})
	})
	get("/api/library/item", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		out, err := a.libItem(q.Get("cat"), q.Get("name"))
		if err != nil {
			js(w, 400, M{"error": err.Error()})
			return
		}
		js(w, 200, out)
	})
}
