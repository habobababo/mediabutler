package main

import (
	"fmt"
	"io/fs"
	"log"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

// Laufende Serien: Kommt zu einer Serie, die schon in der Mediathek liegt, eine Folge dazu, wird sie ohne
// Zeitplan sofort nachkopiert (Schalter follow_eps). Neue Serien, Filme und vorhandene Folgen bleiben außen vor.

// ---------- Sperre je Folge statt je Ordner ----------

// exStale: Fehlen einem Archiv so lange Teile, ohne dass etwas nachkommt, gilt es als liegen gebliebener Rest.
const exStale = time.Hour

type exBlock struct {
	dir   string
	eps   map[string]bool // Folgen laut Archivname, leer = unbekannt
	stale bool
}

// epKeys: Folgen aus einem Namen mit eindeutigem SxxEyy ("1x3"), sonst nil.
func epKeys(name string) map[string]bool {
	m := reEPS.FindStringSubmatch(name)
	if m == nil {
		return nil
	}
	s := atoi(m[1])
	out := map[string]bool{fmt.Sprintf("%dx%d", s, atoi(m[2])): true}
	for _, x := range reEpTail.FindAllStringSubmatch(m[3], -1) {
		out[fmt.Sprintf("%dx%d", s, atoi(x[1]))] = true
	}
	return out
}

func overlap(a, b map[string]bool) bool {
	for k := range a {
		if b[k] {
			return true
		}
	}
	return false
}

// exBlocks: offene Archive, die Medien in ihrem Ordner zurückhalten.
func (a *App) exBlocks() []exBlock {
	a.ex.mu.Lock()
	defer a.ex.mu.Unlock()
	var out []exBlock
	for _, e := range a.ex.m {
		if e.Dir == "" || e.State == "fehler" {
			continue
		}
		out = append(out, exBlock{e.Dir, epKeys(e.Name),
			e.State == "unvollständig" && e.Newest > 0 && now()-e.Newest > exStale.Seconds()})
	}
	return out
}

// exBlocked: Eine erkannte Folge wartet nur auf Archive derselben Folge (oder ohne erkennbare Folge), solange dort
// noch etwas passiert. Alles andere wartet wie bisher auf jedes offene Archiv im Ordner.
func exBlocked(rel string, bl []exBlock) bool {
	var eps map[string]bool
	parsed := false
	for _, b := range bl {
		if rel != b.dir && !strings.HasPrefix(rel, b.dir+"/") {
			continue
		}
		if !parsed {
			parsed = true
			if eps = epKeys(path.Base(rel)); eps == nil {
				eps = epKeys(path.Base(path.Dir(rel)))
			}
		}
		if len(eps) == 0 {
			return true
		}
		if !b.stale && (len(b.eps) == 0 || overlap(eps, b.eps)) {
			return true
		}
	}
	return false
}

// ---------- Neue Folgen nachkopieren ----------

// libShow sucht den vorhandenen Serienordner zu einem Zielordner: exakt, sonst eindeutig über Titel und Jahr.
func (a *App) libShow(cat, folder string) string {
	if st, err := os.Stat(filepath.Join(a.target, cat, folder)); err == nil && st.IsDir() {
		return folder
	}
	t, y, id := parseLibFolder(folder)
	if skey(t) == "" {
		return ""
	}
	ents, _ := os.ReadDir(filepath.Join(a.target, cat))
	hit := ""
	for _, e := range ents {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		t2, y2, id2 := parseLibFolder(e.Name())
		if skey(t2) != skey(t) || (y != "" && y2 != "" && y != y2) || (id != "" && id2 != "" && id != id2) {
			continue
		}
		if hit != "" {
			return "" // mehrdeutig: lieber nicht raten
		}
		hit = e.Name()
	}
	return hit
}

// showVideoEps: Folgen eines Serienordners, zu denen wirklich ein Video da ist (Untertitel zählen nicht).
func showVideoEps(dir string) map[string]bool {
	out := map[string]bool{}
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return nil
		}
		if x := lowerExt(d.Name()); videoExt[x] && !subExt[x] && !reSample.MatchString(d.Name()) {
			for k := range epKeys(d.Name()) {
				out[k] = true
			}
		}
		return nil
	})
	return out
}

// followItems wählt aus den fertigen Dateien die fehlenden Folgen vorhandener Serien.
func (a *App) followItems(items []item) []item {
	type show struct {
		have map[string]bool
		vid  map[string]int // Videos je Folge in diesem Durchgang
	}
	shows := map[string]*show{}
	type cand struct {
		it  item
		sh  *show
		eps map[string]bool
		sub bool
	}
	var cands []cand
	folders := map[string]string{}
	for _, it := range items {
		p := strings.Split(it.dst, "/")
		if len(p) < 3 || p[0] == "Filme" {
			continue
		}
		eps := epKeys(p[len(p)-1])
		if eps == nil {
			continue
		}
		key := p[0] + "/" + p[1]
		folder, ok := folders[key]
		if !ok {
			folder = a.libShow(p[0], p[1])
			folders[key] = folder
		}
		if folder == "" {
			continue
		}
		p[1] = folder
		it.dst = strings.Join(p, "/")
		key = p[0] + "/" + folder
		sh := shows[key]
		if sh == nil {
			sh = &show{showVideoEps(filepath.Join(a.target, p[0], folder)), map[string]int{}}
			shows[key] = sh
		}
		c := cand{it, sh, eps, subExt[lowerExt(it.src)]}
		if !c.sub {
			for k := range eps {
				sh.vid[k]++
			}
		}
		cands = append(cands, c)
	}
	var out []item
	for _, c := range cands {
		ok := true
		for k := range c.eps {
			// Schon da oder zwei Fassungen derselben Folge: das entscheidet der Nutzer.
			// Untertitel kommen nur zusammen mit ihrem Video mit.
			if c.sh.have[k] || c.sh.vid[k] != 1 {
				ok = false
			}
		}
		if ok && !exists(filepath.Join(a.target, filepath.FromSlash(c.it.dst))) {
			out = append(out, c.it)
		}
	}
	return out
}

// followOnce reiht neue Folgen ein. tried merkt Versuche, damit Abgebrochenes nicht jede Minute neu startet.
func (a *App) followOnce(tried map[string]bool) int {
	if !a.cfg().FollowEps {
		return 0
	}
	if st, err := os.Stat(a.target); err != nil || !st.IsDir() {
		return 0
	}
	items, _ := a.scan()
	busy := a.busySrc()
	var nw []item
	for _, it := range a.followItems(items) {
		k := fmt.Sprintf("%s|%d", it.src, a.srcSize(it.src))
		if busy[it.src] || tried[k] {
			continue
		}
		tried[k] = true
		nw = append(nw, it)
	}
	if len(nw) == 0 {
		return 0
	}
	n, _ := a.enqueue(nw, "neue Folgen")
	if n > 0 {
		log.Printf("Neue Folgen: %d Datei(en) eingereiht", n)
	}
	return n
}
