package main

import (
	"reflect"
	"testing"
)

func TestEpFromName(t *testing.T) {
	for name, want := range map[string][2]any{
		"Show (2003) - S01E02.mkv":      {1, []int{2}},
		"Show - S02E05-E06 - 1080p.mkv": {2, []int{5, 6}},
		"show.1x07.german.mkv":          {1, []int{7}},
	} {
		s, e, ok := epFromName(name)
		if !ok || s != want[0].(int) || !reflect.DeepEqual(e, want[1].([]int)) {
			t.Errorf("%s: %d %v %v", name, s, e, ok)
		}
	}
	if _, _, ok := epFromName("Film (2020).mkv"); ok {
		t.Error("Film als Folge erkannt")
	}
}

func TestEpGaps(t *testing.T) {
	h := epHave{}
	h.add(1, []int{1, 2, 4, 7})
	h.add(3, []int{1})
	h.add(0, []int{1}) // Specials zählen nicht
	g := epGaps(h, nil)
	want := []string{"S01E03", "S01E05–E06", "S02"}
	if !reflect.DeepEqual(g.Missing, want) || g.NMiss != 4 || g.Seasons != 2 || g.Eps != 5 || g.Src != "lokal" {
		t.Errorf("lokal: %+v", g)
	}
	g = epGaps(h, &epOff{Aired: map[int]int{1: 8, 2: 3, 3: 1}, Src: "TMDB"})
	want = []string{"S01E03", "S01E05–E06", "S01E08", "S02"}
	if !reflect.DeepEqual(g.Missing, want) || g.NMiss != 7 || g.Src != "TMDB" {
		t.Errorf("TMDB: %+v", g)
	}
	h2 := epHave{}
	h2.add(1, []int{1, 2})
	if g := epGaps(h2, &epOff{Aired: map[int]int{1: 2}}); len(g.Missing) != 0 || g.NMiss != 0 {
		t.Errorf("vollständig: %+v", g)
	}
}
