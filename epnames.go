package main

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
)

// Folgentitel aus TMDB/TVDB: beim Kopieren automatisch in den Dateinamen ("Serie (2003) S01E02 - Titel - 1080p.mkv"),
// in der Mediathek und im Dateimanager auf Knopfdruck mit Vorschau. Dazu je Folge eine NFO für Jellyfin.

const epTitleTTL = time.Hour

type epMeta struct {
	Title, Plot, Aired, Rating, ID string
	Runtime                        int
}

type seasonEntry struct {
	t   time.Time
	eps map[int]epMeta
	src string
	err error
}

type seasonCache struct {
	mu sync.Mutex
	m  map[string]seasonEntry
}

var (
	reGenericEp = regexp.MustCompile(`(?i)^(?:episode|folge|ep\.?|tba|tbd)\s*\d*\.?$`)
	reEpTok     = regexp.MustCompile(`^(.*? S\d{2,}E\d{2,}(?:-E\d{2,})*)(.*)$`)
)

// epTitle: "Episode 5" und Ähnliches ist kein Titel.
func epTitle(s string) string {
	s = strings.TrimSpace(collapseWS(s))
	if reGenericEp.MatchString(s) {
		return ""
	}
	return s
}

// seasonEps liefert die Folgen einer Staffel (deutsch, sonst englisch). fresh umgeht den Zwischenspeicher.
func (a *App) seasonEps(id string, season int, fresh bool) (map[int]epMeta, string, error) {
	k := fmt.Sprintf("%s|%d", id, season)
	sc := &a.seasons
	sc.mu.Lock()
	e, ok := sc.m[k]
	sc.mu.Unlock()
	ttl := epTitleTTL
	if e.err != nil {
		ttl = 2 * time.Minute
	}
	if ok && !fresh && time.Since(e.t) < ttl {
		return e.eps, e.src, e.err
	}
	e = seasonEntry{t: time.Now()}
	e.eps, e.src, e.err = fetchSeason(id, season, a.metaConf())
	sc.mu.Lock()
	if sc.m == nil {
		sc.m = map[string]seasonEntry{}
	}
	sc.m[k] = e
	sc.mu.Unlock()
	return e.eps, e.src, e.err
}

func fetchSeason(id string, season int, c metaConf) (map[int]epMeta, string, error) {
	canTMDB, canTVDB := c.tmdb != "" && c.on["tmdb"], c.tvdb != "" && c.on["tvdb"]
	if tv, ok := strings.CutPrefix(id, "tvdb:"); ok {
		if canTVDB {
			m, err := tvdbSeason(tv, season, c)
			return m, "TVDB", err
		}
		if !canTMDB {
			return nil, "", errors.New("kein API-Key für TVDB oder TMDB hinterlegt")
		}
		j, err := tmdbGet("find/"+url.PathEscape(tv), url.Values{"external_source": {"tvdb_id"}}, c.tmdb)
		if err != nil {
			return nil, "TMDB", err
		}
		r := arr(j["tv_results"])
		if len(r) == 0 {
			return nil, "TMDB", errors.New("bei TMDB nicht gefunden")
		}
		id = fstr(mm(r[0])["id"])
	} else if !canTMDB {
		return nil, "", errors.New("kein API-Key für TMDB hinterlegt")
	}
	m, err := tmdbSeason(id, season, c)
	return m, "TMDB", err
}

func tmdbSeason(id string, season int, c metaConf) (map[int]epMeta, error) {
	out := map[int]epMeta{}
	for _, lang := range []string{"de-DE", "en-US"} {
		j, err := tmdbGet(fmt.Sprintf("tv/%s/season/%d", url.PathEscape(id), season), url.Values{"language": {lang}}, c.tmdb)
		if err != nil {
			if lang == "en-US" {
				break // die deutschen Titel reichen
			}
			return nil, err
		}
		gaps := false
		for _, x := range arr(j["episodes"]) {
			e := mm(x)
			n, _ := toInt(e["episode_number"])
			o := out[n]
			o.Title, o.Plot = firstNonEmpty(o.Title, epTitle(fstr(e["name"]))), firstNonEmpty(o.Plot, fstr(e["overview"]))
			o.Aired, o.ID = fstr(e["air_date"]), fstr(e["id"])
			o.Runtime, _ = toInt(e["runtime"])
			if v, ok := e["vote_average"].(float64); ok && v > 0 {
				o.Rating = fmt.Sprintf("%.1f", v)
			}
			out[n] = o
			gaps = gaps || o.Title == "" || o.Plot == ""
		}
		if !gaps {
			break
		}
	}
	return out, nil
}

