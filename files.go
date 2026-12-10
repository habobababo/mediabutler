package main

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// Dateimanager: Quelle und Ziel durchsuchen, Dateien hoch- und herunterladen (Ordner als ZIP),
// Ordner anlegen, umbenennen, löschen. Alle Pfade sind relativ zur Wurzel und dürfen sie nicht verlassen.

type fmEntry struct {
	Name  string `json:"name"`
	Dir   bool   `json:"dir"`
	Size  int64  `json:"size"`
	MTime int64  `json:"mtime"`
	Link  bool   `json:"link,omitempty"`
}

func (a *App) fmRoots() []M {
	return []M{{"id": "target", "label": "Bibliothek (Ziel)", "path": a.target}, {"id": "source", "label": "Downloads (Quelle)", "path": a.source}}
}

func (a *App) fmRoot(id string) (string, error) {
	switch id {
	case "target", "":
		return a.target, nil
	case "source":
		return a.source, nil
	}
	return "", errors.New("Unbekannte Wurzel")
}

// fmClean prüft einen relativen Pfad ("Serien/Foo"), "" ist die Wurzel.
func fmClean(rel string) (string, error) {
	rel = strings.Trim(strings.ReplaceAll(rel, `\`, "/"), "/")
	if rel == "" {
		return "", nil
	}
	for _, x := range strings.Split(rel, "/") {
		if x == "" || x == "." || x == ".." {
			return "", fmt.Errorf("Ungültiger Pfad: %s", rel)
		}
	}
	return rel, nil
}

// fmPath liefert den absoluten Pfad. Auch über Symlinks darf er die Wurzel nicht verlassen
// (geprüft am übergeordneten Ordner, das Element selbst darf ein Link sein und wird nicht verfolgt).
func (a *App) fmPath(root, rel string) (string, string, error) {
	base, err := a.fmRoot(root)
	if err != nil {
		return "", "", err
	}
	rel, err = fmClean(rel)
	if err != nil {
		return "", "", err
	}
	p := filepath.Join(base, filepath.FromSlash(rel))
	if rel == "" {
		return p, rel, nil
	}
	rb, err1 := filepath.EvalSymlinks(base)
	rp, err2 := filepath.EvalSymlinks(filepath.Dir(p))
	if err1 != nil || err2 != nil {
		return "", "", fmt.Errorf("Ordner nicht gefunden: %s", path.Dir(rel))
	}
	if rp != rb && !strings.HasPrefix(rp, rb+string(filepath.Separator)) {
		return "", "", errors.New("Pfad außerhalb des erlaubten Bereichs")
	}
	return p, rel, nil
}

// fmName prüft einen einzelnen Datei-/Ordnernamen.
func fmName(n string) (string, error) {
	n = strings.TrimSpace(n)
	if n == "" || n == "." || n == ".." || strings.ContainsAny(n, "/\\\x00") || len(n) > 255 {
		return "", fmt.Errorf("Ungültiger Name: %s", n)
	}
	return n, nil
}

func (a *App) fmList(root, rel string) ([]fmEntry, error) {
	p, _, err := a.fmPath(root, rel)
	if err != nil {
		return nil, err
	}
	ents, err := os.ReadDir(p)
	if err != nil {
		return nil, fmt.Errorf("Ordner nicht lesbar: %v", errors.Unwrap(err))
	}
	out := make([]fmEntry, 0, len(ents))
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".") {
			continue
		}
		fe := fmEntry{Name: e.Name(), Dir: e.IsDir(), Link: e.Type()&fs.ModeSymlink != 0}
		if i, err := os.Stat(filepath.Join(p, e.Name())); err == nil { // Links verfolgen für Typ und Größe
			fe.Dir, fe.Size, fe.MTime = i.IsDir(), i.Size(), i.ModTime().Unix()
		}
		if fe.Dir {
			fe.Size = 0
		}
		out = append(out, fe)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Dir != out[j].Dir {
			return out[i].Dir
		}
		return natLess(out[i].Name, out[j].Name)
	})
	return out, nil
}

func attachment(w http.ResponseWriter, name string, inline bool) {
	d := "attachment"
	if inline {
		d = "inline"
	}
	w.Header().Set("Content-Disposition", mime.FormatMediaType(d, map[string]string{"filename": name}))
}

func (a *App) hFmDownload(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	p, rel, err := a.fmPath(q.Get("root"), q.Get("path"))
	if err == nil && rel == "" {
		err = errors.New("Die Wurzel lässt sich nicht als Ganzes herunterladen")
	}
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	fi, err := os.Stat(p)
	if err != nil {
		http.Error(w, "Nicht gefunden", 404)
		return
	}
	if fi.IsDir() {
		a.fmZip(w, p, fi.Name())
		return
	}
	f, err := os.Open(p)
	if err != nil {
		http.Error(w, "Nicht lesbar", 403)
		return
	}
	defer f.Close()
	attachment(w, fi.Name(), q.Get("inline") == "1")
	http.ServeContent(w, r, fi.Name(), fi.ModTime(), f) // Range: fortsetzbar, Videos im Browser spulbar
}

// fmZip streamt einen Ordner als ZIP ohne Kompression (Medien sind schon komprimiert, spart CPU).
func (a *App) fmZip(w http.ResponseWriter, dir, name string) {
	w.Header().Set("Content-Type", "application/zip")
	attachment(w, name+".zip", false)
	zw := zip.NewWriter(w)
	defer zw.Close()
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == dir {
			return nil
		}
		rel, _ := filepath.Rel(dir, p)
		rel = filepath.ToSlash(rel)
		info, err := d.Info()
		if err != nil {
			return nil
		}
		if d.IsDir() {
			_, err = zw.CreateHeader(&zip.FileHeader{Name: name + "/" + rel + "/", Modified: info.ModTime()})
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		f, err := os.Open(p)
		if err != nil {
			return nil
		}
		defer f.Close()
		h, _ := zip.FileInfoHeader(info)
		h.Name, h.Method = name+"/"+rel, zip.Store
		zf, err := zw.CreateHeader(h)
		if err != nil {
			return err
		}
		_, err = io.Copy(zf, f)
		return err // Abbruch durch den Browser beendet das Durchlaufen
	})
}

// hFmUpload: Rohdaten im Body (kein Multipart, damit große Dateien ohne Zwischenpuffer durchlaufen).
// ?root=&path=Ordner&name=Datei oder Unter/Ordner/Datei (Ordner-Upload), &overwrite=1 ersetzt vorhandene.
func (a *App) hFmUpload(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	dir, rel, err := a.fmPath(q.Get("root"), q.Get("path"))
	if err != nil {
		js(w, 400, M{"error": err.Error()})
		return
	}
	sub, err := fmClean(q.Get("name"))
	if err == nil && sub == "" {
		err = errors.New("Dateiname fehlt")
	}
	if err == nil {
		for _, x := range strings.Split(sub, "/") {
			if _, err = fmName(x); err != nil {
				break
			}
		}
	}
	if err != nil {
		js(w, 400, M{"error": err.Error()})
		return
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		js(w, 404, M{"error": "Zielordner nicht gefunden"})
		return
	}
	dst := filepath.Join(dir, filepath.FromSlash(sub))
	if fi, err := os.Lstat(dst); err == nil {
		if fi.IsDir() || q.Get("overwrite") != "1" {
			js(w, 409, M{"error": "Gibt es schon: " + sub, "exists": true})
			return
		}
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o775); err != nil {
		js(w, 500, M{"error": err.Error()})
		return
	}
	// .part: der Wächter und der Scan halten die Datei bis zum Abschluss für unfertig
	tmp := dst + ".part"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o664)
	if err != nil {
		js(w, 500, M{"error": err.Error()})
		return
	}
	n, err := io.CopyBuffer(f, r.Body, make([]byte, 1<<20))
	if err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err == nil && r.ContentLength >= 0 && n != r.ContentLength {
		err = fmt.Errorf("unvollständig (%d von %d Bytes)", n, r.ContentLength)
	}
	if err == nil {
		err = os.Rename(tmp, dst)
	}
	if err != nil {
		os.Remove(tmp)
		js(w, 500, M{"error": "Hochladen fehlgeschlagen: " + err.Error()})
		return
	}
	log.Printf("Dateien: hochgeladen %s/%s (%s)", q.Get("root"), path.Join(rel, sub), hsize(float64(n)))
	if q.Get("root") == "target" || q.Get("root") == "" {
		a.libInvalidate()
	}
	js(w, 200, M{"ok": true, "size": n})
}

// fmLocked: Umbenennen/Löschen nicht, solange kopiert wird (der Job könnte genau diese Dateien brauchen).
func (a *App) fmLocked() error {
	if a.jobRunning() || a.busy() {
		return errors.New("Während des Kopierens nicht möglich, bitte warten.")
	}
	return nil
}

func (a *App) fmRoutes(get, post func(string, http.HandlerFunc)) {
	get("/api/fm/list", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		ents, err := a.fmList(q.Get("root"), q.Get("path"))
		if err != nil {
			js(w, 400, M{"error": err.Error()})
			return
		}
		rel, _ := fmClean(q.Get("path"))
		js(w, 200, M{"roots": a.fmRoots(), "path": rel, "entries": ents})
	})
	get("/api/fm/download", a.hFmDownload)
	post("/api/fm/upload", a.hFmUpload)
	post("/api/fm/mkdir", func(w http.ResponseWriter, r *http.Request) {
		b := body(r)
		dir, _, err := a.fmPath(str(b["root"]), str(b["path"]))
		var n string
		if err == nil {
			n, err = fmName(str(b["name"]))
		}
		if err == nil {
			err = os.Mkdir(filepath.Join(dir, n), 0o775)
			if errors.Is(err, fs.ErrExist) {
				err = errors.New("Gibt es schon: " + n)
			}
		}
		if err != nil {
			js(w, 400, M{"error": err.Error()})
			return
		}
		js(w, 200, M{"ok": true})
	})
	post("/api/fm/rename", func(w http.ResponseWriter, r *http.Request) {
		b := body(r)
		err := a.fmLocked()
		var p, rel, n string
		if err == nil {
			p, rel, err = a.fmPath(str(b["root"]), str(b["path"]))
		}
		if err == nil && rel == "" {
			err = errors.New("Die Wurzel lässt sich nicht umbenennen")
		}
		if err == nil {
			n, err = fmName(str(b["name"]))
		}
		if err == nil {
			to := filepath.Join(filepath.Dir(p), n)
			if exists(to) && !strings.EqualFold(to, p) {
				err = errors.New("Gibt es schon: " + n)
			} else {
				err = os.Rename(p, to)
			}
		}
		if err != nil {
			js(w, 400, M{"error": err.Error()})
			return
		}
		a.libInvalidate()
		js(w, 200, M{"ok": true})
	})
	post("/api/fm/delete", func(w http.ResponseWriter, r *http.Request) {
		b := body(r)
		if err := a.fmLocked(); err != nil {
			js(w, 409, M{"error": err.Error()})
			return
		}
		root, n := str(b["root"]), 0
		var errs []string
		for _, x := range strs(b["paths"], 5000) {
			p, rel, err := a.fmPath(root, x)
			if err == nil && rel == "" {
				err = errors.New("Die Wurzel lässt sich nicht löschen")
			}
			if err == nil {
				err = os.RemoveAll(p)
			}
			if err != nil {
				errs = append(errs, x+": "+err.Error())
				continue
			}
			n++
			log.Printf("Dateien: gelöscht %s/%s", root, rel)
		}
		a.libInvalidate()
		js(w, 200, M{"ok": len(errs) == 0, "deleted": n, "errors": errs})
	})
}
