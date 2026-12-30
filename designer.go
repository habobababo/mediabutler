package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// Poster-Designer: eine Vorlage für alle Titel (Sticker, Texte, Verlauf, Rahmen), dazu einzelne Titel mit eigener
// Gestaltung. Die fertigen Bilder liegen als poster.jpg bzw. <Film>-poster.jpg neben den Medien, dort liest Jellyfin sie.
// Vor dem ersten Überschreiben kommt das Original nach DATA_DIR/posterart/<sha1>; die Marke im Bild zeigt darauf.
//   poster.json       Vorlage und Schalter        poster_own.json   eigene Gestaltung je Titel
//   poster_art.json   geladene Bilder und Infos   poster_probe.json Qualität je Videodatei

type posterConf struct {
	Auto    bool      `json:"auto"`    // neue Titel sofort, alle einmal am Tag
	Fetch   bool      `json:"fetch"`   // fehlende Poster laden
	Seasons bool      `json:"seasons"` // Sticker auch auf vorhandene Staffelposter
	Tpl     pTemplate `json:"tpl"`
}

type posterOwn struct {
	ID     string     `json:"id"`
	Tpl    *pTemplate `json:"tpl,omitempty"`     // nil = allgemeine Vorlage
	Pick   string     `json:"pick,omitempty"`    // selbst gewähltes Bild (sha1)
	PickTL bool       `json:"pick_tl,omitempty"` // … ohne Titeltext
	Tags   *[]string  `json:"tags,omitempty"`    // nil = automatisch erkannt
}

type artInfo struct {
	Std, TL   string // sha1 des Standard- bzw. textlosen Posters, "-" = gibt es nicht
	StdT, TLT int64
	Info      *nfoInfo
	InfoT     int64
}

type probeEntry struct {
	S, M int64
	T    []string
}

type posterProblem struct {
	Cat  string `json:"cat"`
	Name string `json:"name"`
	Msg  string `json:"msg"`
	Err  bool   `json:"err"`
}

type designState struct {
	work sync.Mutex // immer nur ein Titel gleichzeitig

	mu       sync.Mutex
	running  bool
	started  time.Time
	cancel   bool
	mode     string // "machen" oder "entfernen"
	total    int
	done     int
	made     int
	same     int
	cur      string
	problems []posterProblem
	queue    []string // cat/name, automatisch nach dem Kopieren
	probes   map[string]probeEntry
	probeNew bool
	img      map[string]*image.RGBA // verkleinerte Vorlagen für die Vorschau
}

var (
	reExtraFile = regexp.MustCompile(`(?i)sample|trailer|-(?:featurette|behindthescenes|deleted|interview|scene|short|extra|other)\.\w+$`)
	reExtraDir  = regexp.MustCompile(`(?i)^(?:samples?|proof|extras?|featurettes|trailers?|bonus.*|behind the scenes|deleted scenes|interviews|scenes|shorts|other|backdrops|theme-music|subs?)$`)
	reSeasonPos = regexp.MustCompile(`(?i)^season(\d+)-poster\.`)
	reSeasonAny = regexp.MustCompile(`(?i)^season.*-poster\.`)
	reRelYear   = regexp.MustCompile(`^(.+?)[ ._(\[]+((?:19|20)\d\d)(?:[ ._)\]]|$)`)
	rePlacehold = regexp.MustCompile(`\{(\w+)\}`)
	reSha       = regexp.MustCompile(`^[0-9a-f]{40}$`)
	tvdbArt     = env("TVDB_ART", "https://artworks.thetvdb.com/")
	knownTags   = []string{"4k", "1080p", "720p", "hdr", "hdr10p", "dv", "atmos", "dtsx"}
)

const (
	artRetry  = 7 * 24 * time.Hour
	infoRenew = 30 * 24 * time.Hour
)

// tmdbOrig: wie tmdbImg, aber volle Auflösung.
func tmdbOrig() string { return tmdbImg[:strings.LastIndex(tmdbImg, "/")] + "/original" }

func (a *App) posterConf() posterConf {
	c := posterConf{Fetch: true, Seasons: true, Tpl: defaultTemplate()}
	a.load("poster.json", &c)
	c.Tpl = c.Tpl.clean()
	return c
}

func (a *App) owns() map[string]posterOwn {
	m := map[string]posterOwn{}
	a.load("poster_own.json", &m)
	return m
}

// ---------- Bildablage ----------

func (a *App) artPath(sha string) string { return filepath.Join(a.dir, "posterart", sha) }

func (a *App) artSave(b []byte) (string, error) {
	h := sha1.Sum(b)
	sha := hex.EncodeToString(h[:])
	p := a.artPath(sha)
	if st, err := os.Stat(p); err == nil && st.Size() == int64(len(b)) {
		return sha, nil
	}
	if !a.persist {
		return "", errors.New("Datenordner nicht beschreibbar, das Original ließe sich nicht sichern")
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return "", err
	}
	return sha, writeSync(p, b, 0o644)
}

func (a *App) artLoad(sha string) ([]byte, error) {
	if !reSha.MatchString(sha) {
		return nil, errors.New("Bild fehlt")
	}
	return os.ReadFile(a.artPath(sha))
}

// writeSync schreibt vollständig in eine Nebendatei und tauscht sie dann aus.
func writeSync(p string, b []byte, mode os.FileMode) error {
	tmp := filepath.Join(filepath.Dir(p), ".mb-"+filepath.Base(p)+".tmp")
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err == nil {
		err = os.Rename(tmp, p)
	}
	if err != nil {
		os.Remove(tmp)
	}
	return err
}

