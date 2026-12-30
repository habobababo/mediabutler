# MediaButler

Self-hosted Web-Tool in Go: sortiert Downloads in Filme, Serien, Anime und Dokus, benennt sie nach Jellyfin-Schema und kopiert sie auf ein NFS-Share.
Ein statisches Binary, die Web-Oberfläche ist eingebettet.

## Funktionen
- Erkennung und Jellyfin-Benennung (`Titel (Jahr) - Tags.ext`, `Serie (Jahr)/Season 01/…`, TMDB-/TVDB-IDs), eigene Regeln, Gruppen und Zielordner
- Kopier-Warteschlange (`.part`, fsync, Größenprüfung), Zeitplan (Cron), Verschieben statt Kopieren, Aufräumen, Sample-Dateien werden gelöscht
- Entpacken von RAR/ZIP/7z (mehrteilig, Passwortliste, Hook für pyLoad)
- Duplikate und Abgleich der Neuzugänge mit der Bibliothek, Codec-Analyse (ffprobe)
- Mediathek: alle Kategorien und Ordner im Ziel, gleich klingende Ordner (`Two.and.a.Half.Men` / `Two and a Half Men (2003)`) erkennen und zusammenführen
- Folgentitel von TMDB/TVDB: beim Kopieren automatisch im Dateinamen (`Serie (Jahr) S01E02 - Titel - Tags.ext`) samt NFO je Folge, für vorhandene Serien per „Folgen benennen“ mit Vorschau (Mediathek und Dateimanager)
- Fehlende Staffeln und Folgen je Serie: mit TMDB-/TVDB-ID (Ordnername oder Abgleich) gegen die ausgestrahlten Folgen, sonst Lücken zwischen den vorhandenen
- Mediathek als Posterwand (Bilder aus dem Ordner oder von TMDB/TVDB) mit Detailansicht: Beschreibung, Staffeln mit vorhandenen und fehlenden Folgen, Dateien
- Suchen und springen mit Strg+K (Bereiche, Aktionen, Titel), `/` fokussiert das Suchfeld, Alt+1…7 wechselt den Bereich; heller und dunkler Modus nach Systemeinstellung
- Dateimanager (Mediathek → Dateien): Quelle und Ziel durchsuchen, Dateien und Ordner hochladen (auch per Ziehen), herunterladen (fortsetzbar, Ordner als ZIP), Ordner anlegen, umbenennen, löschen, Film oder Serie (TMDB/TVDB) zuweisen
- Aufgaben: fehlende Passwörter, hängende Archive, fehlgeschlagene Downloads, unklare Dateien, Titel ohne ID (mit Vorschlägen) und Poster-Hinweise in einer Liste
- Serienkalender: neue Folgen der eigenen Serien je Woche, dazu verpasste der letzten 60 Tage
- Filmreihen: fehlende Teile angefangener Reihen, auf Knopfdruck als Sammlung in Jellyfin
- Metadaten-Suche (TMDB, TVDB, AniList, MyAnimeList), Telegram-Meldungen, Jellyfin-Scan
- Speicherbalken, Login (Basic Auth), Update-Knopf (Release-Asset)

## Starten
    docker compose up -d --build

Konfiguration über Umgebungsvariablen in `docker-compose.yml` (SOURCE_DIR, TARGET_DIR, DATA_DIR, PUBLIC_URL, AUTH_USER/AUTH_PASS, API_KEY, MIN_AGE, WATCH_INTERVAL, MOVE_AFTER, JELLYFIN_*, TMDB_KEY, TVDB_KEY).
Einstellungen und Verlauf liegen als JSON in `./data`.

### Ohne Docker (LXC oder Server mit systemd)
`ffmpeg` installieren, `7zz` von 7-zip.org nach `/usr/local/bin` legen, das Release-Programm nach `/opt/mediabutler/mediabutler` und `deploy/mediabutler.service` nach `/etc/systemd/system/`. Die Umgebungsvariablen (auch `SOURCE_DIR=/incoming`, `TARGET_DIR=/media`, `DATA_DIR=/var/lib/mediabutler`) stehen in `/etc/mediabutler/mediabutler.env`. Der Update-Knopf funktioniert auch hier, systemd startet das Programm danach neu.

## Entwickeln
    go test ./...
    go build -o mediabutler .

Die Web-Oberfläche liegt in `web/page.html`. `testdata/golden.json` enthält Referenzfälle für die Benennung.

## Update-Knopf
Jeder Push auf `main` mit Code-Änderungen startet `.github/workflows/go-release.yml` (Tests, Build für amd64 und arm64, neues Release `v<Laufnummer>`).
Der Knopf in den Einstellungen lädt das passende Asset `mediabutler-linux-<arch>`, sichert die alte Datei (`DATA_DIR/mediabutler.bak`), ersetzt das Programm und beendet es; `restart: unless-stopped` startet den Container neu.
Ein neues Image (`docker compose build`) ersetzt solche Updates wieder. Für ein privates Repo braucht der Knopf ein Token mit Lesezugriff auf Contents.


## Download-Manager

