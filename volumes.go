package main

import (
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Teilnummern mehrteiliger Archive im Download-Manager und die Prüfung, ob ein Paket vollständig ist.

var (
	reVolPart  = regexp.MustCompile(`(?i)^(.+)\.part(\d{1,4})\.(?:rar|zip|7z)$`)
	reVolSplit = regexp.MustCompile(`^(.+)\.(\d{3})$`)
	reVolOld   = regexp.MustCompile(`(?i)^(.+)\.([rs])(\d{2,3})$`)
	reVolZ     = regexp.MustCompile(`(?i)^(.+)\.z(\d{2,3})$`)
)

// Was das Dateiende eines RAR-Teils über die Folge sagt.
const (
	volUnknown = 0
	volLast    = 1 // letzter Teil
	volMore    = 2 // danach kommt noch ein Teil
)

// volName zerlegt einen Dateinamen in Archiv und Teilnummer. num 0 = "x.zip": bei x.z01, x.z02 … der letzte Teil, sonst ein Einzelarchiv.
func volName(name string) (kind, base string, num int, ok bool) {
	low := strings.ToLower(name)
	if m := reVolPart.FindStringSubmatch(name); m != nil {
		return "part", m[1], atoi(m[2]), true
	}
	if m := reVolSplit.FindStringSubmatch(name); m != nil {
		return "split", m[1], atoi(m[2]), true
	}
	if m := reVolOld.FindStringSubmatch(name); m != nil { // x.rar = 1, x.r00 = 2 … x.r99 = 101, x.s00 = 102
		n := atoi(m[3]) + 2
		if strings.EqualFold(m[2], "s") {
			n += 100
		}
		return "rar", m[1], n, true
	}
	if m := reVolZ.FindStringSubmatch(name); m != nil {
		return "zip", m[1], atoi(m[2]), true
	}
	if strings.HasSuffix(low, ".rar") {
		return "rar", name[:len(name)-4], 1, true
	}
	if strings.HasSuffix(low, ".zip") {
		return "zip", name[:len(name)-4], 0, true
	}
	return "", "", 0, false
}

// rarEnd liest den Endblock eines RAR-Teils (RAR4 und RAR5, per CRC geprüft). Bei verschlüsselten Dateinamen bleibt es unbekannt.
func rarEnd(p string) int {
	f, err := os.Open(p)
	if err != nil {
		return volUnknown
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return volUnknown
	}
	b := make([]byte, min(st.Size(), 64))
	if _, err := f.ReadAt(b, st.Size()-int64(len(b))); err != nil && err != io.EOF {
		return volUnknown
	}
	end := func(more bool) int {
		if more {
			return volMore
		}
		return volLast
	}
	for i := len(b) - 7; i >= 0; i-- {
		if h := b[i:]; h[2] == 0x7b {
			if n := int(binary.LittleEndian.Uint16(h[5:])); n >= 7 && n <= len(h) && uint16(crc32.ChecksumIEEE(h[2:n])) == binary.LittleEndian.Uint16(h) {
				return end(h[3]&1 != 0)
			}
		}
		if h := b[i:]; len(h) >= 8 && h[4] == 3 && h[5] == 5 && crc32.ChecksumIEEE(h[4:8]) == binary.LittleEndian.Uint32(h) {
			return end(h[7]&1 != 0)
		}
	}
	return volUnknown
}

// dlPart ist eine Zeile der Teileliste.
type dlPart struct {
	Name    string `json:"name"`
	Size    int64  `json:"size"`
	Part    int    `json:"part,omitempty"` // 0 = kein mehrteiliges Archiv
	Of      int    `json:"of,omitempty"`   // höchste bekannte Teilnummer
	Missing bool   `json:"missing,omitempty"`
	Vol     int    `json:"-"`
	id      int
	open    bool
	key     string
}

// dlCheck: State ok | missing | maybe | open (noch nicht fertig geladen)
type dlCheck struct {
	State string   `json:"state"`
	Msgs  []string `json:"msgs"`
}

const maxMissing = 200 // Schutz vor Ausreißern wie x.part9999.rar

// checkParts vergibt Teilnummern, sortiert danach und prüft jedes Archiv auf fehlende Teile (fehlende stehen als eigene Zeilen in der Liste).
func checkParts(in []dlPart) ([]dlPart, dlCheck) {
	type set struct {
		kind, base string
		idx        map[int]int // Teilnummer -> Zeile
		main       []int       // x.zip
		max        int
	}
	parts := append([]dlPart{}, in...)
	sets := map[string]*set{}
	var order []string
	unnamed, open := false, false
	for i := range parts {
		p := &parts[i]
		unnamed = unnamed || p.Name == ""
		open = open || p.open
		p.key = strings.ToLower(p.Name)
		kind, base, num, ok := volName(p.Name)
		if !ok {
			continue
		}
		p.key = strings.ToLower(base) + "\x00" + kind
		s := sets[p.key]
		if s == nil {
			s = &set{kind: kind, base: base, idx: map[int]int{}}
			sets[p.key] = s
			order = append(order, p.key)
		}
		if kind == "zip" && num == 0 {
			s.main = append(s.main, i)
			continue
		}
		p.Part = num
		s.idx[num] = i
		s.max = max(s.max, num)
	}
	var lost, maybe []string
	for _, k := range order {
		s := sets[k]
		if s.max == 0 { // einzelne ZIP-Datei
			continue
		}
		pre := ""
		if len(order) > 1 {
			pre = s.base + ": "
		}
		var miss []int
		for n := 1; n <= s.max && len(miss) < maxMissing; n++ {
			if _, ok := s.idx[n]; !ok {
				miss = append(miss, n)
			}
		}
		last := parts[s.idx[s.max]]
		if s.kind == "zip" { // x.zip ist der letzte Teil
			s.max++
			for _, i := range s.main {
				parts[i].Part = s.max
			}
			if len(s.main) == 0 {
				miss = append(miss, s.max)
			}
		} else if last.Vol == volMore {
			s.max++
			miss = append(miss, s.max)
			if !unnamed {
				lost = append(lost, fmt.Sprintf("%sNach Teil %d folgt laut Archiv mindestens ein weiterer Teil.", pre, s.max-1))
			}
		} else if last.Vol == volUnknown && !last.open {
			// Alle Teile außer dem letzten sind gleich groß. Ist der letzte auch so groß, fehlt vermutlich einer danach.
			var big int64
			for n, i := range s.idx {
				if n != s.max {
					big = max(big, parts[i].Size)
				}
			}
			if len(s.idx) == 1 {
				maybe = append(maybe, pre+"Nur ein Teil vorhanden, ob weitere dazugehören, ist nicht erkennbar.")
			} else if last.Size >= big {
				maybe = append(maybe, fmt.Sprintf("%sTeil %d ist so groß wie die anderen, danach könnte noch ein Teil fehlen.", pre, s.max))
			}
		}
		for i := range parts {
			if parts[i].key == k {
				parts[i].Of = s.max
			}
		}
		if s.kind == "rar" && s.max == 1 { // einzelne RAR-Datei
			parts[s.idx[1]].Part, parts[s.idx[1]].Of = 0, 0
			if last.Vol == volUnknown && len(maybe) > 0 {
				maybe = maybe[:len(maybe)-1]
			}
		}
		if len(miss) > 0 && !unnamed {
			var t []string
			for i, n := range miss {
				if i == 10 {
					t = append(t, fmt.Sprintf("… (%d insgesamt)", len(miss)))
					break
				}
				t = append(t, fmt.Sprint(n))
			}
			w := "Teil %s fehlt"
			if len(miss) > 1 {
				w = "Teile %s fehlen"
			}
			lost = append(lost, pre+fmt.Sprintf(w, strings.Join(t, ", ")))
			for _, n := range miss {
				parts = append(parts, dlPart{Name: s.base, Part: n, Of: s.max, Missing: true, key: k})
			}
		}
	}
	sort.SliceStable(parts, func(i, j int) bool {
		a, b := parts[i], parts[j]
		if a.key != b.key {
			return a.key < b.key
		}
		if a.Part != b.Part {
			return a.Part < b.Part
		}
		return a.Name < b.Name
	})
	c := dlCheck{State: "ok", Msgs: append(append([]string{}, lost...), maybe...)}
	switch {
	case len(lost) > 0:
		c.State = "missing"
	case open:
		c.State, c.Msgs = "open", []string{}
	case len(maybe) > 0:
		c.State = "maybe"
	}
	return parts, c
}

func itemParts(items []*DLItem) []dlPart {
	out := make([]dlPart, 0, len(items))
	for _, it := range items {
		out = append(out, dlPart{Name: it.Name, Size: it.Size, Vol: it.Vol, id: it.ID, open: it.Status != "fertig"})
	}
	return out
}

// diskParts ergänzt Teile, die schon im Ordner liegen, aber nicht mehr in der Liste stehen (z. B. nach „Fertige entfernen“).
func diskParts(parts []dlPart, dir string) []dlPart {
	sets, have := map[string]bool{}, map[string]bool{}
	for _, p := range parts {
		have[strings.ToLower(p.Name)] = true
		if k, b, _, ok := volName(p.Name); ok {
			sets[k+"\x00"+strings.ToLower(b)] = true
		}
	}
	if len(sets) == 0 {
		return parts
	}
	es, _ := os.ReadDir(dir)
	for _, e := range es {
		k, b, _, ok := volName(e.Name())
		if !ok || e.IsDir() || have[strings.ToLower(e.Name())] || !sets[k+"\x00"+strings.ToLower(b)] {
			continue
		}
		if st, err := e.Info(); err == nil {
			parts = append(parts, dlPart{Name: e.Name(), Size: st.Size(), Vol: rarEnd(filepath.Join(dir, e.Name()))})
		}
	}
	return parts
}
