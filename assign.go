package main

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Zuweisen im Dateimanager: einem Titel-Ordner (oder einer losen Filmdatei) im Ziel Name, Jahr und ID geben.
// Ordner werden wie beim Abgleich umbenannt (lmApply), bei anderer Kategorie zusätzlich verschoben.

var reNfoID = regexp.MustCompile(`(?i)<(tmdb|tvdb)id>\s*(\d+)\s*<|<uniqueid[^>]*type="(tmdb|tvdb)"[^>]*>\s*(\d+)\s*<`)

// nfoConflict nennt eine vorhandene NFO im Ordner, die eine andere ID derselben Quelle enthält (Jellyfin liest NFOs zuerst).
func nfoConflict(dir, id string) string {
	src, num := "tmdb", id
	if strings.HasPrefix(id, "tvdb:") {
		src, num = "tvdb", id[5:]
	}
	if num == "" {
		return ""
	}
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if e.IsDir() || lowerExt(e.Name()) != ".nfo" {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		for _, m := range reNfoID.FindAllStringSubmatch(string(b), -1) {
			if strings.EqualFold(m[1]+m[3], src) && m[2]+m[4] != num {
				return e.Name()
			}
		}
	}
	return ""
}

// assignMovieFile legt für eine lose Filmdatei einen Ordner an und verschiebt sie samt gleichnamiger Beidateien.
func (a *App) assignMovieFile(cat, file, toCat, name, year, id string) (string, error) {
	if toCat != "Filme" {
		return "", errors.New("Einzelne Dateien lassen sich nur als Film zuweisen. Folgen einer Serie bitte zuerst in einen Ordner legen.")
	}
	if ext := lowerExt(file); !videoExt[ext] || subExt[ext] {
		return "", errors.New("Das ist keine Videodatei.")
	}
	base := showName(pretty(name), year)
	folder := base + idTag(id)
	src, dir := filepath.Join(a.target, cat), filepath.Join(a.target, toCat, folder)
	if exists(dir) {
		return "", fmt.Errorf("Zielordner existiert schon: %s. Bitte Duplikate prüfen.", folder)
	}
	if err := os.MkdirAll(dir, 0o775); err != nil {
		return "", err
	}
	ext := filepath.Ext(file)
	if err := os.Rename(filepath.Join(src, file), filepath.Join(dir, base+ext)); err != nil {
		os.Remove(dir)
		return "", err
	}
	// Untertitel, NFO und Bilder mit gleichem Namen ("Film.de.srt") mitnehmen, andere Videos bleiben liegen
	stm := strings.TrimSuffix(file, ext)
	ents, _ := os.ReadDir(src)
	for _, e := range ents {
		n := e.Name()
		x := lowerExt(n)
		if !e.IsDir() && strings.HasPrefix(n, stm+".") && (subExt[x] || !videoExt[x]) {
			if err := os.Rename(filepath.Join(src, n), filepath.Join(dir, base+n[len(stm):])); err != nil {
				log.Printf("Zuweisen: %s nicht verschoben: %v", n, err)
			}
		}
	}
	return folder, nil
}

// assign: cat/name ist der Titel im Ziel. -> neuer Ordnername, Hinweis
func (a *App) assign(cat, name, toCat, title, year, idval string) (string, string, error) {
	if err := a.fmLocked(); err != nil {
		return "", "", err
	}
	title, idval = strings.TrimSpace(title), strings.TrimSpace(idval)
	if safe(pretty(title)) == "" {
		return "", "", errors.New("Bitte einen Namen angeben.")
	}
	if idval != "" && idNorm(idval) == "" {
		return "", "", errors.New("Ungültige ID. Erlaubt sind z. B. 12609 oder tvdb:81189.")
	}
	if y := strings.TrimSpace(year); y != "" && yearOf(y) == "" {
		return "", "", errors.New("Ungültiges Jahr.")
	}
	year = yearOf(year)
	if !validName(cat) || !validName(name) {
		return "", "", errors.New("Ungültiger Pfad.")
	}
	if toCat == "" {
		toCat = cat
	}
	if toCat != cat && catIndex(toCat) < 0 {
		return "", "", fmt.Errorf("Unbekannte Kategorie: %s", toCat)
	}
	// Der Abgleich schreibt am Ende seinen eigenen Stand zurück und würde die Zuweisung überschreiben
	lm.mu.Lock()
	run := lm.running
	lm.mu.Unlock()
	if run {
		return "", "", errors.New("Der Abgleich läuft gerade, bitte danach zuweisen.")
	}
	fi, err := os.Lstat(filepath.Join(a.target, cat, name))
	if err != nil {
		return "", "", errors.New("Nicht mehr vorhanden, bitte neu laden.")
	}
	var folder string
	if fi.IsDir() {
		t, y, _ := parseLibFolder(name)
		// Ohne alte ID: lmApply würde sie sonst behalten, wenn der neue Titel keine hat
		folder, err = a.lmApply(LibItem{Cat: cat, Folder: name, Title: t, Year: y}, toCat, title, year, idval)
	} else if fi.Mode().IsRegular() {
		folder, err = a.assignMovieFile(cat, name, toCat, title, year, idval)
	} else {
		err = errors.New("Links lassen sich nicht zuweisen.")
	}
	if err != nil {
		return "", "", err
	}
	st := a.lmLoad()
	delete(st.Items, cat+"/"+name)
	it := LibItem{Path: toCat + "/" + folder, Cat: toCat, Folder: folder, Title: pretty(title), Year: year, ID: idNorm(idval),
		Status: "ok", T: time.Now().Format("2006-01-02 15:04:05")}
	st.Items[it.Path] = it
	a.save("libmatch.json", st)
	a.ownMoved(cat+"/"+name, it.Path)
	a.libInvalidate()
	log.Printf("Dateien: zugewiesen %s/%s -> %s", cat, name, it.Path)
	note := ""
	if n := nfoConflict(filepath.Join(a.target, toCat, folder), it.ID); n != "" {
		note = "Im Ordner liegt noch " + n + " mit einer anderen ID. Jellyfin liest diese zuerst, also am besten löschen."
	}
	return folder, note, nil
}

func (a *App) assignRoutes(post func(string, http.HandlerFunc)) {
	post("/api/library/assign", func(w http.ResponseWriter, r *http.Request) {
		b := body(r)
		f, note, err := a.assign(str(b["cat"]), str(b["name"]), str(b["to"]), str(b["title"]), str(b["year"]), str(b["id"]))
		if err != nil {
			js(w, 400, M{"error": err.Error()})
			return
		}
		js(w, 200, M{"ok": true, "folder": f, "note": note})
	})
}
