package main

import "testing"

func TestGateOpen(t *testing.T) {
	g := withGate(t)
	g.enabled, g.strict = true, true
	g.unlocked[gateKey{tmdb: 1}] = unlockEntry{Reason: "demande"}
	g.unlocked[gateKey{tmdb: 2}] = unlockEntry{Reason: "import InfiniDysk"}
	for _, c := range []struct {
		tmdb      int64
		own, open bool
	}{{1, false, true}, {1, true, true}, {2, false, true}, {2, true, false}, {3, false, false}} {
		if got := g.open(gateKey{tmdb: c.tmdb}, c.own); got != c.open {
			t.Errorf("open(%d, %v) = %v", c.tmdb, c.own, got)
		}
	}
	base := config{strict: true, requireHD: true}
	if cfg := g.configFor(base, gateKey{tmdb: 1}, true); cfg.strict || cfg.requireHD || !cfg.allVersions {
		t.Errorf("titre demandé encore filtré : %+v", cfg)
	}
	if cfg := g.configFor(base, gateKey{tmdb: 3}, true); !cfg.strict || cfg.allVersions {
		t.Errorf("titre non demandé ouvert : %+v", cfg)
	}
}

// Une série demandée montre ses torrents, même en version originale ; sinon rien.
func TestBuildShowRequested(t *testing.T) {
	g := withGate(t)
	g.enabled, g.strict = true, true
	info := &tvInfo{Name: "Essai", Year: 2020, Seasons: map[int]int{1: 2}}
	rows := []seriesRow{{id: "a", raw: "Essai.S01E01.1080p.WEB.x264", hash: "aaaa", size: 2 << 30, created: 1, tmdb: 5, imdb: "tt123", parsed: `{"seasons":[1],"episodes":[1]}`}}
	cfg := config{langs: []string{"fr"}, seriesPerQuality: 2, requireHD: true, strict: true}
	if sh := buildShow(cfg, 5, info, rows, nil, nil); sh != nil {
		t.Fatal("série non demandée : torrent présenté")
	}
	g.unlocked[gateKey{series: true, tmdb: 5}] = unlockEntry{Reason: "demande"}
	if sh := buildShow(cfg, 5, info, rows, nil, nil); sh != nil {
		t.Fatal("torrent non validé présenté")
	}
	old := valid
	t.Cleanup(func() { valid = old })
	valid = newValidStore(cfg, "")
	valid.m["aaaa"] = validEntry{Files: []validFile{{Name: "Essai.S01E01.mkv", Size: 1 << 30, Link: "x"}}}
	if sh := buildShow(cfg, 5, info, rows, nil, nil); sh == nil || sh.episodes != 1 {
		t.Fatal("série demandée : torrent absent")
	}
}

func TestSelectVersionsMaxPerQuality(t *testing.T) {
	var vs []*version
	for i := 0; i < 20; i++ {
		vs = append(vs, &version{bucket: "1080", infoHash: "h", seeders: i})
	}
	vs = append(vs, &version{bucket: "1080", infoHash: usenetPrefix + "x"}, &version{bucket: "480", infoHash: "s"})
	if out := selectVersions(vs, config{allVersions: true, maxPerQuality: 15}, 0, 2); len(out) != 17 || out[0].seeders != 19 {
		t.Fatalf("%d versions", len(out))
	}
}