func tvdbSeason(id string, season int, c metaConf) (map[int]epMeta, error) {
	tok, err := tvdbToken(c.tvdb, false)
	if err != nil {
		return nil, err
	}
	h := map[string]string{"Authorization": "Bearer " + tok}
	out := map[int]epMeta{}
	var firstErr error
	got := false
	for _, lang := range []string{"/deu", "/eng", ""} { // "" = Originalsprache
		gaps := false
		for page := 0; page < 20; page++ {
			j, err := httpJSON(fmt.Sprintf("%s/series/%s/episodes/default%s?page=%d&season=%d", tvdbAPI, url.PathEscape(id), lang, page, season), nil, h)
			if err != nil { // Übersetzung kann fehlen
				if firstErr == nil {
					firstErr = err
				}
				gaps = true
				break
			}
			got = true
			for _, x := range arr(mm(j["data"])["episodes"]) {
				e := mm(x)
				s, _ := toInt(e["seasonNumber"])
				n, _ := toInt(e["number"])
				if s != season {
					continue
				}
				o := out[n]
				o.Title, o.Plot = firstNonEmpty(o.Title, epTitle(fstr(e["name"]))), firstNonEmpty(o.Plot, fstr(e["overview"]))
				o.Aired, o.ID = firstNonEmpty(fstr(e["aired"]), o.Aired), fstr(e["id"])
				o.Runtime, _ = toInt(e["runtime"])
				out[n] = o
				gaps = gaps || o.Title == "" || o.Plot == ""
			}
			if fstr(mm(j["links"])["next"]) == "" {
				break
			}
		}
		if !gaps && len(out) > 0 {
			break
		}
	}
	if !got {
		return nil, firstErr
	}
	return out, nil
}

// epJoinTitle: Titel für eine Datei mit einer oder mehreren Folgen, tauglich als Dateiname. "" wenn einer fehlt.
func epJoinTitle(m map[int]epMeta, eps []int) string {
	var l []string
	for _, n := range eps {
		t := m[n].Title
		if t == "" {
			return ""
		}
		if len(l) == 0 || l[len(l)-1] != t {
			l = append(l, t)
		}
	}
	t := strings.NewReplacer("/", "-", "\\", "-", ": ", " - ").Replace(strings.Join(l, " & "))
	t = strings.Trim(collapseWS(safe(t)), " .-")
	if len(t) > 120 { // Dateinamen dürfen höchstens 255 Byte haben
		cut := 0
		for i := range t {
			if i > 117 {
				break
			}
			cut = i
		}
		t = strings.TrimRight(t[:cut], " .-") + "…"
	}
	if reSample.MatchString(t) { // solche Dateien gelten überall als Sample
		return ""
	}
	return t
}

// cutTitle entfernt einen führenden Titel ("Der.Titel.German.1080p", " - Der Titel - 1080p").
func cutTitle(rest, title string) string {
	k := skey(title)
	if k == "" {
		return rest
	}
	rs := []rune(rest)
	for i := 1; i <= len(rs); i++ {
		if i < len(rs) && (unicode.IsLetter(rs[i]) || unicode.IsDigit(rs[i])) {
			continue
		}
		if x := skey(string(rs[:i])); x == k {
			return string(rs[i:])
		} else if len(x) > len(k) {
			break
		}
	}
	return rest
}

