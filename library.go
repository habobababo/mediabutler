package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Mediathek: alle Kategorien/Ordner im Ziel anzeigen, gleich klingende Ordner
// ("Two.and.a.Half.Men" / "Two and a Half Men (2003)") vorschlagen und zusammenführen.

type libCat struct {
	Name    string `json:"name"`
	Folders int    `json:"folders"`
	Known   bool   `json:"known"`
}

type libDir struct {
	Name   string `json:"name"`
	Key    string `json:"key"`
	Year   string `json:"year"`
	Files  int    `json:"files"`
	Media  int    `json:"media"`
	Size   int64  `json:"size"`
	ID     string `json:"id,omitempty"`     // TMDB-Zahl oder "tvdb:123"
	Eps    *epGap `json:"eps,omitempty"`    // Serien: Staffeln, Folgen, Lücken
	Poster bool   `json:"poster,omitempty"` // Bild im Ordner oder geladen
}

type mergeResult struct {
	Moved   int      `json:"moved"`
	Dupes   int      `json:"dupes"`
	Kept    []string `json:"kept"`
	Removed int      `json:"removed"`
	Target  string   `json:"target"`
}

var (
	reLibTags = regexp.MustCompile(`\[[^\]]*\]|\{[^}]*\}`)
	reLibYear = regexp.MustCompile(`(?:^|[^0-9A-Za-z])((?:19[2-9]|20[0-3])\d)(?:$|[^0-9A-Za-z])`)
)

func catIndex(name string) int {
	for i, c := range categories {
		if c == name {
			return i
		}
	}
	return -1
}