Neuer Bereich „Downloads": HTTP/HTTPS-Links und ddownload.com (Premium per API-Key oder Login). Teile wie `.part01.rar` werden zu einem Paket gruppiert, Downloads sind wiederaufnehmbar (`.mbdl`-Datei bis zum Abschluss). Standard-Zielordner ist `<SOURCE_DIR>/Downloads`, dort sortiert und entpackt MediaButler danach wie gewohnt.

- **Cookies** (Hoster-Login) werden dauerhaft in `cookies.json` im Datenordner gespeichert. Zusätzlich lässt sich ein Cookie-Header aus dem Browser einfügen.
- **Click'n'Load**: Port `9666` veröffentlichen (`CNL_PORT`, `0` schaltet ihn ab) oder das Chrome-Plugin in `chrome-extension/` nutzen (Chrome → Erweiterungen → Entwicklermodus → „Entpackte Erweiterung laden"). Das Plugin leitet `127.0.0.1:9666` auf den Server um und bietet „An MediaButler senden" im Kontextmenü. Server-Adresse und `API_KEY` im Plugin eintragen.
- Testumgebung: `DDL_BASE` und `DDL_API` überschreiben die ddownload-Adressen.

### ddownload (Premium)

Die API liefert Direktlinks nur für eigene Dateien. Für fremde Links nutzt MediaButler wie pyLoad die Web-Anmeldung. Weil der Login ein Captcha hat, kommt die Sitzung aus dem Browser: Chrome-Plugin installieren, bei ddownload.com anmelden, die Cookies werden automatisch gesendet (oder per Button „Cookies senden“). Alternativ den Cookie-Header unter Einstellungen → Downloads einfügen. Die Cookies werden dauerhaft gespeichert. „Testen“ in den Einstellungen zeigt jeden Schritt.

### Laufende Serien

Eine Staffel muss nicht vollständig sein: Fertige Folgen lassen sich kopieren, auch wenn im selben Ordner andere Folgen noch laden oder Archivteile fehlen. Liegt die Serie schon in der Mediathek, kopiert MediaButler jede neue Folge automatisch nach, ohne auf den Zeitplan zu warten (Einstellungen → Verarbeitung → „Neue Folgen automatisch nachkopieren“, ab Werk an). Schon vorhandene Folgen, zwei Fassungen derselben Folge und ganz neue Serien startest du wie bisher selbst oder per Zeitplan.

### NFO-Dateien für Jellyfin

Nach dem Kopieren legt MediaButler zu Titeln mit bestätigter TMDB-/TVDB-ID eine NFO an: bei Filmen `<Datei>.nfo`, bei Serien `tvshow.nfo` im Serienordner (Titel, Jahr, Handlung, Genres, IDs). Vorhandene NFOs werden nie überschrieben. Abschalten mit `NFO=0`.

### Browser-Plugin installieren (Chrome, Edge, Brave, Opera)

Auf der Downloads-Seite „🧩 Browser-Plugin laden“ (oder `/api/dl/plugin.zip`). ZIP entpacken, `chrome://extensions` öffnen (Edge: `edge://extensions`), Entwicklermodus einschalten, „Entpackte Erweiterung laden“ und den Ordner wählen. Im Plugin Server-Adresse und API-Key eintragen. Danach landen Click'n'Load-Links automatisch bei MediaButler.

**Titel markieren (ab Plugin 1.1.0):** Auf Webseiten erkennt das Plugin Release-Namen (`Film.2024.German.1080p…`), Folgen (`S01E05`), Staffeln (`Staffel 2`) und Titel mit Jahr (`Film (2024)`) und fragt über `POST /api/library/check` (auch mit API-Key) bei MediaButler nach. Dahinter erscheint ein Abzeichen: ✓ vorhanden, ↑ vorhanden, aber in geringerer Auflösung, ◐ Serie vorhanden, Folge/Staffel fehlt, ✗ fehlt (nur bei eindeutigen Release-Namen). Im Plugin-Fenster lässt sich das ganz, nur für fehlende Titel oder je Seite abschalten. Titel ohne Jahr oder Release-Merkmale werden nicht geprüft.

### Docker-Image von GitHub

Bei jedem Push baut GitHub das Image für amd64 und arm64 und legt es in der GitHub Container Registry ab: `ghcr.io/habobababo/mediabutler:latest` (zusätzlich `:v<Build-Nr>`). Das Repo ist privat, daher einmalig am Server anmelden: `echo <Token mit read:packages> | docker login ghcr.io -u habobababo --password-stdin`. Dann `docker compose pull && docker compose up -d`.

### Schnellstart (plug and play)

Dateien `docker-compose.yml`, `.env.example` und `setup.sh` in einen Ordner legen, dann `./setup.sh`. Das Skript legt `.env` mit zufälligem Passwort und API-Key an, zeigt sie an und startet MediaButler. Ohne Skript: `.env.example` zu `.env` kopieren, ausfüllen, `docker compose up -d`. Ohne `AUTH_PASS` startet der Stack nicht (kein offener Zugang aus Versehen).
