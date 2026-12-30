package main

import (
	"errors"
	"log"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Titel-Index: ordnet jedem Titel der Mediathek eine TMDB-/TVDB-ID zu, ohne etwas umzubenennen.
// Reihenfolge: Ordnername/Abgleich, NFO im Ordner, sonst strenge TMDB-Suche (Name und Jahr gleich, nur ein Treffer).
// Unsichere Titel behalten Vorschläge und erscheinen unter „Braucht dich“. Gespeichert in titles.json.

const (
	idRetry   = 14 * 24 * time.Hour // nicht gefundene Titel erneut suchen
	idNfoLook = 24 * time.Hour      // Titel ohne ID: NFO nachsehen
	idBatch   = 60                  // Suchen je Runde, danach sind Kalender und Filmreihen dran
)

type idEnt struct {
	ID    string     `json:"id,omitempty"`
	Src   string     `json:"src"` // nfo | suche | hand | offen
	T     int64      `json:"t"`   // letzte Suche
	N     int64      `json:"n,omitempty"`
	Cands []AutoCand `json:"cands,omitempty"`
}

type titleIndex struct {
	mu     sync.Mutex
	loaded bool
	m      map[string]idEnt // Kategorie/Ordner
	kick   chan struct{}
}

var reShowCut = regexp.MustCompile(`(?i)[ ._-]+(?:S\d{1,2}(?:E\d+)?|Staffel|Season|German|Complete|\d{3,4}p)(?:[ ._-].*)?$`)

func (a *App) idxLocked() map[string]idEnt {
	if !a.idx.loaded {
		a.idx.m = map[string]idEnt{}
		a.load("titles.json", &a.idx.m)
		if a.idx.m == nil {
			a.idx.m = map[string]idEnt{}
		}
		a.idx.loaded = true
	}
	return a.idx.m
}

func (a *App) idxGet(path string) idEnt {
	a.idx.mu.Lock()
	defer a.idx.mu.Unlock()
	return a.idxLocked()[path]
}

func (a *App) idxSet(path string, e idEnt) {
	a.idx.mu.Lock()
	defer a.idx.mu.Unlock()
	a.idxLocked()[path] = e
}

func (a *App) idxSave() {
	a.idx.mu.Lock()
	snap := make(map[string]idEnt, len(a.idxLocked()))
	for k, v := range a.idx.m {
		snap[k] = v
	}
	a.idx.mu.Unlock()
	a.save("titles.json", snap)
}

// titleID: ID aus Ordnername oder Abgleich, sonst aus dem Index.
func (a *App) titleID(cat, name string, items map[string]LibItem) string {
	if id := a.folderID(cat, name, items); id != "" {
		return id
	}
	return a.idxGet(cat + "/" + name).ID
}

// libTitles: alle Titel-Ordner, ID soweit bekannt.
func (a *App) libTitles() []LibItem {
	items := a.lmLoad().Items
	l := a.libFolders(nil)
	for i := range l {
		l[i].ID = a.titleID(l[i].Cat, l[i].Folder, items)
	}
	return l
}

// searchName liest Titel und Jahr auch aus Release-Namen ("Film.2020.German.1080p", "Serie S01 German").
func searchName(cat, folder string) (title, year string) {
	title, year, _ = parseLibFolder(folder)
	if year == "" {
		s := strings.TrimSpace(reLibTags.ReplaceAllString(folder, ""))
		if m := reRelYear.FindStringSubmatch(s); m != nil {
			title, year = m[1], m[2]
		} else {
			title = s
		}
	}
	if libKind(cat) != "movie" {
		title = reShowCut.ReplaceAllString(title, "")
	} else if year == "" {
		title, _ = titleYear(title)
	}
	return pretty(title), year
}

var foldUml = strings.NewReplacer("ä", "ae", "ö", "oe", "ü", "ue", "ß", "ss")

// idKey: Vergleichsschlüssel, „böse“ und „boese“ sind gleich.
func idKey(s string) string { return foldUml.Replace(skey(s)) }

// pickTitle: eindeutiger Treffer oder Vorschläge.
func pickTitle(kind, title, year string, res []M) (id string, cands []AutoCand) {
	key := idKey(title)
	exact, near := map[string]bool{}, map[string]bool{}
	nearID := ""
	var rest []AutoCand
	for _, r := range res {
		c := AutoCand{str(r["src"]), str(r["title"]), str(r["orig"]), str(r["year"]), str(r["kind"]), str(r["idval"]), str(r["id"])}
		if c.IDVal == "" || !hitFits(kind, c.Kind) {
			continue
		}
		if idKey(c.Title) != key && idKey(c.Orig) != key {
			rest = append(rest, c)
			continue
		}
		cands = append(cands, c)
		if year == "" || c.Year == year {
			exact[c.IDVal] = true
			id = c.IDVal
		} else if d := atoi(c.Year) - atoi(year); d >= -1 && d <= 1 { // Kinostart und Release liegen oft ein Jahr auseinander
			near[c.IDVal] = true
			nearID = c.IDVal
		}
	}
	if len(exact) == 0 && len(near) == 1 {
		id, exact = nearID, near
	}
	cands = append(cands, rest...)
	if len(cands) > 4 {
		cands = cands[:4]
	}
	// Filme ohne Jahr sind nie sicher (Neuverfilmungen)
	if len(exact) != 1 || kind == "movie" && year == "" {
		return "", cands
	}
	return id, nil
}

var reUml = regexp.MustCompile(`(?i)(^|[^aeq])(ue)|(ae|oe)`)

// withUml macht aus „traegt“ wieder „trägt“; „neue“ und „Quelle“ bleiben.
func withUml(s string) string {
	return reUml.ReplaceAllStringFunc(s, func(m string) string {
		p := ""
		if r := []rune(m); len(r) == 3 {
			p, m = string(r[0]), string(r[1:])
		}
		v := map[string]string{"ae": "ä", "oe": "ö", "ue": "ü"}[strings.ToLower(m)]
		if m[0] < 'a' {
			v = strings.ToUpper(v)
		}
		return p + v
	})
}

// searchTitle sucht mit Jahr, dann mit Umlauten, dann ohne Jahr.
func searchTitle(title, kind, year string, c metaConf) (res []M, err error) {
	names := []string{title}
	if u := withUml(title); u != title {
		names = append(names, u)
	}
	years := []string{year}
	if year != "" {
		years = append(years, "")
	}
	for i, y := range years {
		for j, n := range names {
			if i+j > 0 {
				time.Sleep(120 * time.Millisecond)
			}
			if res, err = sTMDB(n, kind, y, c); err != nil || len(res) > 0 {
				return
			}
		}
	}
	return
}

// idScan ergänzt fehlende IDs; liefert, ob noch Titel offen sind.
func (a *App) idScan() bool {
	c := a.metaConf()
	canSearch := c.tmdb != "" && c.on["tmdb"]
	items := a.lmLoad().Items
	live, n, more, changed := map[string]bool{}, 0, false, false
	list := a.libFolders(nil)
	for _, it := range list {
		live[it.Path] = true
		if a.folderID(it.Cat, it.Folder, items) != "" {
			continue
		}
		e := a.idxGet(it.Path)
		if e.ID != "" {
			continue
		}
		now := time.Now()
		if now.Sub(time.Unix(e.N, 0)) > idNfoLook {
			e.N, changed = now.Unix(), true
			if id := a.nfoID(it.Cat, it.Folder); id != "" {
				a.idxSet(it.Path, idEnt{ID: id, Src: "nfo", T: e.T, N: e.N})
				continue
			}
			if e.Src == "" {
				e.Src = "offen"
			}
			a.idxSet(it.Path, e)
		}
		if !canSearch || now.Sub(time.Unix(e.T, 0)) < idRetry {
			continue
		}
		if n >= idBatch {
			more = true
			continue
		}
		n++
		kind := libKind(it.Cat)
		if kind != "movie" {
			kind = "tv"
		}
		title, year := searchName(it.Cat, it.Folder)
		res, err := searchTitle(title, kind, year, c)
		if err != nil {
			log.Printf("Titel-Index: %s: %v", it.Path, err)
			var perm errPerm
			if errors.As(err, &perm) {
				break
			}
			time.Sleep(2 * time.Second)
			continue
		}
		e.T, e.Src, changed = now.Unix(), "offen", true
		if e.ID, e.Cands = pickTitle(kind, title, year, res); e.ID != "" {
			e.Src = "suche"
		}
		if a.idxGet(it.Path).ID == "" { // inzwischen von Hand gesetzt?
			a.idxSet(it.Path, e)
		}
		time.Sleep(150 * time.Millisecond)
	}
	if len(list) > 0 { // leer = Ziel gerade nicht eingehängt
		a.idx.mu.Lock()
		for k := range a.idxLocked() {
			if cat, _, _ := strings.Cut(k, "/"); !live[k] && exists(a.target+"/"+cat) {
				delete(a.idx.m, k)
				changed = true
			}
		}
		a.idx.mu.Unlock()
	}
	if changed {
		a.idxSave()
	}
	return more
}

// indexLoop hält Titel-Index, Kalender, Filmreihen und Aufgabenzahl aktuell.
func (a *App) indexLoop() {
	time.Sleep(15 * time.Second)
	for {
		if len(a.libFolders(nil)) > 0 {
			more := a.idScan()
			more = a.calRefresh() || more
			more = a.collRefresh() || more
			a.tasks()
			if more {
				time.Sleep(time.Second)
				continue
			}
		}
		select {
		case <-a.idx.kick:
			time.Sleep(time.Second)
		case <-time.After(5 * time.Minute):
		}
	}
}

func (a *App) idxKick() {
	select {
	case a.idx.kick <- struct{}{}:
	default:
	}
}

// ---------- Ausgeblendetes (Kalender, Filmreihen, Aufgaben) ----------

var hideMu sync.Mutex

func (a *App) hidden() map[string]bool {
	hideMu.Lock()
	defer hideMu.Unlock()
	m := map[string]bool{}
	a.load("hidden.json", &m)
	return m
}

func (a *App) titleRoutes(get, post func(string, http.HandlerFunc)) {
	post("/api/hide", func(w http.ResponseWriter, r *http.Request) {
		b := body(r)
		k := str(b["key"])
		if k == "" || len(k) > 600 {
			js(w, 400, M{"error": "Nichts zum Ausblenden angegeben."})
			return
		}
		hideMu.Lock()
		m := map[string]bool{}
		a.load("hidden.json", &m)
		if b["on"] == false {
			delete(m, k)
		} else {
			m[k] = true
		}
		a.save("hidden.json", m)
		hideMu.Unlock()
		js(w, 200, M{"ok": true})
	})
	// ID nur merken, Ordner bleibt wie er ist
	post("/api/library/id", func(w http.ResponseWriter, r *http.Request) {
		b := body(r)
		cat, name, id := str(b["cat"]), str(b["name"]), idNorm(str(b["id"]))
		if _, err := a.libPath(cat, name); err != nil {
			js(w, 400, M{"error": err.Error()})
			return
		}
		if id == "" {
			js(w, 400, M{"error": "Ungültige ID. Erlaubt sind z. B. 12609 oder tvdb:81189."})
			return
		}
		a.idxSet(cat+"/"+name, idEnt{ID: id, Src: "hand", T: time.Now().Unix()})
		a.idxSave()
		a.idxKick()
		js(w, 200, M{"ok": true})
	})
	get("/api/calendar", func(w http.ResponseWriter, r *http.Request) { js(w, 200, a.calendar()) })
	get("/api/collections", func(w http.ResponseWriter, r *http.Request) { js(w, 200, a.collections()) })
	get("/api/tasks", func(w http.ResponseWriter, r *http.Request) { js(w, 200, a.tasks()) })
	post("/api/collections/jellyfin", func(w http.ResponseWriter, r *http.Request) {
		id, _ := toInt(body(r)["id"])
		out, err := a.collJellyfin(id)
		if err != nil {
			js(w, 400, M{"error": err.Error()})
			return
		}
		js(w, 200, out)
	})
}
