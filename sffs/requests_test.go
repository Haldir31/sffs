package main

import (
	"path/filepath"
	"testing"
)

func TestRequestQueuedThenSearched(t *testing.T) {
	old := requests
	requests = &requestStore{items: map[string]*titleRequest{}, path: filepath.Join(t.TempDir(), "requests.json")}
	defer func() { requests = old }()
	k := gateKey{tmdb: 550}
	st := requests.add(k, "Fight Club", 1999, "test")
	if st.Status != "queued" || st.Key != "movie:550" {
		t.Fatalf("état : %+v", st)
	}
	r := requests.items[k.String()]
	if r == nil || r.Searches != 1 || r.LastSearch.IsZero() {
		t.Fatalf("demande : %+v", r)
	}
	if v := requests.view(); len(v) != 1 || v[0].Title != "Fight Club" {
		t.Fatalf("vue : %+v", v)
	}
}

func TestUnlockQuiet(t *testing.T) {
	g := &titleGate{enabled: true, unlocked: map[gateKey]unlockEntry{}, hidden: map[gateKey]string{{tmdb: 1}: "A"}, requests: make(chan gateKey, 4)}
	if n := g.unlockQuiet([]gateKey{{tmdb: 1}, {tmdb: 2}}, "nouveauté Usenet"); n != 2 {
		t.Fatalf("%d débloqués", n)
	}
	if n := g.unlockQuiet([]gateKey{{tmdb: 1}}, "x"); n != 0 || len(g.requests) != 0 {
		t.Fatal("déblocage répété ou rechargement demandé")
	}
	if !g.allow(false, 1, false, "A") {
		t.Fatal("titre débloqué masqué")
	}
}
