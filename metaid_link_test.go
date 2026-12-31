package main

import "testing"

func TestTVDBLink(t *testing.T) {
	for in, want := range map[string]string{
		"https://thetvdb.com/series/breaking-bad":         "breaking-bad",
		"https://www.thetvdb.com/dereferrer/series/81189": "81189",
	} {
		x, ok := parseIDQuery(in)
		if !ok || x.src != "tvdb" || x.id != want || !x.only {
			t.Errorf("%s: %+v", in, x)
		}
	}
}