// artGet lädt ein Bild, verkleinert es auf 1000 px Breite und legt es ab.
func (a *App) artGet(u string) (string, error) {
	if !strings.HasPrefix(u, tmdbOrig()+"/") && !strings.HasPrefix(u, tvdbArt) {
		return "", errors.New("Bildadresse nicht erlaubt")
	}
	req, err := http.NewRequest("GET", u, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "MediaButler")
	resp, err := imgClient.Do(req)
	if err != nil {
		return "", errors.New("Bild nicht erreichbar")
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("Bild: Fehler %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 25<<20))
	if err != nil {
		return "", err
	}
	return a.artImport(b)
}

func (a *App) artImport(b []byte) (string, error) {
	im, _, err := decodePoster(b)
	if err != nil {
		return "", err
	}
	var o bytes.Buffer
	if err := jpeg.Encode(&o, shrink(im, 1000), &jpeg.Options{Quality: 94}); err != nil {
		return "", err
	}
	return a.artSave(o.Bytes())
}

func (a *App) artMeta(k string) artInfo {
	m := map[string]artInfo{}
	a.load("poster_art.json", &m)
	return m[k]
}

func (a *App) artMetaSet(k string, f func(*artInfo)) {
	a.design.mu.Lock()
	defer a.design.mu.Unlock()
	m := map[string]artInfo{}
	a.load("poster_art.json", &m)
	e := m[k]
	f(&e)
	m[k] = e
	a.save("poster_art.json", m)
}

// artFor liefert das Standardposter oder das textlose Bild zur ID ("" = gibt es nicht).
func (a *App) artFor(kind, id string, textless bool) (string, error) {
	if id == "" {
		return "", errors.New("keine TMDB-/TVDB-ID, bitte den Titel suchen und zuweisen")
	}
	k := posterKey(kind, id)
	m := a.artMeta(k)
	sha, t := m.Std, m.StdT
	if textless {
		sha, t = m.TL, m.TLT
	}
	if reSha.MatchString(sha) && exists(a.artPath(sha)) {
		return sha, nil
	}
	if sha == "-" && time.Since(time.Unix(t, 0)) < artRetry {
		return "", nil
	}
	c, u := a.metaConf(), ""
	if textless {
		l, err := a.artList(kind, id, c)
		if err != nil {
			return "", err
		}
		for _, x := range l {
			if x.Lang == "" {
				u = x.URL
				break
			}
		}
	} else {
		if c.tmdb == "" && c.tvdb == "" {
			return "", errors.New("kein API-Key für TMDB oder TVDB hinterlegt")
		}
		var err error
		if u, err = posterURL(posterJob{kind, id}, c); err != nil {
			return "", err
		}
		u = strings.Replace(u, tmdbImg+"/", tmdbOrig()+"/", 1)
	}
	sha = "-"
	if u != "" {
		var err error
		if sha, err = a.artGet(u); err != nil {
			return "", err
		}
	}
	a.artMetaSet(k, func(e *artInfo) {
		if textless {
			e.TL, e.TLT = sha, time.Now().Unix()
		} else {
			e.Std, e.StdT = sha, time.Now().Unix()
		}
	})
	if sha == "-" {
		return "", nil
	}
	return sha, nil
}

type artPic struct {
	URL   string `json:"url"`
	Thumb string `json:"thumb"`
	Lang  string `json:"lang"` // "" = ohne Text
	W     int    `json:"w"`
	H     int    `json:"h"`
}

// artList: alle Poster zur ID, textlose und deutsche zuerst in der Reihenfolge der Quelle.
func (a *App) artList(kind, id string, c metaConf) ([]artPic, error) {
	out := []artPic{}
	tv, isTV := strings.CutPrefix(id, "tvdb:")
	if c.tmdb != "" && c.on["tmdb"] {
		if isTV {
			r, err := tmdbGet("find/"+url.PathEscape(tv), url.Values{"external_source": {"tvdb_id"}}, c.tmdb)
			if err != nil {
				return nil, err
			}
			id = ""
			if l := arr(r["tv_results"]); len(l) > 0 {
				id = fstr(mm(l[0])["id"])
			}
		}
		if id != "" {
			r, err := tmdbGet(kind+"/"+url.PathEscape(id)+"/images", url.Values{"include_image_language": {"de,en,null"}}, c.tmdb)
			if err != nil {
				return nil, err
			}
			for _, x := range arr(r["posters"]) {
				p := mm(x)
				f := fstr(p["file_path"])
				if f == "" || strings.HasSuffix(f, ".svg") {
					continue
				}
				out = append(out, artPic{tmdbOrig() + f, tmdbImg + f, fstr(p["iso_639_1"]), int(fnum(p["width"])), int(fnum(p["height"]))})
			}
		}
	}
	if len(out) == 0 && isTV && c.tvdb != "" && c.on["tvdb"] {
		tok, err := tvdbToken(c.tvdb, false)
		if err != nil {
			return nil, err
		}
		r, err := httpJSON(tvdbAPI+"/series/"+url.PathEscape(tv)+"/artworks?type=2", nil, map[string]string{"Authorization": "Bearer " + tok})
		if err != nil {
			return nil, err
		}
		for _, x := range arr(mm(r["data"])["artworks"]) {
			p := mm(x)
			l := map[string]string{"deu": "de", "eng": "en", "": ""}
			lang, ok := l[fstr(p["language"])]
			if u := fstr(p["image"]); ok && strings.HasPrefix(u, tvdbArt) {
				out = append(out, artPic{u, firstNonEmpty(fstr(p["thumbnail"]), u), lang, int(fnum(p["width"])), int(fnum(p["height"]))})
			}
		}
	}
	rank := map[string]int{"": 0, "de": 1}
	sort.SliceStable(out, func(i, j int) bool {
		x, ok := rank[out[i].Lang]
		y, ok2 := rank[out[j].Lang]
		if !ok {
			x = 2
		}
		if !ok2 {
			y = 2
		}
		return x < y
	})
	return out, nil
}

// ---------- Qualität ----------

// mediaTags liest Auflösung, HDR-Art und 3D-Ton per ffprobe; Ergebnis nach Größe und Zeit gemerkt.
func (a *App) mediaTags(p string) []string {
	rel, _ := filepath.Rel(a.target, p)
	st, err := os.Stat(p)
	if err != nil {
		return nil
	}
	d := &a.design
	d.mu.Lock()
	if d.probes == nil {
		d.probes = map[string]probeEntry{}
		a.load("poster_probe.json", &d.probes)
	}
	e, ok := d.probes[rel]
	d.mu.Unlock()
	if ok && e.S == st.Size() && e.M == st.ModTime().Unix() {
		return e.T
	}
	t, ok := probeTags(p)
	if ok {
		d.mu.Lock()
		d.probes[rel] = probeEntry{st.Size(), st.ModTime().Unix(), t}
		d.probeNew = true
		d.mu.Unlock()
	}
	return t
}

func (a *App) probeSave() {
	d := &a.design
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.probeNew {
		a.save("poster_probe.json", d.probes)
		d.probeNew = false
	}
}

func ffjson(p string, args ...string) (map[string]any, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ffprobe", append(append([]string{"-v", "error", "-of", "json"}, args...), p)...).Output()
	if err != nil {
		return nil, err
	}
	var j map[string]any
	return j, json.Unmarshal(out, &j)
}

func probeTags(p string) ([]string, bool) {
	j, err := ffjson(p, "-show_streams")
	if err != nil || len(arr(j["streams"])) == 0 {
		return nameTags(filepath.Base(p)), false // nicht lesbar: vorläufig nach dem Namen
	}
	t := map[string]bool{}
	seen := false
	for _, x := range arr(j["streams"]) {
		s := mm(x)
		prof, title := fstr(s["profile"]), strings.ToLower(fstr(mm(s["tags"])["title"]))
		switch s["codec_type"] {
		case "video":
			if seen || fnum(mm(s["disposition"])["attached_pic"]) == 1 {
				continue
			}
			seen = true
			w, h := fnum(s["width"]), fnum(s["height"])
			switch {
			case w >= 3200 || h >= 1800:
				t["4k"] = true
			case w >= 1800 || h >= 1000:
				t["1080p"] = true
			case w >= 1200 || h >= 700:
				t["720p"] = true
			}
			for _, sd := range arr(s["side_data_list"]) {
				if strings.Contains(fstr(mm(sd)["side_data_type"]), "DOVI") {
					t["dv"] = true
				}
			}
			switch s["color_transfer"] {
			case "arib-std-b67":
				t["hdr"] = true
			case "smpte2084":
				t["hdr"] = true
				if f, err := ffjson(p, "-select_streams", "v:0", "-read_intervals", "%+#1", "-show_frames"); err == nil {
					for _, fr := range arr(f["frames"]) {
						for _, sd := range arr(mm(fr)["side_data_list"]) {
							if strings.Contains(fstr(mm(sd)["side_data_type"]), "2094-40") {
								t["hdr10p"] = true
							}
						}
					}
				}
			}
		case "audio":
			if strings.Contains(prof, "Atmos") || strings.Contains(title, "atmos") {
				t["atmos"] = true
			}
			if strings.Contains(prof, "DTS:X") || strings.Contains(title, "dts:x") || strings.Contains(title, "dts-x") {
				t["dtsx"] = true
			}
		}
	}
	// ältere ffprobe-Versionen nennen Atmos/DTS:X nicht, dann hilft nur der Dateiname
	for _, x := range nameTags(filepath.Base(p)) {
		if stickGroup(x) == "audio" {
			t[x] = true
		}
	}
	return orderTags(t), true
}

var nameTagRe = map[string]*regexp.Regexp{
	"4k": regexp.MustCompile(`(?i)\b(?:2160p|4k|uhd)\b`), "1080p": regexp.MustCompile(`(?i)\b1080[pi]\b`), "720p": regexp.MustCompile(`(?i)\b720p\b`),
	"hdr": regexp.MustCompile(`(?i)\b(?:hdr|hdr10|hlg)\b`), "hdr10p": regexp.MustCompile(`(?i)\bhdr10(?:\+|p\b|plus\b)`), "dv": regexp.MustCompile(`(?i)\b(?:dv|dovi|dolby[ .]vision)\b`),
	"atmos": regexp.MustCompile(`(?i)\batmos\b`), "dtsx": regexp.MustCompile(`(?i)\bdts[-:. ]?x\b`)}

func nameTags(n string) []string {
	t := map[string]bool{}
	n = strings.ReplaceAll(n, "_", " ")
	for k, re := range nameTagRe {
		if re.MatchString(n) {
			t[k] = true
		}
	}
	return orderTags(t)
}

func orderTags(t map[string]bool) []string {
	if t["4k"] {
		delete(t, "1080p")
	}
	if t["4k"] || t["1080p"] {
		delete(t, "720p")
	}
	if t["hdr10p"] {
		delete(t, "hdr")
	}
	if t["atmos"] {
		delete(t, "dtsx")
	}
	out := []string{}
	for _, k := range knownTags {
		if t[k] {
			out = append(out, k)
		}
	}
	return out
}

func tagScore(t []string) (n int) {
	w := map[string]int{"4k": 400, "1080p": 200, "720p": 100, "dv": 40, "hdr10p": 25, "hdr": 20, "atmos": 2, "dtsx": 2}
	for _, x := range t {
		n += w[x]
	}
	return
}

type titleQ struct {
	best    []string            // Sticker für das Hauptposter
	files   map[string][]string // Filmdatei ohne Endung -> Sticker
	seasons map[int][]string
	dir     string // Ordner für ein neues Poster
	videos  int
}

// titleQuality: Filme nach der besten Datei, Serien nach der häufigsten Qualität (eine Folge je Staffel geprüft).
func (a *App) titleQuality(cat, dir string) titleQ {
	q := titleQ{files: map[string][]string{}, seasons: map[int][]string{}, dir: dir}
	type vid struct {
		p    string
		size int64
	}
	var vids []vid
	perSeason := map[int]vid{}
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p != dir && (strings.HasPrefix(d.Name(), ".") || reExtraDir.MatchString(d.Name())) {
				return filepath.SkipDir
			}
			return nil
		}
		if ext := lowerExt(d.Name()); !videoExt[ext] || subExt[ext] || strings.HasPrefix(d.Name(), ".") || reExtraFile.MatchString(d.Name()) {
			return nil
		}
		i, err := d.Info()
		if err != nil {
			return nil
		}
		v := vid{p, i.Size()}
		vids = append(vids, v)
		if s, _, ok := epFromName(d.Name()); ok && posterKind(cat) == "tv" {
			if o, have := perSeason[s]; !have || natLess(v.p, o.p) {
				perSeason[s] = v
			}
		}
		return nil
	})
	q.videos = len(vids)
	if len(perSeason) > 0 {
		n, byKey := map[string]int{}, map[string][]string{}
		for s, v := range perSeason {
			t := a.mediaTags(v.p)
			q.seasons[s] = t
			if s > 0 || len(perSeason) == 1 {
				k := strings.Join(t, ",")
				n[k]++
				byKey[k] = t
			}
		}
		top := ""
		first := true
		for k := range n {
			if first || n[k] > n[top] || n[k] == n[top] && (tagScore(byKey[k]) > tagScore(byKey[top]) || tagScore(byKey[k]) == tagScore(byKey[top]) && k > top) {
				top, first = k, false
			}
		}
		q.best = byKey[top]
		return q
	}
	sort.Slice(vids, func(i, j int) bool { return vids[i].size > vids[j].size })
	for i, v := range vids {
		if i == 12 {
			break
		}
		t := a.mediaTags(v.p)
		q.files[strings.TrimSuffix(filepath.Base(v.p), filepath.Ext(v.p))] = t
		if i == 0 || tagScore(t) > tagScore(q.best) {
			q.best = t
			if posterKind(cat) == "movie" {
				q.dir = filepath.Dir(v.p)
			}
		}
	}
	return q
}