// autoEpTitle ergänzt beim Kopieren den Folgentitel im Zielpfad. Ohne Treffer bleibt der Pfad unverändert.
func (a *App) autoEpTitle(it item) string {
	c := a.cfg()
	if !c.Jellyfin || !c.EpTitles {
		return it.dst
	}
	if ov, ok := a.getPaths()[it.src]; ok && ov.Folder == "" {
		return it.dst // Ziel von Hand festgelegt
	}
	p := strings.Split(it.dst, "/")
	if len(p) < 3 || libKind(p[0]) == "movie" {
		return it.dst
	}
	name := p[len(p)-1]
	m := reEpTok.FindStringSubmatch(name)
	s, eps, ok := epFromName(name)
	if m == nil || !ok {
		return it.dst
	}
	id := a.folderID(p[0], p[1], nil)
	if id == "" {
		return it.dst
	}
	list, _, err := a.seasonEps(id, s, false)
	if err != nil {
		log.Printf("Folgentitel %s: %v", p[1], err)
		return it.dst
	}
	t := epJoinTitle(list, eps)
	if t == "" || strings.HasPrefix(m[2], " - "+t) {
		return it.dst
	}
	// Liegt die Datei schon ohne Titel im Ziel, nicht ein zweites Mal kopieren
	if exists(filepath.Join(a.target, filepath.FromSlash(it.dst))) {
		return it.dst
	}
	n := m[1] + " - " + t + m[2]
	if len(n) > 240 {
		return it.dst
	}
	return path.Join(path.Dir(it.dst), n)
}

// ---------- Folgen-NFO ----------

func epNFO(id, src string, season int, eps []int, m map[int]epMeta) string {
	var b strings.Builder
	b.WriteString("<?xml version=\"1.0\" encoding=\"utf-8\" standalone=\"yes\"?>\n")
	n := 0
	for _, e := range eps {
		o, ok := m[e]
		if !ok || o.Title == "" {
			continue
		}
		n++
		b.WriteString("<episodedetails>\n")
		add := func(tag, v string) {
			if strings.TrimSpace(v) != "" {
				b.WriteString("  <" + tag + ">" + xesc(v) + "</" + tag + ">\n")
			}
		}
		add("title", o.Title)
		add("season", fmt.Sprint(season))
		add("episode", fmt.Sprint(e))
		add("plot", o.Plot)
		add("aired", o.Aired)
		add("rating", o.Rating)
		if o.Runtime > 0 {
			add("runtime", fmt.Sprint(o.Runtime))
		}
		if o.ID != "" {
			b.WriteString("  <uniqueid type=\"" + strings.ToLower(src) + "\" default=\"true\">" + xesc(o.ID) + "</uniqueid>\n")
		}
		b.WriteString("</episodedetails>\n")
	}
	if n == 0 {
		return ""
	}
	return b.String()
}

func nfoPath(p string) string { return strings.TrimSuffix(p, filepath.Ext(p)) + ".nfo" }

// writeEpNFO legt nach dem Kopieren die NFO neben die Folge.
func (a *App) writeEpNFO(rel string) {
	p := strings.Split(rel, "/")
	if env("NFO", "1") == "0" || !a.cfg().EpTitles || len(p) < 3 || libKind(p[0]) == "movie" || subExt[lowerExt(rel)] {
		return
	}
	s, eps, ok := epFromName(p[len(p)-1])
	id := a.folderID(p[0], p[1], nil)
	if !ok || id == "" {
		return
	}
	if m, src, err := a.seasonEps(id, s, false); err == nil {
		if x := epNFO(id, src, s, eps, m); x != "" {
			writeIfMissing(nfoPath(filepath.Join(a.target, filepath.FromSlash(rel))), x)
		}
	}
}

// ---------- Auf Knopfdruck: Vorschau und Umbenennen ----------

type epRow struct {
	From   string `json:"from"` // relativ zum Titelordner
	To     string `json:"to"`
	Note   string `json:"note,omitempty"` // Grund, warum die Datei bleibt, wie sie ist
	NFO    bool   `json:"nfo"`            // Folgen-NFO liegt schon daneben
	season int
	eps    []int
}

type epPlan struct {
	ID   string  `json:"id"`
	Src  string  `json:"src"`
	Rows []epRow `json:"rows"`
}

func inOnly(rel string, only []string) bool {
	for _, o := range only {
		if rel == o || strings.HasPrefix(rel, o+"/") {
			return true
		}
	}
	return len(only) == 0
}