func (a *App) libCats() []libCat {
	out := []libCat{}
	ents, _ := os.ReadDir(a.target)
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".") || !e.IsDir() {
			continue
		}
		n := 0
		if sub, err := os.ReadDir(filepath.Join(a.target, e.Name())); err == nil {
			for _, s := range sub {
				if s.IsDir() && !strings.HasPrefix(s.Name(), ".") {
					n++
				}
			}
		}
		out = append(out, libCat{e.Name(), n, catIndex(e.Name()) >= 0})
	}
	order := func(c libCat) int {
		if i := catIndex(c.Name); i >= 0 {
			return i
		}
		return len(categories)
	}
	sort.Slice(out, func(i, j int) bool {
		if order(out[i]) != order(out[j]) {
			return order(out[i]) < order(out[j])
		}
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	return out
}

func validName(x string) bool {
	return x != "" && x != "." && x != ".." && !strings.ContainsAny(x, `/\`) && !strings.HasPrefix(x, ".")
}

// libPath prüft Kategorie/Ordner gegen Pfad-Tricks und liefert den Pfad.
func (a *App) libPath(cat string, name ...string) (string, error) {
	parts := append([]string{cat}, name...)
	for _, x := range parts {
		if !validName(x) {
			return "", fmt.Errorf("Ungültiger Name: %s", x)
		}
	}
	p := filepath.Join(append([]string{a.target}, parts...)...)
	fi, err := os.Lstat(p)
	if err != nil || !fi.IsDir() {
		return "", fmt.Errorf("Ordner nicht gefunden: %s", strings.Join(parts, "/"))
	}
	return p, nil
}

// libKey: "Two.and.a.Half.Men (2003) [tmdbid-2691]" == "Two and a Half Men".
func libKey(name string) string { return skey(reLibTags.ReplaceAllString(name, "")) }

func dirStats(p string) (files, media int, size int64) {
	r := dirScan(p, nil)
	return r.files, r.media, r.size
}

type scanRes struct {
	files, media int
	size         int64
	eps          bool   // Folgen erkannt
	poster       string // Bild im Ordner selbst (poster.jpg, folder.jpg …)
}

// dirScan zählt Dateien, Medien und Größe; mit have werden auch Staffel/Folge der Videos gesammelt.
func dirScan(p string, have epHave) (r scanRes) {
	filepath.WalkDir(p, func(fp string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if i, e := d.Info(); e == nil {
			r.files++
			r.size += i.Size()
			if ext := lowerExt(d.Name()); videoExt[ext] {
				r.media++
				if have != nil && !subExt[ext] && !reSample.MatchString(d.Name()) {
					if s, l, ok := epFromName(d.Name()); ok {
						have.add(s, l)
						r.eps = true
					}
				}
			} else if r.poster == "" && filepath.Dir(fp) == p && rePoster.MatchString(d.Name()) {
				r.poster = fp
			}
		}
		return nil
	})
	return
}

func (a *App) libDirs(cat string) ([]libDir, [][]string, error) {
	root, err := a.libPath(cat)
	if err != nil {
		return nil, nil, err
	}
	ents, err := os.ReadDir(root)
	if err != nil {
		return nil, nil, err
	}
	dirs := []libDir{}
	for _, e := range ents {
		if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
			y := ""
			if m := reLibYear.FindStringSubmatch(e.Name()); m != nil {
				y = m[1]
			}
			dirs = append(dirs, libDir{Name: e.Name(), Key: libKey(e.Name()), Year: y})
		}
	}
	series := libKind(cat) != "movie"
	items := a.lmLoad().Items // ID aus dem Bibliothek-Abgleich, wenn der Ordnername keine hat
	pk := posterKind(cat)
	for i := range dirs {
		dirs[i].ID = a.folderID(cat, dirs[i].Name, items)
	}
	sort.Slice(dirs, func(i, j int) bool { return strings.ToLower(dirs[i].Name) < strings.ToLower(dirs[j].Name) })
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8) // NFS: parallel zählen
	for i := range dirs {
		wg.Add(1)
		go func(d *libDir) {
			defer wg.Done()
			sem <- struct{}{}
			var have epHave
			if series {
				have = epHave{}
			}
			sr := dirScan(filepath.Join(root, d.Name), have)
			d.Files, d.Media, d.Size = sr.files, sr.media, sr.size
			d.Poster = sr.poster != "" || (d.ID != "" && exists(a.posterCache(pk, d.ID)))
			if sr.eps {
				var off *epOff
				if d.ID != "" {
					if o := a.epGet(d.ID); o != nil && o.Err == "" {
						off = o
					}
				}
				d.Eps = epGaps(have, off)
			}
			<-sem
		}(&dirs[i])
	}
	wg.Wait()
	// Vorschlag nur, wenn die Jahre nicht widersprechen ("Film (2024)" und "Film (2025)" sind verschiedene Filme)
	groups, years, order := map[string][]string{}, map[string]map[string]bool{}, []string{}
	for _, d := range dirs {
		if d.Key == "" {
			continue
		}
		if _, ok := groups[d.Key]; !ok {
			order = append(order, d.Key)
			years[d.Key] = map[string]bool{}
		}
		groups[d.Key] = append(groups[d.Key], d.Name)
		if d.Year != "" {
			years[d.Key][d.Year] = true
		}
	}
	dups := [][]string{}
	for _, k := range order {
		if len(groups[k]) > 1 && len(years[k]) <= 1 {
			dups = append(dups, groups[k])
		}
	}
	return dirs, dups, nil
}

func exists(p string) bool { _, err := os.Lstat(p); return err == nil }

// mergeTask: Ordner zusammenführen, läuft als Eintrag in der Kopier-Warteschlange.
type mergeTask struct {
	Cat     string
	Target  string
	Sources []string
	Files   int
}

// checkMerge prüft Kategorie, Zielname und Quellordner; liefert die Quellordner ohne das Ziel.
func (a *App) checkMerge(cat, target string, sources []string) (string, []string, error) {
	if _, err := a.libPath(cat); err != nil {
		return "", nil, err
	}
	target = strings.TrimSpace(target)
	if target == "" || safe(target) != target || !validName(target) {
		return "", nil, errors.New(`Ungültiger Zielname (keine / \ : * ? " < > | und nicht mit Punkt beginnen oder enden).`)
	}
	var srcs []string
	seen := map[string]bool{}
	for _, s := range sources {
		if s == target || seen[s] {
			continue
		}
		seen[s] = true
		if _, err := a.libPath(cat, s); err != nil {
			return "", nil, err
		}
		srcs = append(srcs, s)
	}
	if len(srcs) == 0 {
		return "", nil, errors.New("Mindestens ein anderer Ordner muss ausgewählt sein.")
	}
	if fi, err := os.Lstat(filepath.Join(a.target, cat, target)); err == nil && !fi.IsDir() {
		return "", nil, fmt.Errorf("%s ist kein Ordner.", target)
	}
	return target, srcs, nil
}

// queuedMerge: Ordnernamen einer Kategorie, die schon in der Warteschlange stehen oder gerade zusammengeführt werden.
func (a *App) queuedMerge(cat string) map[string]bool {
	out := map[string]bool{}
	a.qmu.Lock()
	defer a.qmu.Unlock()
	for _, b := range a.pending {
		if m := b.Merge; m != nil && m.Cat == cat {
			out[m.Target] = true
			for _, s := range m.Sources {
				out[s] = true
			}
		}
	}
	return out
}

func (a *App) enqueueMerge(cat, target string, sources []string) (bool, error) {
	target, srcs, err := a.checkMerge(cat, target, sources)
	if err != nil {
		return false, err
	}
	q := a.queuedMerge(cat)
	for _, n := range append([]string{target}, srcs...) {
		if q[n] {
			return false, fmt.Errorf("%s/%s ist schon zum Zusammenführen eingereiht.", cat, n)
		}
	}
	t := &mergeTask{Cat: cat, Target: target, Sources: srcs}
	var size int64
	for _, s := range srcs {
		f, _, sz := dirStats(filepath.Join(a.target, cat, s))
		t.Files += f
		size += sz
	}
	a.qmu.Lock()
	defer a.qmu.Unlock()
	a.mu.Lock()
	waits := a.job.Running || len(a.pending) > 0
	a.mu.Unlock()
	a.qid++
	a.pending = append(a.pending, &batch{ID: a.qid, Source: "Zusammenführen → " + cat + "/" + target, Size: size, Merge: t})
	a.qcond.Broadcast()
	return waits, nil
}

type mergeFile struct {
	src, rel, from string // Quellordner, relativer Pfad, voller Pfad
	size           int64
}

// runMerge verschiebt den Inhalt der Quellordner in den Zielordner und entfernt die leeren Quellordner.
// Liegt eine Datei schon gleich groß im Ziel, ist es ein Duplikat und wird gelöscht; bei anderer Größe bleibt sie liegen.
func (a *App) runMerge(t *mergeTask, source string) {
	fail := func(msg string) {
		a.mu.Lock()
		a.job = jobState{Finished: true, Source: source, Started: time.Now(), Ended: time.Now(), Errors: []string{msg}}
		a.mu.Unlock()
		log.Printf("Mediathek: %s: %s", source, msg)
	}
	f := acquire()
	if f == nil {
		fail("Es läuft bereits ein anderer Kopiervorgang.")
		return
	}
	defer func() { syscall.Flock(int(f.Fd()), syscall.LOCK_UN); f.Close() }()
	target, srcs, err := a.checkMerge(t.Cat, t.Target, t.Sources) // Ordner können sich seit dem Einreihen geändert haben
	if err != nil {
		fail(err.Error())
		return
	}
	root := filepath.Join(a.target, t.Cat)
	dst := filepath.Join(root, target)
	t0, removed := time.Now(), 0
	if !exists(dst) { // neuer Name: ersten Ordner umbenennen, Rest hineinführen
		if err := os.Rename(filepath.Join(root, srcs[0]), dst); err != nil {
			fail(err.Error())
			return
		}
		removed++
		srcs = srcs[1:]
	}
	var files []mergeFile
	dirs := map[string][]string{}
	var total int64
	for _, s := range srcs {
		sp := filepath.Join(root, s)
		filepath.WalkDir(sp, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() {
				dirs[s] = append(dirs[s], p)
				return nil
			}
			var sz int64
			if i, e := d.Info(); e == nil {
				sz = i.Size()
			}
			rel, _ := filepath.Rel(sp, p)
			files = append(files, mergeFile{s, filepath.ToSlash(rel), p, sz})
			total += sz
			return nil
		})
	}
	q := make([]*queueItem, len(files))
	for i, mf := range files {
		q[i] = &queueItem{Src: t.Cat + "/" + mf.src + "/" + mf.rel, Name: t.Cat + "/" + target + "/" + mf.rel, Size: mf.size, State: "wartet"}
	}
	a.mu.Lock()
	a.job = jobState{Running: true, FilesTotal: len(files), Source: source, Total: total, Started: t0, Queue: q, Errors: []string{}}
	a.mu.Unlock()
	moved, dupes := 0, 0
	for i, mf := range files {
		if a.cancelled() {
			break
		}
		qi := q[i]
		a.mu.Lock()
		a.job.Current, a.job.CurrentSize, a.job.CurrentDone = qi.Name, mf.size, 0
		qi.State = "kopiert"
		a.mu.Unlock()
		to := filepath.Join(dst, filepath.FromSlash(mf.rel))
		state, ferr := "fertig", error(nil)
		if exists(to) {
			ti, e1 := os.Lstat(to)
			fi, e2 := os.Lstat(mf.from)
			if e1 == nil && e2 == nil && ti.Mode().IsRegular() && fi.Mode().IsRegular() && ti.Size() == fi.Size() {
				if ferr = os.Remove(mf.from); ferr == nil {
					state = "vorhanden"
					dupes++
				}
			} else {
				ferr = errors.New("im Ziel liegt schon eine andere Datei mit diesem Namen, bleibt im alten Ordner")
			}
		} else if ferr = os.MkdirAll(filepath.Dir(to), 0o775); ferr == nil {
			if ferr = a.moveFile(mf.from, to); ferr == nil {
				moved++
			}
		}
		a.mu.Lock()
		if ferr != nil {
			a.job.Errors = append(a.job.Errors, fmt.Sprintf("%s/%s: %v", mf.src, mf.rel, ferr))
			qi.State, qi.Err = "fehler", ferr.Error()
		} else {
			qi.State = state
			a.job.FilesDone++
		}
		a.job.Done += mf.size - a.job.CurrentDone
		a.job.CurrentDone = mf.size
		a.mu.Unlock()
	}
	for _, s := range srcs { // tiefste Ordner zuerst, zuletzt der Ordner selbst
		ds := dirs[s]
		sort.Sort(sort.Reverse(sort.StringSlice(ds)))
		for _, d := range ds {
			os.Remove(d)
		}
		if !exists(filepath.Join(root, s)) {
			removed++
		}
	}
	a.mu.Lock()
	for _, x := range q {
		if x.State == "wartet" || x.State == "kopiert" {
			x.State = "abgebrochen"
		}
	}
	cancel, errs := a.job.Cancel, append([]string{}, a.job.Errors...)
	a.job.Running, a.job.Finished, a.job.Current, a.job.Ended = false, true, "", time.Now()
	a.scanPath[t.Cat+"/"+target] = true
	a.scanDue = true
	a.mu.Unlock()
	a.libInvalidate()
	log.Printf("Mediathek: %v -> %s/%s: %d verschoben, %d Duplikate, %d Fehler, %d Ordner entfernt", t.Sources, t.Cat, target, moved, dupes, len(errs), removed)
	head := "🔗 Zusammengeführt"
	if cancel {
		head = "⛔ Zusammenführen abgebrochen"
	} else if len(errs) > 0 {
		head = "⚠️ Zusammengeführt mit Hinweisen"
	}
	txt := fmt.Sprintf("%s – MediaButler\n%s/%s: %d Datei(en) verschoben, %d Duplikat(e) gelöscht, %d Ordner entfernt, Dauer %s",
		head, t.Cat, target, moved, dupes, removed, hdur(time.Since(t0).Seconds()))
	for i, e := range errs {
		if i < 5 {
			txt += "\n– " + e
		}
	}
	a.notify(txt, "tg_done")
}

// moveFile: Rename, über Dateisystemgrenzen hinweg Kopieren mit Fortschritt + Löschen.
func (a *App) moveFile(src, dst string) error {
	if err := os.Rename(src, dst); err == nil {
		return nil
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	fi, err := in.Stat()
	if err != nil {
		return err
	}
	tmp := dst + ".part"
	out, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, fi.Mode().Perm())
	if err != nil {
		return err
	}
	err = func() error {
		buf := make([]byte, chunkSize)
		t0 := time.Now()
		for {
			if a.cancelled() {
				return errors.New("Abgebrochen")
			}
			n, rerr := in.Read(buf)
			if n > 0 {
				if _, werr := out.Write(buf[:n]); werr != nil {
					return werr
				}
				a.mu.Lock()
				a.job.Done += int64(n)
				a.job.CurrentDone += int64(n)
				if el := time.Since(t0).Seconds(); el > 0.5 {
					a.job.Speed = float64(a.job.CurrentDone) / el
				}
				a.mu.Unlock()
			}
			if rerr == io.EOF {
				return out.Sync()
			}
			if rerr != nil {
				return rerr
			}
		}
	}()
	if e := out.Close(); err == nil {
		err = e
	}
	if err == nil {
		if st, e := os.Stat(tmp); e != nil || st.Size() != fi.Size() {
			err = errors.New("Größe stimmt nach dem Kopieren nicht")
		}
	}
	if err == nil {
		os.Chtimes(tmp, fi.ModTime(), fi.ModTime())
		err = os.Rename(tmp, dst)
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Remove(src)
}

func (a *App) libRoutes(get, post func(string, http.HandlerFunc)) {
	get("/api/library", func(w http.ResponseWriter, r *http.Request) {
		out := M{"cats": a.libCats()}
		if cat := r.URL.Query().Get("cat"); cat != "" {
			dirs, dups, err := a.libDirs(cat)
			if err != nil {
				js(w, 400, M{"error": err.Error()})
				return
			}
			queued := []string{}
			for n := range a.queuedMerge(cat) {
				queued = append(queued, n)
			}
			var ids []string
			for _, d := range dirs {
				if d.Eps != nil && d.ID != "" {
					ids = append(ids, d.ID)
				}
			}
			out["folders"], out["dups"], out["queued"] = dirs, dups, queued
			out["ep_pending"] = a.epFetchLater(ids)
			var pj []posterJob
			for _, d := range dirs {
				if !d.Poster && d.ID != "" {
					pj = append(pj, posterJob{posterKind(cat), d.ID})
				}
			}
			out["poster_pending"] = a.posterFetchLater(pj)
		}
		js(w, 200, out)
	})
	post("/api/library/merge", func(w http.ResponseWriter, r *http.Request) {
		b := body(r)
		waits, err := a.enqueueMerge(str(b["cat"]), str(b["target"]), strs(b["sources"], 500))
		if err != nil {
			js(w, 400, M{"error": err.Error()})
			return
		}
		js(w, 200, M{"ok": true, "waits": waits})
	})
}
