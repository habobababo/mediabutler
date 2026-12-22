# MediaButler

Self-hosted Web-Tool in Go (stdlib + regexp2), das Downloads in Filme, Serien, Anime und Dokus sortiert und auf ein NFS-Share kopiert. Alle UI-Texte und die Kommunikation sind Deutsch.

## Betrieb
- `docker compose up -d --build` (Image enthält ffmpeg und 7zz).
- Pfade: Quelle `/mnt/share/media/downloads` -> `/incoming`, Ziel `/mnt/share/media` -> `/media`, Einstellungen in `./data` -> `/data`.
- Umgebungsvariablen: SOURCE_DIR, TARGET_DIR, DATA_DIR, PUBLIC_URL, AUTH_USER/AUTH_PASS, API_KEY, MIN_AGE, WATCH_INTERVAL, MOVE_AFTER.
- Update: auf `main` pushen (Workflow baut das Release), dann Update-Knopf in den Einstellungen.

## Aufbau
- `main.go` Routen, Auth, eingebettete UI (`web/`); `handlers.go` API; `engine.go` Scan, Warteschlange, Kopier-Job, Aufräumen.
- `names.go` Erkennung/Benennung (Regexe mit regexp2 wegen Lookaround), Test gegen `testdata/golden.json`.
- `store.go` JSON-Persistenz in DATA_DIR; `cron.go` Zeitplan; `extract.go` 7-Zip; `volumes.go` Teilnummern und Vollständigkeitsprüfung der Download-Pakete (Lücken, RAR-Endblock, sonst Größenvergleich); `dupes.go` Duplikate (eine Liste mit Trennzeile je Gruppe, „Ignorieren“ in `dupes_ignore.json`, Schlüssel = sortierte Dateipfade), Abgleich, ffprobe-Analyse; `library.go` Mediathek (Ordner im Ziel anzeigen, Doppelte zusammenführen; das Zusammenführen läuft als `batch.Merge` in der Kopier-Warteschlange); `episodes.go` fehlende Staffeln/Folgen in der Mediathek (Lücken lokal, mit ID gegen TMDB/TVDB, Cache `episodes.json`); `epnames.go` Folgentitel von TMDB/TVDB (automatisch beim Kopieren, Schalter `ep_titles`; auf Knopfdruck mit Vorschau in Mediathek/Dateimanager über `/api/library/episodes/plan|apply`) und Folgen-NFOs; `files.go` Dateimanager (Unterreiter „Dateien" der Mediathek: Quelle/Ziel durchsuchen, Hoch-/Herunterladen, Ordner als ZIP, Pfade über `fmPath` gegen Ausbruch geprüft); `assign.go` Film/Serie im Dateimanager zuweisen (nutzt `lmApply` aus `libmatch.go`); `poster.go` Poster (Bild im Ordner, sonst TMDB/TVDB, Cache `DATA_DIR/posters`) und Detailansicht `/api/library/item`; `notify.go` Telegram, Wächter, Jellyfin; `meta.go` Metadaten-Suche; `update.go` Selbst-Update; `check.go` Titel-Abgleich für das Browser-Plugin (`POST /api/library/check`, API-Key erlaubt; Status have/better/part/missing), dazu `chrome-extension/content.js` (Abzeichen auf Webseiten, Schalter im Popup).
- Oberfläche: `web/page.html` (Sidebar am Desktop, Drawer am Handy). 6 Bereiche in der Navigation, Unterreiter über `GROUPS` in `show()` (`.subtabs`), schmale Statusleiste `.status`, Symbole als SVG-Sprite (`#i-<name>`), heller Modus über `prefers-color-scheme`, Aktionen für Auswahlen in `.selbar`. Schriftstufen 11/12/13/14/15 px. Mediathek als Kacheln (Poster) oder Liste, Klick öffnet die Detailansicht (`openItem`). Mediathek-Livesuche im Kopf jeder Seite (`#lsq` in `header.status`, `lsDraw`, nutzt `/api/library/names`), Befehlssuche Strg+K (`CMDS`), `/` Suchfeld, Alt+1…6 Bereiche.
- Build ohne Netz: `go mod vendor` ist eingecheckt; lokal `GOFLAGS=-mod=mod`.
