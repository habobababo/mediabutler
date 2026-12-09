package main

import (
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
)

// Mediathek: alle Kategorien/Ordner im Ziel anzeigen, gleich klingende Ordner
// ("Two.and.a.Half.Men" / "Two and a Half Men (2003)") vorschlagen und zusammenführen.

type libCat struct {
	Name    string `json:"name"`
	Folders int    `json:"folders"`
	Known   bool   `json:"known"`
}

type libDir struct {
	Name  string `json:"name"`
	Key   string `json:"key"`
	Year  string `json:"year"`
	Files int    `json:"files"`
	Media int    `json:"media"`
	Size  int64  `json:"size"`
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
	filepath.WalkDir(p, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if i, e := d.Info(); e == nil {
			files++
			size += i.Size()
			if videoExt[lowerExt(d.Name())] {
				media++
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
	sort.Slice(dirs, func(i, j int) bool { return strings.ToLower(dirs[i].Name) < strings.ToLower(dirs[j].Name) })
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8) // NFS: parallel zählen
	for i := range dirs {
		wg.Add(1)
		go func(d *libDir) {
			defer wg.Done()
			sem <- struct{}{}
			d.Files, d.Media, d.Size = dirStats(filepath.Join(root, d.Name))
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

// mergeDirs verschiebt den Inhalt der Quellordner in den Zielordner und entfernt die leeren Quellordner.
// Liegt eine Datei schon gleich groß im Ziel, ist es ein Duplikat und wird gelöscht; bei anderer Größe bleibt sie liegen.
func (a *App) mergeDirs(cat, target string, sources []string) (mergeResult, error) {
	res := mergeResult{Kept: []string{}}
	root, err := a.libPath(cat)
	if err != nil {
		return res, err
	}
	target = strings.TrimSpace(target)
	if target == "" || safe(target) != target || !validName(target) {
		return res, errors.New(`Ungültiger Zielname (keine / \ : * ? " < > | und nicht mit Punkt beginnen oder enden).`)
	}
	var srcs []string
	seen := map[string]bool{}
	for _, s := range sources {
		if s == target || seen[s] {
			continue
		}
		seen[s] = true
		p, err := a.libPath(cat, s)
		if err != nil {
			return res, err
		}
		srcs = append(srcs, p)
	}
	if len(srcs) == 0 {
		return res, errors.New("Mindestens ein anderer Ordner muss ausgewählt sein.")
	}
	dst := filepath.Join(root, target)
	res.Target = cat + "/" + target
	names := make([]string, len(srcs))
	for i, s := range srcs {
		names[i] = filepath.Base(s)
	}
	if fi, err := os.Lstat(dst); err != nil { // neuer Name: ersten Ordner umbenennen, Rest hineinführen
		if err := os.Rename(srcs[0], dst); err != nil {
			return res, err
		}
		res.Removed++
		srcs = srcs[1:]
	} else if !fi.IsDir() {
		return res, fmt.Errorf("%s ist kein Ordner.", target)
	}
	for _, src := range srcs {
		var files, dirs []string
		filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() {
				dirs = append(dirs, p)
			} else {
				files = append(files, p)
			}
			return nil
		})
		sort.Strings(files)
		for _, f := range files {
			rel, _ := filepath.Rel(src, f)
			shown := filepath.Base(src) + "/" + filepath.ToSlash(rel)
			to := filepath.Join(dst, rel)
			if exists(to) {
				ti, e1 := os.Lstat(to)
				fi, e2 := os.Lstat(f)
				if e1 == nil && e2 == nil && ti.Mode().IsRegular() && fi.Mode().IsRegular() && ti.Size() == fi.Size() {
					if err := os.Remove(f); err == nil {
						res.Dupes++
						continue
					}
				}
				res.Kept = append(res.Kept, shown)
				continue
			}
			if err := os.MkdirAll(filepath.Dir(to), 0o775); err != nil {
				res.Kept = append(res.Kept, shown+": "+err.Error())
				continue
			}
			if err := moveFile(f, to); err != nil {
				res.Kept = append(res.Kept, shown+": "+err.Error())
				continue
			}
			res.Moved++
		}
		for i := len(dirs) - 1; i >= 0; i-- { // tiefste zuerst, zuletzt der Ordner selbst
			os.Remove(dirs[i])
		}
		if !exists(src) {
			res.Removed++
		}
	}
	log.Printf("Mediathek: %v -> %s: %d verschoben, %d Duplikate, %d liegen geblieben", names, res.Target, res.Moved, res.Dupes, len(res.Kept))
	a.libInvalidate()
	return res, nil
}

// moveFile: Rename, über Dateisystemgrenzen hinweg Kopieren + Löschen.
func moveFile(src, dst string) error {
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
	out, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fi.Mode().Perm())
	if err != nil {
		return err
	}
	_, err = out.ReadFrom(in)
	if err == nil {
		err = out.Sync()
	}
	if e := out.Close(); err == nil {
		err = e
	}
	if err == nil {
		if st, e := os.Stat(tmp); e != nil || st.Size() != fi.Size() {
			err = errors.New("Größe stimmt nach dem Kopieren nicht")
		}
	}
	if err == nil {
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
			out["folders"], out["dups"] = dirs, dups
		}
		js(w, 200, out)
	})
	post("/api/library/merge", func(w http.ResponseWriter, r *http.Request) {
		if a.jobRunning() || a.busy() {
			js(w, 409, M{"error": "Während des Kopierens nicht möglich."})
			return
		}
		b := body(r)
		res, err := a.mergeDirs(str(b["cat"]), str(b["target"]), strs(b["sources"], 500))
		if err != nil {
			js(w, 400, M{"error": err.Error()})
			return
		}
		js(w, 200, res)
	})
}
