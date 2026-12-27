package main

import (
	"testing"
	"time"
)

func TestGateStrict(t *testing.T) {
	g := withGate(t)
	g.enabled, g.strict = true, true
	g.unlocked[gateKey{tmdb: 9}] = unlockEntry{Reason: "demande"}
	if !g.allow(false, 9, false) {
		t.Fatal("titre demandé sans Alkodiques ni Usenet : présenté")
	}
	if g.allow(false, 10, false) {
		t.Fatal("titre non demandé sans Alkodiques ni Usenet : masqué")
	}
	if !g.allow(false, 9, true) {
		t.Fatal("Alkodiques ou Usenet : présenté")
	}
}

// Une série dont un épisode est aux Alkodiques et un autre seulement en torrent.
func TestBuildShowStrict(t *testing.T) {
	info := &tvInfo{Name: "Essai", Year: 2020, Seasons: map[int]int{1: 2}}
	rows := []seriesRow{
		{id: "a", raw: "Essai.S01E01.MULTi.1080p.WEB.x264", hash: "aaaa", size: 2 << 30, created: 1, tmdb: 5, imdb: "tt123", parsed: `{"seasons":[1],"episodes":[1]}`},
		{id: "b", raw: "Essai.S01E02.MULTi.1080p.WEB.x264", hash: "bbbb", size: 2 << 30, created: 1, tmdb: 5, imdb: "tt123", parsed: `{"seasons":[1],"episodes":[2]}`},
	}
	alko := []alkoRow{{playbackID: "p1", filename: "Essai.S01E01.MULTi.1080p.WEB.x264.mkv", size: 3 << 30, season: 1, episode: 1, synced: time.Unix(1, 0)}}
	count := func(strict bool) (torrents, alkos int) {
		cfg := config{langs: []string{"fr"}, perQuality: 2, seriesPerQuality: 2, remux: true, strict: strict}
		sh := buildShow(cfg, 5, info, rows, alko, nil)
		if sh == nil {
			t.Fatal("série absente")
		}
		for _, vs := range sh.seasons {
			for _, v := range vs {
				if isAlko(v) {
					alkos++
					if v.imdb != "tt123" {
						t.Fatalf("identifiant IMDb perdu : %q", v.imdb)
					}
				} else {
					torrents++
				}
			}
		}
		return
	}
	if tor, al := count(false); tor == 0 || al != 1 {
		t.Fatalf("mode normal : %d torrents, %d Alkodiques", tor, al)
	}
	if tor, al := count(true); tor != 0 || al != 1 {
		t.Fatalf("mode strict : %d torrents, %d Alkodiques", tor, al)
	}
}

// L'ordre des releases Usenet d'un titre ne dépend pas de leur ordre de chargement.
func TestSortedRefsStable(t *testing.T) {
	a, b, c := &usenetRef{GUID: "a"}, &usenetRef{GUID: "b"}, &usenetRef{GUID: "c"}
	for _, in := range [][]*usenetRef{{a, b, c}, {c, a, b}, {b, c, a}} {
		if got := sortedRefs(in); got[0] != a || got[1] != b || got[2] != c {
			t.Fatal("ordre instable")
		}
	}
}