// ---------- Titelinfos für Texte ----------

func (t pTemplate) needs() (text, info bool) {
	for _, l := range t.Layers {
		if l.Type == "text" && !l.Off && strings.TrimSpace(l.Text) != "" {
			text = true
			if strings.Contains(l.Text, "{") {
				info = true
			}
		}
	}
	return
}

func (a *App) titleInfo(cat, name, id string) nfoInfo {
	t, y, _ := parseLibFolder(name)
	if y == "" {
		if m := reRelYear.FindStringSubmatch(reLibTags.ReplaceAllString(name, "")); m != nil {
			t, y = m[1], m[2]
		}
	}
	if !strings.Contains(t, " ") {
		t = strings.NewReplacer(".", " ", "_", " ").Replace(t)
	}
	n := nfoInfo{Title: strings.TrimSpace(t), Year: y}
	c := a.metaConf()
	if id == "" || !(c.tmdb != "" && c.on["tmdb"]) && !(strings.HasPrefix(id, "tvdb:") && c.tvdb != "" && c.on["tvdb"]) {
		return n
	}
	k := posterKey(posterKind(cat), id)
	m := a.artMeta(k)
	if m.Info == nil || time.Since(time.Unix(m.InfoT, 0)) > infoRenew {
		if x := a.nfoDetails(id, posterKind(cat) == "movie"); x.Title != "" {
			m.Info = &x
			a.artMetaSet(k, func(e *artInfo) { e.Info, e.InfoT = &x, time.Now().Unix() })
		}
	}
	if m.Info != nil {
		x := *m.Info
		x.Title, x.Year = firstNonEmpty(x.Title, n.Title), firstNonEmpty(x.Year, n.Year)
		return x
	}
	return n
}