// epPlan berechnet die neuen Namen aller Folgen eines Titels; only schränkt auf Dateien/Unterordner ein.
func (a *App) epPlan(cat, name string, only []string, fresh bool) (*epPlan, error) {
	dir, err := a.libPath(cat, name)
	if err != nil {
		return nil, err
	}
	if libKind(cat) == "movie" {
		return nil, errors.New("Das ist ein Film, keine Serie.")
	}
	id := a.folderID(cat, name, nil)
	if id == "" {
		return nil, errors.New("Keine TMDB-/TVDB-ID bekannt. Bitte zuerst die Serie zuweisen (Dateimanager oder Abgleich).")
	}
	title, year, _ := parseLibFolder(name)
	show := showName(pretty(title), year)
	var rels []string
	for _, r := range walkFiles(dir) {
		ext := lowerExt(r)
		if videoExt[ext] && !subExt[ext] && !hiddenRel(r) && !reSample.MatchString(path.Base(r)) && inOnly(r, only) {
			rels = append(rels, r)
		}
	}
	pl := &epPlan{ID: id, Rows: []epRow{}}
	type res struct {
		m   map[int]epMeta
		err error
	}
	seasons := map[int]res{}
	for _, r := range rels {
		row := epRow{From: r, To: r, NFO: exists(nfoPath(filepath.Join(dir, filepath.FromSlash(r))))}
		fn := path.Base(r)
		s, eps, ok := epFromName(fn)
		if !ok {
			if e := parseEp(cat+"/"+name+"/"+r, cat == "Anime", true, false, nil); e != nil {
				s, eps, ok = e.season, e.eps, true
			}
		}
		if !ok { // nur „E01" ohne Staffel im Namen: Staffel aus dem Ordner (S01, Season 1 …), sonst 1
			if m := reBareEp.FindStringSubmatch(stem(fn)); m != nil {
				s, eps, ok = 1, []int{atoi(m[1])}, true
				if _, cs := ctx(parentDirs(r)); cs != 0 {
					s = cs
				}
			}
		}
		if !ok {
			row.Note = "keine Folgennummer erkannt"
			pl.Rows = append(pl.Rows, row)
			continue
		}
		se, done := seasons[s]
		if !done {
			var src string
			se.m, src, se.err = a.seasonEps(id, s, fresh)
			seasons[s] = se
			pl.Src = firstNonEmpty(pl.Src, src)
		}
		t := ""
		if se.err != nil {
			row.Note = fmt.Sprintf("Staffel %d: %v", s, se.err)
		} else if t = epJoinTitle(se.m, eps); t == "" {
			row.Note = fmt.Sprintf("kein Titel für S%02dE%02d gefunden", s, eps[0])
		}
		if t != "" {
			row.season, row.eps = s, eps
			n := fmt.Sprintf("%s S%02dE%02d", show, s, eps[0])
			for _, e := range eps[1:] {
				n += fmt.Sprintf("-E%02d", e)
			}
			n += " - " + t
			stm := stem(fn)
			rest := stm
			if m := reEPISODE.search(stm, 0); m != nil {
				rest = cutTitle(rsub(stm, m.end, len([]rune(stm))), t)
			}
			if tg := qualityTags(rest, 0); tg != "" {
				n += " - " + tg
			}
			n += lowerExt(fn)
			if len(n) > 250 {
				row.Note = "neuer Name wäre zu lang"
			} else {
				row.To = path.Join(path.Dir(r), n)
			}
		}
		pl.Rows = append(pl.Rows, row)
	}
	// Gleiches Ziel (zwei Fassungen derselben Folge) oder schon belegter Name: nichts anfassen
	cnt := map[string]int{}
	for _, r := range pl.Rows {
		cnt[nfoPath(r.To)]++
	}
	for i := range pl.Rows {
		r := &pl.Rows[i]
		if r.To == r.From {
			continue
		}
		if cnt[nfoPath(r.To)] > 1 || exists(filepath.Join(dir, filepath.FromSlash(r.To))) {
			r.Note, r.To = "Name schon vergeben, vermutlich doppelt vorhanden", r.From
		}
	}
	return pl, nil
}

