package main

import (
	"encoding/binary"
	"hash/crc32"
	"os"
	"path/filepath"
	"testing"
)

func TestCheckParts(t *testing.T) {
	f := func(n string, size int64, vol int) dlPart { return dlPart{Name: n, Size: size, Vol: vol} }
	for _, c := range []struct {
		name  string
		in    []dlPart
		state string
		rows  int
	}{
		{"komplett", []dlPart{f("a.part2.rar", 9, volMore), f("a.part10.rar", 3, volLast), f("a.part1.rar", 9, volMore), f("a.part3.rar", 9, 0), f("a.part4.rar", 9, 0), f("a.part5.rar", 9, 0), f("a.part6.rar", 9, 0), f("a.part7.rar", 9, 0), f("a.part8.rar", 9, 0), f("a.part9.rar", 9, 0)}, "ok", 10},
		{"Lücke", []dlPart{f("a.part01.rar", 9, 0), f("a.part03.rar", 3, volLast)}, "missing", 3},
		{"Ende fehlt", []dlPart{f("a.part01.rar", 9, volMore), f("a.part02.rar", 9, volMore)}, "missing", 3},
		{"Ende unklar", []dlPart{f("a.7z.001", 9, 0), f("a.7z.002", 9, 0)}, "maybe", 2},
		{"7z komplett", []dlPart{f("a.7z.001", 9, 0), f("a.7z.002", 4, 0)}, "ok", 2},
		{"alt", []dlPart{f("a.rar", 9, volMore), f("a.r00", 9, volMore), f("a.r01", 4, volLast)}, "ok", 3},
		{"alt ohne .rar", []dlPart{f("a.r00", 9, volMore), f("a.r01", 4, volLast)}, "missing", 3},
		{"zip ohne .zip", []dlPart{f("a.z01", 9, 0), f("a.z02", 9, 0)}, "missing", 3},
		{"zip", []dlPart{f("a.z01", 9, 0), f("a.zip", 9, 0)}, "ok", 2},
		{"einzeln", []dlPart{f("a.rar", 9, 0), f("b.zip", 9, 0), f("c.mkv", 9, 0)}, "ok", 3},
		{"offen", []dlPart{f("a.part1.rar", 9, volMore), {Name: "a.part2.rar", open: true}}, "open", 2},
		{"Namen unbekannt", []dlPart{f("a.part2.rar", 9, volLast), {open: true}}, "open", 2},
	} {
		p, r := checkParts(c.in)
		if r.State != c.state || len(p) != c.rows {
			t.Errorf("%s: %+v, %d Zeilen: %+v", c.name, r, len(p), p)
		}
		for i := 1; i < len(p); i++ {
			if p[i].key == p[i-1].key && p[i].Part < p[i-1].Part {
				t.Errorf("%s: falsch sortiert", c.name)
			}
		}
	}
}

func TestRarEnd(t *testing.T) {
	r5 := func(fl byte) []byte {
		b := []byte{3, 5, 4, fl}
		return append(binary.LittleEndian.AppendUint32(nil, crc32.ChecksumIEEE(b)), b...)
	}
	for _, c := range []struct {
		b    []byte
		want int
	}{
		{[]byte{0xC4, 0x3D, 0x7B, 0x00, 0x40, 0x07, 0x00}, volLast}, // bekannter RAR4-Endblock
		{[]byte{0x1D, 0x77, 0x56, 0x51, 0x03, 0x05, 0x04, 0x00}, volLast},
		{r5(1), volMore},
		{[]byte("nix"), volUnknown},
	} {
		p := filepath.Join(t.TempDir(), "x.rar")
		os.WriteFile(p, append(make([]byte, 100), c.b...), 0o644)
		if g := rarEnd(p); g != c.want {
			t.Errorf("% x: %d statt %d", c.b, g, c.want)
		}
	}
}