// fillText ersetzt die Platzhalter; durch fehlende Angaben leere Teile zwischen „·“ oder „|“ fallen weg.
func fillText(s string, n nfoInfo) string {
	rt, genre := "", ""
	if n.Runtime > 0 {
		rt = fmt.Sprintf("%d min", n.Runtime)
	}
	if len(n.Genres) > 0 {
		genre = n.Genres[0]
	}
	v := map[string]string{"titel": n.Title, "original": n.Orig, "jahr": n.Year, "genre": genre, "laufzeit": rt, "bewertung": strings.ReplaceAll(n.Rating, ".", ",")}
	var lines []string
	for _, line := range strings.Split(s, "\n") {
		for _, sep := range []string{"·", "|"} {
			if !strings.Contains(line, sep) {
				continue
			}
			var keep []string
			for _, part := range strings.Split(line, sep) {
				empty := false
				for _, m := range rePlacehold.FindAllStringSubmatch(part, -1) {
					if x, ok := v[strings.ToLower(m[1])]; ok && x == "" {
						empty = true
					}
				}
				if !empty {
					keep = append(keep, part)
				}
			}
			line = strings.TrimSpace(strings.Join(keep, sep))
		}
		line = rePlacehold.ReplaceAllStringFunc(line, func(m string) string {
			if x, ok := v[strings.ToLower(strings.Trim(m, "{}"))]; ok {
				return x
			}
			return m
		})
		lines = append(lines, strings.TrimSpace(line))
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

// ---------- Ein Titel ----------

// stickID: ID aus Ordnername oder Abgleich, sonst aus einer NFO im Ordner, sonst aus dem Titel-Index.
func (a *App) stickID(cat, name string) string {
	if id := a.folderID(cat, name, nil); id != "" {
		return id
	}
	return firstNonEmpty(a.nfoID(cat, name), a.idxGet(cat+"/"+name).ID)
}

// nfoID: ID aus einer NFO im Titelordner.
func (a *App) nfoID(cat, name string) string {
	dir := filepath.Join(a.target, cat, name)
	ents, _ := os.ReadDir(dir)
	tvdb := ""
	for _, e := range ents {
		if e.IsDir() || lowerExt(e.Name()) != ".nfo" {
			continue
		}
		if i, err := e.Info(); err != nil || i.Size() > 1<<20 {
			continue
		}
		b, _ := os.ReadFile(filepath.Join(dir, e.Name()))
		if posterKind(cat) == "tv" && !bytes.Contains(b, []byte("<tvshow")) || posterKind(cat) == "movie" && !bytes.Contains(b, []byte("<movie")) {
			continue
		}
		for _, m := range reNfoID.FindAllStringSubmatch(string(b), -1) {
			if strings.EqualFold(m[1]+m[3], "tmdb") {
				return m[2] + m[4]
			}
			tvdb = "tvdb:" + m[2] + m[4]
		}
	}
	if posterKind(cat) == "tv" {
		return tvdb
	}
	return ""
}

// mainPosters: vorhandene Hauptposter im Titelordner (Filme auch neben der Datei im Unterordner).
func mainPosters(dirs ...string) (out []string) {
	seen := map[string]bool{}
	for _, d := range dirs {
		if seen[d] {
			continue
		}
		seen[d] = true
		ents, _ := os.ReadDir(d)
		for _, e := range ents {
			if e.Type().IsRegular() && rePoster.MatchString(e.Name()) && !reSeasonAny.MatchString(e.Name()) && !strings.HasPrefix(e.Name(), ".") {
				out = append(out, filepath.Join(d, e.Name()))
			}
		}
	}
	return
}

func readHead(p string) *stickMark {
	f, err := os.Open(p)
	if err != nil {
		return nil
	}
	defer f.Close()
	b := make([]byte, 600)
	n, _ := io.ReadFull(f, b)
	return readMark(b[:n])
}

// ownMoved nimmt die eigene Gestaltung mit, wenn der Titelordner umbenannt wurde.
func (a *App) ownMoved(from, to string) {
	a.design.mu.Lock()
	defer a.design.mu.Unlock()
	m := a.owns()
	if o, ok := m[from]; ok && from != to {
		delete(m, from)
		m[to] = o
		a.save("poster_own.json", m)
	}
}

// ownFor findet die eigene Gestaltung eines Titels, nach dem Umbenennen des Ordners über die Marke im Bild.
func (a *App) ownFor(rel string, posters []string) *posterOwn {
	a.design.mu.Lock()
	defer a.design.mu.Unlock()
	m := a.owns()
	if o, ok := m[rel]; ok {
		return &o
	}
	if len(m) == 0 {
		return nil
	}
	for _, p := range posters {
		mk := readHead(p)
		if mk == nil || mk.Own == "" {
			continue
		}
		for k, o := range m {
			if o.ID == mk.Own && !exists(filepath.Join(a.target, filepath.FromSlash(k))) {
				delete(m, k)
				m[rel] = o
				a.save("poster_own.json", m)
				return &o
			}
		}
	}
	return nil
}

type titleCtx struct {
	cat, name, id string
	tpl           pTemplate
	own           *posterOwn
	info          nfoInfo
}

func (c titleCtx) plan(tags []string, text bool) plan {
	p := plan{Texts: make([]string, len(c.tpl.Layers)), Ids: make([][]string, len(c.tpl.Layers)), Text: text}
	if c.own != nil && c.own.Tags != nil {
		tags = *c.own.Tags
	}
	for i, l := range c.tpl.Layers {
		if l.Off {
			continue
		}
		if l.Type == "stickers" {
			p.Ids[i] = l.pick(tags)
		} else if text {
			p.Texts[i] = fillText(l.Text, c.info)
		}
	}
	return p
}

func (a *App) titleCtx(cat, name string, own *posterOwn, conf posterConf) titleCtx {
	c := titleCtx{cat: cat, name: name, id: a.stickID(cat, name), tpl: conf.Tpl, own: own}
	if own != nil && own.Tpl != nil {
		c.tpl = own.Tpl.clean()
	}
	if _, info := c.tpl.needs(); info {
		c.info = a.titleInfo(cat, name, c.id)
	}
	return c
}

// baseFor wählt das Ausgangsbild. text sagt, ob Texte darauf dürfen (nicht auf ein Poster, das schon einen Titel trägt,
// wenn die Vorlage eigentlich ein textloses Bild wollte).
func (a *App) baseFor(c titleCtx, orig string) (sha string, text bool, note string, err error) {
	if c.own != nil && c.own.Pick != "" {
		return c.own.Pick, c.own.PickTL || c.tpl.Image != "textless", "", nil
	}
	text = c.tpl.Image != "textless"
	if !text {
		sha, err = a.artFor(posterKind(c.cat), c.id, true)
		if sha != "" {
			return sha, true, "", nil
		}
		note = "kein textloses Bild gefunden, normales Poster ohne Vorlagentext benutzt"
		if err != nil {
			note = "textloses Bild: " + err.Error()
		}
	}
	if orig != "" && orig != "-" {
		return orig, text, note, nil
	}
	sha, err = a.artFor(posterKind(c.cat), c.id, false)
	if err == nil && sha == "" {
		err = errors.New("kein Poster gefunden")
	}
	return sha, text, note, err
}

// makeTitle bringt alle Poster eines Titels auf den Stand der Vorlage. -> geänderte Dateien, Hinweis
func (a *App) makeTitle(cat, name string, conf posterConf) (changed int, note string, err error) {
	d := &a.design
	d.work.Lock()
	defer d.work.Unlock()
	dir, err := a.libPath(cat, name)
	if err != nil {
		return 0, "", err
	}
	q := a.titleQuality(cat, dir)
	if q.videos == 0 {
		return 0, "", nil // leerer Ordner: nichts zu tun
	}
	posters := mainPosters(dir, q.dir)
	c := a.titleCtx(cat, name, a.ownFor(cat+"/"+name, posters), conf)
	for _, p := range posters {
		if e := lowerExt(p); e == ".webp" {
			note = filepath.Base(p) + ": WebP wird nicht unterstützt"
			continue
		}
		tags := q.best
		base := filepath.Base(p)
		if t, ok := q.files[strings.TrimSuffix(strings.TrimSuffix(base, filepath.Ext(base)), "-poster")]; ok {
			tags = t
		}
		ch, n, e := a.makeFile(p, tags, c)
		if e != nil {
			err = e
		}
		if ch {
			changed++
		}
		note = firstNonEmpty(note, n)
	}
	if len(posters) == 0 {
		if !conf.Fetch && (c.own == nil || c.own.Pick == "") {
			return 0, "kein Poster vorhanden", nil
		}
		ch, n, e := a.makeFile(filepath.Join(q.dir, "poster.jpg"), q.best, c)
		if ch {
			changed++
		}
		note, err = n, e
	}
	// Staffelposter bekommen nur die Sticker ihrer Staffel
	if conf.Seasons && posterKind(cat) == "tv" {
		sc := c
		sc.tpl.GradTop, sc.tpl.GradBottom, sc.tpl.Image = 0, 0, "own"
		sc.tpl.Layers = nil
		for _, l := range c.tpl.Layers {
			if l.Type == "stickers" {
				sc.tpl.Layers = append(sc.tpl.Layers, l)
			}
		}
		if c.own != nil {
			o := *c.own
			o.Pick, o.Tags = "", nil
			sc.own = &o
		}
		ents, _ := os.ReadDir(dir)
		for _, e := range ents {
			m := reSeasonPos.FindStringSubmatch(e.Name())
			if m == nil || !e.Type().IsRegular() || !rePoster.MatchString(e.Name()) || lowerExt(e.Name()) == ".webp" {
				continue
			}
			tags, ok := q.seasons[atoi(m[1])]
			if !ok {
				continue
			}
			ch, _, e2 := a.makeFile(filepath.Join(dir, e.Name()), tags, sc)
			if e2 != nil && err == nil {
				err = e2
			}
			if ch {
				changed++
			}
		}
	}
	if changed > 0 {
		a.mu.Lock()
		a.scanPath[cat+"/"+name] = true
		a.scanDue = true
		a.mu.Unlock()
	}
	return
}

// makeFile zeichnet ein Poster neu, wenn sich Vorlage, Bild oder Qualität geändert haben.
func (a *App) makeFile(p string, tags []string, c titleCtx) (bool, string, error) {
	raw, err := os.ReadFile(p)
	fresh := errors.Is(err, fs.ErrNotExist)
	if err != nil && !fresh {
		return false, "", err
	}
	var mark *stickMark
	orig := "-"
	if !fresh {
		if mark = readMark(raw); mark != nil {
			orig = mark.Orig
		} else {
			h := sha1.Sum(raw)
			orig = hex.EncodeToString(h[:])
		}
	}
	sha, text, note, err := a.baseFor(c, orig)
	if err != nil {
		return false, note, err
	}
	pl := c.plan(tags, text)
	if c.tpl.empty(pl) && sha == orig { // nichts zu zeichnen: Original so lassen bzw. zurückholen
		if mark == nil {
			return false, note, nil
		}
		b, err := a.artLoad(orig)
		if err != nil {
			return false, note, errors.New("gesichertes Original fehlt")
		}
		return true, note, writeSync(p, b, fileMode(p))
	}
	ownID := ""
	if c.own != nil {
		ownID = c.own.ID
	}
	tj, _ := json.Marshal([]any{stickVersion, c.tpl, pl, sha})
	h := sha1.Sum(tj)
	mk := stickMark{Look: hex.EncodeToString(h[:8]), Orig: orig, Own: ownID}
	var flat []string
	for _, ids := range pl.Ids {
		flat = append(flat, ids...)
	}
	mk.Tags = strings.Join(flat, ",")
	if mark != nil && *mark == mk {
		return false, note, nil
	}
	var src []byte
	if mark == nil && sha == orig {
		src = raw
	} else if src, err = a.artLoad(sha); err != nil {
		return false, note, errors.New("gesichertes Ausgangsbild fehlt")
	}
	im, _, err := decodePoster(src)
	if err != nil {
		return false, note, err
	}
	if mark == nil && !fresh { // Original sichern, bevor es überschrieben wird
		if _, err := a.artSave(raw); err != nil {
			return false, note, err
		}
	}
	c.tpl.draw(im, pl)
	out, err := encodePoster(im, lowerExt(p) == ".png", mk)
	if err != nil {
		return false, note, err
	}
	if err := writeSync(p, out, fileMode(p)); err != nil {
		return false, note, err
	}
	return true, note, nil
}

func fileMode(p string) os.FileMode {
	if st, err := os.Stat(p); err == nil {
		return st.Mode().Perm()
	}
	return 0o664
}

// restoreTitle holt die Originale zurück und entfernt Bilder, die MediaButler selbst angelegt hat.
func (a *App) restoreTitle(cat, name string) (int, error) {
	a.design.work.Lock()
	defer a.design.work.Unlock()
	dir, err := a.libPath(cat, name)
	if err != nil {
		return 0, err
	}
	n := 0
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, e error) error {
		if e != nil || !d.Type().IsRegular() || !rePoster.MatchString(d.Name()) {
			return nil
		}
		m := readHead(p)
		if m == nil {
			return nil
		}
		if m.Orig == "-" {
			e = os.Remove(p)
		} else {
			var b []byte
			if b, e = a.artLoad(m.Orig); e == nil {
				h := sha1.Sum(b)
				if hex.EncodeToString(h[:]) != m.Orig {
					e = errors.New("gesichertes Original beschädigt")
				} else {
					e = writeSync(p, b, fileMode(p))
				}
			} else {
				e = errors.New("gesichertes Original fehlt")
			}
		}
		if e != nil {
			err = fmt.Errorf("%s: %w", d.Name(), e)
		} else {
			n++
		}
		return nil
	})
	if n > 0 {
		a.mu.Lock()
		a.scanPath[cat+"/"+name] = true
		a.scanDue = true
		a.mu.Unlock()
	}
	return n, err
}