// renameEpisode benennt die Folge samt gleichnamiger Beidateien (Untertitel, NFO, Bilder) um.
func renameEpisode(dir string, r epRow) error {
	from, to := filepath.Join(dir, filepath.FromSlash(r.From)), filepath.Join(dir, filepath.FromSlash(r.To))
	if exists(to) {
		return errors.New("Zielname existiert schon")
	}
	if err := os.Rename(from, to); err != nil {
		return err
	}
	d := filepath.Dir(from)
	os1, ns := stem(filepath.Base(from)), stem(filepath.Base(to))
	ents, _ := os.ReadDir(d)
	for _, e := range ents {
		n := e.Name()
		x := lowerExt(n)
		if e.IsDir() || !(strings.HasPrefix(n, os1+".") || strings.HasPrefix(n, os1+"-thumb.")) || videoExt[x] && !subExt[x] {
			continue
		}
		np := filepath.Join(d, ns+n[len(os1):])
		if exists(np) {
			continue
		}
		if err := os.Rename(filepath.Join(d, n), np); err != nil {
			log.Printf("Folgen benennen: %s nicht umbenannt: %v", n, err)
		}
	}
	return nil
}

func (a *App) epApply(cat, name string, only []string, want map[string]string, nfo, force bool) (renamed, nfos int, fails []string, err error) {
	pl, err := a.epPlan(cat, name, only, false)
	if err != nil {
		return
	}
	f := acquire()
	if f == nil {
		err = errors.New("Während des Kopierens nicht möglich, bitte warten.")
		return
	}
	defer func() { syscall.Flock(int(f.Fd()), syscall.LOCK_UN); f.Close() }()
	dir, err := a.libPath(cat, name)
	if err != nil {
		return
	}
	for _, r := range pl.Rows {
		to, ok := want[r.From]
		if !ok {
			continue
		}
		if to != r.To { // nur ausführen, was in der Vorschau stand
			fails = append(fails, r.From+": hat sich seit der Vorschau geändert")
			continue
		}
		if r.To != r.From {
			if e := renameEpisode(dir, r); e != nil {
				fails = append(fails, r.From+": "+e.Error())
				continue
			}
			renamed++
			log.Printf("Folgen benennen: %s/%s/%s -> %s", cat, name, r.From, path.Base(r.To))
		}
		if !nfo || len(r.eps) == 0 {
			continue
		}
		m, src, e := a.seasonEps(pl.ID, r.season, false)
		np := nfoPath(filepath.Join(dir, filepath.FromSlash(r.To)))
		if e != nil || exists(np) && !force {
			continue
		}
		if x := epNFO(pl.ID, src, r.season, r.eps, m); x != "" {
			tmp := np + ".tmp"
			if e = os.WriteFile(tmp, []byte(x), 0o644); e == nil {
				e = os.Rename(tmp, np)
			}
			if e != nil {
				os.Remove(tmp)
				fails = append(fails, path.Base(np)+": "+e.Error())
			} else {
				nfos++
			}
		}
	}
	if renamed+nfos > 0 {
		a.libInvalidate()
		a.mu.Lock()
		a.scanPath[cat+"/"+name] = true
		a.scanDue = true
		a.mu.Unlock()
		a.qmu.Lock()
		idle := len(a.pending) == 0
		a.qmu.Unlock()
		if idle { // sonst löst die Warteschlange den Scan am Ende aus
			go a.jfAfterQueue()
		}
	}
	return
}

func (a *App) epNameRoutes(post func(string, http.HandlerFunc)) {
	post("/api/library/episodes/plan", func(w http.ResponseWriter, r *http.Request) {
		b := body(r)
		pl, err := a.epPlan(str(b["cat"]), str(b["name"]), strs(b["only"], 2000), true)
		if err != nil {
			js(w, 400, M{"error": err.Error()})
			return
		}
		sort.SliceStable(pl.Rows, func(i, j int) bool { return natLess(pl.Rows[i].From, pl.Rows[j].From) })
		js(w, 200, pl)
	})
	post("/api/library/episodes/apply", func(w http.ResponseWriter, r *http.Request) {
		b := body(r)
		want := map[string]string{}
		for _, x := range arr(b["rows"]) {
			want[str(mm(x)["from"])] = str(mm(x)["to"])
		}
		n, nf, fails, err := a.epApply(str(b["cat"]), str(b["name"]), strs(b["only"], 2000), want, b["nfo"] == true, b["force"] == true)
		if err != nil {
			js(w, 400, M{"error": err.Error()})
			return
		}
		if fails == nil {
			fails = []string{}
		}
		js(w, 200, M{"ok": true, "renamed": n, "nfo": nf, "failed": fails})
	})
}
