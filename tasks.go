package main

import (
	"path"
	"sort"
	"strings"
	"time"
)

// „Braucht dich“: alles, was ohne den Nutzer nicht weitergeht, in einer Liste.

const taskStuck = 6 * 3600 // Archive, denen so lange Teile fehlen, gelten als hängend

func noIDMsg(s string) bool { return strings.HasPrefix(s, "keine TMDB-/TVDB-ID") }

func (a *App) tasks() M {
	hid := a.hidden()
	all := []M{}
	add := func(kind, key string, m M) {
		m["kind"], m["key"] = kind, "task:"+kind+":"+key
		all = append(all, m)
	}

	pkgs := map[string]M{}
	loading := map[string]bool{}
	var order []string
	a.dl.mu.Lock()
	for _, it := range a.dl.f.Items {
		switch it.Status {
		case "lädt", "wartet":
			loading[it.Pkg] = true
		case "fehler":
			if pkgs[it.Pkg] == nil {
				pkgs[it.Pkg] = M{"pkg": it.Pkg, "n": 0, "msg": it.Err}
				order = append(order, it.Pkg)
			}
			pkgs[it.Pkg]["n"] = pkgs[it.Pkg]["n"].(int) + 1
		}
	}
	a.dl.mu.Unlock()

	a.ex.mu.Lock()
	for _, e := range a.ex.m {
		m := M{"id": e.ID, "name": e.Name, "dir": e.Dir, "msg": e.Msg}
		switch {
		case e.State == "passwort":
			add("pw", e.ID, m)
		case e.State == "fehler":
			add("archiv", e.ID, m)
		case e.State == "unvollständig" && now()-max(e.Newest, e.Found) > taskStuck && len(loading) == 0:
			add("archiv", e.ID, m)
		}
	}
	a.ex.mu.Unlock()
	for _, p := range order {
		add("dl", p, pkgs[p])
	}

	cm, bl := a.copied(), a.exBlocks()
	for _, rel := range walkFiles(a.source) {
		n := path.Base(rel)
		if !videoExt[lowerExt(n)] || reSample.MatchString(n) || hiddenRel(rel) || exBlocked(rel, bl) || a.isCopied(cm, rel) || a.guessCategory(rel) != "" {
			continue
		}
		add("sort", rel, M{"name": n, "dir": path.Dir(rel)})
	}

	titles, live, searching := a.libTitles(), map[string]bool{}, 0
	for _, it := range titles {
		live[it.Path] = true
		if it.ID != "" {
			continue
		}
		e := a.idxGet(it.Path)
		if e.T == 0 { // noch nicht gesucht
			searching++
			continue
		}
		c := e.Cands
		if c == nil {
			c = []AutoCand{}
		}
		t, y := searchName(it.Cat, it.Folder)
		add("id", it.Path, M{"cat": it.Cat, "name": it.Folder, "title": t, "year": y, "cands": c})
	}
	for p, x := range a.posterProblems() {
		if live[p] && !noIDMsg(x.Msg) {
			add("poster", p, M{"cat": x.Cat, "name": x.Name, "msg": x.Msg})
		}
	}

	sort.SliceStable(all, func(i, j int) bool { return natLess(all[i]["key"].(string), all[j]["key"].(string)) })
	n, nh := 0, 0
	for _, t := range all {
		if hid[t["key"].(string)] {
			t["hid"] = true
			nh++
		} else {
			n++
		}
	}
	a.tasksMu.Lock()
	a.tasksN = n
	a.tasksMu.Unlock()
	return M{"items": all, "n": n, "hidden": nh, "searching": searching, "t": time.Now().Unix()}
}

func (a *App) taskCount() int {
	a.tasksMu.Lock()
	defer a.tasksMu.Unlock()
	return a.tasksN
}