// ---------- Lauf über viele Titel ----------

func (a *App) allTitles() []string {
	out := []string{}
	for _, it := range a.libFolders(nil) {
		out = append(out, it.Path)
	}
	return out
}

// posterSummary liefert den laufenden Durchgang für die Statusleiste, ohne die Hinweisliste.
func (a *App) posterSummary() M {
	d := &a.design
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.running {
		return M{"running": false}
	}
	return M{"running": true, "mode": d.mode, "total": d.total, "done": d.done, "cur": d.cur, "made": d.made,
		"problems": len(d.problems), "elapsed": time.Since(d.started).Seconds()}
}

// posterProblems: Hinweise des jeweils letzten Durchgangs je Titel (Kategorie/Ordner).
func (a *App) posterProblems() map[string]posterProblem {
	m := map[string]posterProblem{}
	a.load("poster_problems.json", &m)
	return m
}

func (a *App) posterRun(mode string, titles []string) bool {
	d := &a.design
	d.mu.Lock()
	if d.running {
		d.mu.Unlock()
		return false
	}
	d.running, d.cancel, d.mode, d.total, d.done, d.made, d.same, d.cur, d.problems = true, false, mode, len(titles), 0, 0, 0, "", nil
	d.started = time.Now()
	d.mu.Unlock()
	go func() {
		ran := 0
		for i, t := range titles {
			d.mu.Lock()
			stop := d.cancel
			d.cur = t
			d.mu.Unlock()
			if stop {
				break
			}
			cat, name, _ := strings.Cut(t, "/")
			n, note, err := 0, "", error(nil)
			if mode == "entfernen" {
				n, err = a.restoreTitle(cat, name)
			} else {
				n, note, err = a.makeTitle(cat, name, a.posterConf())
			}
			d.mu.Lock()
			ran++
			d.done++
			if n > 0 {
				d.made++
			} else if err == nil {
				d.same++
			}
			if err != nil {
				note = err.Error()
			}
			if note != "" && len(d.problems) < 1000 {
				d.problems = append(d.problems, posterProblem{cat, name, note, err != nil})
			}
			d.mu.Unlock()
			if i%25 == 24 {
				a.probeSave()
			}
		}
		a.probeSave()
		d.mu.Lock()
		d.running, d.cur = false, ""
		log.Printf("Poster-Designer: %s, %d von %d Titeln, %d geändert, %d Hinweise", mode, d.done, d.total, d.made, len(d.problems))
		probs := d.problems
		d.mu.Unlock()
		all := a.posterProblems()
		for _, t := range titles[:ran] {
			delete(all, t)
		}
		for _, p := range probs {
			all[p.Cat+"/"+p.Name] = p
		}
		a.save("poster_problems.json", all)
		if !a.busy() {
			a.jfAfterQueue()
		}
	}()
	return true
}

// posterAfterCopy merkt frisch kopierte Titel vor.
func (a *App) posterAfterCopy(dsts []string) {
	if !a.posterConf().Auto {
		return
	}
	d := &a.design
	d.mu.Lock()
	defer d.mu.Unlock()
	have := map[string]bool{}
	for _, t := range d.queue {
		have[t] = true
	}
	for _, x := range dsts {
		pp := strings.Split(x, "/")
		if len(pp) < 3 || !inCats(pp[0]) {
			continue
		}
		if t := pp[0] + "/" + pp[1]; !have[t] {
			have[t] = true
			d.queue = append(d.queue, t)
		}
	}
}

// posterLoop: neue Titel nach etwa einer Minute, dazu einmal am Tag alle (Jellyfin legt manche Poster später an).
func (a *App) posterLoop() {
	for {
		time.Sleep(60 * time.Second)
		if !a.posterConf().Auto {
			continue
		}
		if st, err := os.Stat(a.target); err != nil || !st.IsDir() {
			continue
		}
		d := &a.design
		d.mu.Lock()
		busy, q := d.running, d.queue
		if !busy {
			d.queue = nil
		}
		d.mu.Unlock()
		if busy {
			continue
		}
		var last struct{ T int64 }
		a.load("poster_last.json", &last)
		if time.Since(time.Unix(last.T, 0)) > 24*time.Hour {
			if t := a.allTitles(); len(t) > 0 && a.posterRun("machen", t) {
				last.T = time.Now().Unix()
				a.save("poster_last.json", last)
			}
		} else if len(q) > 0 {
			a.posterRun("machen", q)
		}
	}
}

// ---------- HTTP ----------

func recode(v any, out any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}

// ownFromBody liest die eigene Gestaltung aus der Anfrage.
func ownFromBody(v any) (*posterOwn, error) {
	if v == nil {
		return nil, nil
	}
	var o posterOwn
	if err := recode(v, &o); err != nil {
		return nil, errors.New("Ungültige Angaben")
	}
	if o.Tpl != nil {
		t := o.Tpl.clean()
		o.Tpl = &t
	}
	if o.Pick != "" && !reSha.MatchString(o.Pick) {
		return nil, errors.New("Ungültiges Bild")
	}
	if o.Tags != nil {
		t := map[string]bool{}
		for _, x := range *o.Tags {
			t[x] = true
		}
		l := []string{}
		for _, k := range knownTags { // von Hand gewählt: keine gegenseitigen Ausschlüsse
			if t[k] {
				l = append(l, k)
			}
		}
		o.Tags = &l
	}
	return &o, nil
}

// previewBase liefert das Ausgangsbild verkleinert, aus dem Speicher, damit Ziehen flüssig bleibt.
func (a *App) previewBase(key string, load func() ([]byte, error)) (*image.RGBA, error) {
	d := &a.design
	d.mu.Lock()
	im := d.img[key]
	d.mu.Unlock()
	if im == nil {
		b, err := load()
		if err != nil {
			return nil, errors.New("Ausgangsbild fehlt")
		}
		if im, _, err = decodePoster(b); err != nil {
			return nil, err
		}
		im = shrink(im, 600)
		d.mu.Lock()
		if d.img == nil || len(d.img) > 12 {
			d.img = map[string]*image.RGBA{}
		}
		d.img[key] = im
		d.mu.Unlock()
	}
	c := image.NewRGBA(im.Rect)
	copy(c.Pix, im.Pix)
	return c, nil
}

func (a *App) posterPreview(cat, name string, tpl pTemplate, own *posterOwn) (M, error) {
	dir, err := a.libPath(cat, name)
	if err != nil {
		return nil, err
	}
	q := a.titleQuality(cat, dir)
	c := a.titleCtx(cat, name, own, posterConf{Tpl: tpl})
	posters := mainPosters(dir, q.dir)
	orig, load := "-", func() ([]byte, error) { return nil, errors.New("fehlt") }
	for _, p := range posters {
		if lowerExt(p) == ".webp" {
			continue
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		if m := readMark(raw); m != nil {
			orig = m.Orig
		} else {
			h := sha1.Sum(raw)
			orig = hex.EncodeToString(h[:])
			load = func() ([]byte, error) { return raw, nil }
		}
		break
	}
	sha, text, note, err := a.baseFor(c, orig)
	if err != nil {
		return nil, err
	}
	if sha != orig || exists(a.artPath(sha)) {
		load = func() ([]byte, error) { return a.artLoad(sha) }
	}
	im, err := a.previewBase(sha, load)
	if err != nil {
		return nil, err
	}
	pl := c.plan(q.best, text)
	rs := c.tpl.draw(im, pl)
	W, H := float64(im.Rect.Dx()), float64(im.Rect.Dy())
	boxes := []any{}
	for _, r := range rs {
		if r.Empty() {
			boxes = append(boxes, nil)
		} else {
			boxes = append(boxes, M{"x": float64(r.Min.X) / W, "y": float64(r.Min.Y) / H, "w": float64(r.Dx()) / W, "h": float64(r.Dy()) / H})
		}
	}
	var b bytes.Buffer
	if err := jpeg.Encode(&b, im, &jpeg.Options{Quality: 88}); err != nil {
		return nil, err
	}
	return M{"img": "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(b.Bytes()), "boxes": boxes, "tags": q.best, "note": note, "id": c.id, "ratio": W / H}, nil
}

func (a *App) designRoutes(get, post func(string, http.HandlerFunc)) {
	fail := func(w http.ResponseWriter, err error) { js(w, 400, M{"error": err.Error()}) }
	status := func() M {
		d := &a.design
		d.mu.Lock()
		defer d.mu.Unlock()
		p := d.problems
		if p == nil {
			p = []posterProblem{}
		}
		return M{"running": d.running, "mode": d.mode, "total": d.total, "done": d.done, "made": d.made, "same": d.same, "cur": d.cur, "problems": p}
	}
	get("/api/poster/status", func(w http.ResponseWriter, r *http.Request) { js(w, 200, status()) })
	get("/api/poster/conf", func(w http.ResponseWriter, r *http.Request) {
		_, ff := lookPath("ffprobe")
		fonts := []M{}
		for _, f := range posterFonts {
			fonts = append(fonts, M{"id": f[0], "name": f[1]})
		}
		js(w, 200, M{"conf": a.posterConf(), "own": a.owns(), "fonts": fonts, "ffprobe": ff == nil, "persist": a.persist, "status": status()})
	})
	get("/api/poster/font", func(w http.ResponseWriter, r *http.Request) {
		for _, f := range posterFonts {
			if f[0] == r.URL.Query().Get("id") {
				b, _ := stickFS.ReadFile("stickers/fonts/" + f[0] + ".ttf")
				w.Header().Set("Content-Type", "font/ttf")
				w.Header().Set("Cache-Control", "public, max-age=604800")
				w.Write(b)
				return
			}
		}
		http.NotFound(w, r)
	})
	post("/api/poster/conf", func(w http.ResponseWriter, r *http.Request) {
		c := a.posterConf()
		b := body(r)
		if t, ok := b["tpl"]; ok {
			c.Tpl = pTemplate{}
			if err := recode(t, &c.Tpl); err != nil {
				fail(w, errors.New("Ungültige Vorlage"))
				return
			}
			c.Tpl = c.Tpl.clean()
		}
		for k, p := range map[string]*bool{"auto": &c.Auto, "fetch": &c.Fetch, "seasons": &c.Seasons} {
			if v, ok := b[k].(bool); ok {
				*p = v
			}
		}
		a.save("poster.json", c)
		js(w, 200, M{"ok": true, "conf": c})
	})
	post("/api/poster/preview", func(w http.ResponseWriter, r *http.Request) {
		b := body(r)
		var t pTemplate
		if err := recode(b["tpl"], &t); err != nil {
			fail(w, errors.New("Ungültige Vorlage"))
			return
		}
		own, err := ownFromBody(b["own"])
		if err == nil {
			var m M
			if m, err = a.posterPreview(str(b["cat"]), str(b["name"]), t.clean(), own); err == nil {
				js(w, 200, m)
				return
			}
		}
		fail(w, err)
	})
	// eigene Gestaltung speichern und sofort anwenden; own=null geht zurück zur allgemeinen Vorlage
	post("/api/poster/title", func(w http.ResponseWriter, r *http.Request) {
		b := body(r)
		cat, name := str(b["cat"]), str(b["name"])
		if _, err := a.libPath(cat, name); err != nil {
			fail(w, err)
			return
		}
		own, err := ownFromBody(b["own"])
		if err != nil {
			fail(w, err)
			return
		}
		if own != nil && own.Pick != "" && !exists(a.artPath(own.Pick)) {
			fail(w, errors.New("Das gewählte Bild ist nicht mehr da, bitte neu wählen."))
			return
		}
		rel := cat + "/" + name
		a.design.mu.Lock()
		m := a.owns()
		if own == nil {
			delete(m, rel)
		} else {
			own.ID = m[rel].ID
			if own.ID == "" {
				id := make([]byte, 6)
				rand.Read(id)
				own.ID = hex.EncodeToString(id)
			}
			m[rel] = *own
		}
		a.save("poster_own.json", m)
		a.design.mu.Unlock()
		n, note, err := a.makeTitle(cat, name, a.posterConf())
		a.probeSave()
		if err != nil {
			fail(w, fmt.Errorf("Gespeichert, aber nicht angewendet: %w", err))
			return
		}
		if !a.busy() {
			go a.jfAfterQueue()
		}
		js(w, 200, M{"ok": true, "changed": n, "note": note, "own": own})
	})
	post("/api/poster/run", func(w http.ResponseWriter, r *http.Request) {
		b := body(r)
		mode := "machen"
		if b["remove"] == true {
			mode = "entfernen"
		}
		titles := strs(b["titles"], 20000)
		if b["all"] == true {
			titles = a.allTitles()
		}
		if len(titles) == 0 {
			fail(w, errors.New("Keine Titel gefunden."))
			return
		}
		if mode == "entfernen" && b["all"] == true { // sonst klebt die Automatik gleich wieder
			c := a.posterConf()
			c.Auto = false
			a.save("poster.json", c)
		}
		if !a.posterRun(mode, titles) {
			js(w, 409, M{"error": "Es läuft schon ein Durchgang."})
			return
		}
		js(w, 200, M{"ok": true, "n": len(titles)})
	})
	post("/api/poster/cancel", func(w http.ResponseWriter, r *http.Request) {
		a.design.mu.Lock()
		a.design.cancel = true
		a.design.mu.Unlock()
		js(w, 200, M{"ok": true})
	})
	get("/api/poster/choices", func(w http.ResponseWriter, r *http.Request) {
		cat, name := r.URL.Query().Get("cat"), r.URL.Query().Get("name")
		if _, err := a.libPath(cat, name); err != nil {
			fail(w, err)
			return
		}
		id := a.stickID(cat, name)
		if id == "" {
			fail(w, errors.New("Der Titel hat noch keine TMDB-/TVDB-ID. Im Reiter Abgleich lässt sie sich zuordnen."))
			return
		}
		c := a.metaConf()
		if c.tmdb == "" && c.tvdb == "" {
			fail(w, errors.New("In den Einstellungen ist kein API-Key für TMDB oder TVDB hinterlegt."))
			return
		}
		l, err := a.artList(posterKind(cat), id, c)
		if err != nil {
			fail(w, err)
			return
		}
		js(w, 200, M{"items": l[:min(len(l), 90)]})
	})
	post("/api/poster/pick", func(w http.ResponseWriter, r *http.Request) {
		sha, err := a.artGet(str(body(r)["url"]))
		if err != nil {
			fail(w, err)
			return
		}
		js(w, 200, M{"pick": sha})
	})
	post("/api/poster/upload", func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 25<<20))
		if err != nil {
			fail(w, errors.New("Bild ist zu groß (höchstens 25 MB)."))
			return
		}
		sha, err := a.artImport(b)
		if err != nil {
			fail(w, err)
			return
		}
		js(w, 200, M{"pick": sha})
	})
}
