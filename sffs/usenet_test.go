package main

import (
	"encoding/xml"
	"fmt"
	"strings"
	"testing"
)

const elysiumSample = `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:newznab="http://www.newznab.com/DTD/2010/feeds/attributes/"><channel>
<item>
  <title>Fight.Club.1999.MULTi.VFF.1080p.Bluray.AV1.Opus.5.1-GRP.mkv</title>
  <guid isPermaLink="false">ely-1</guid>
  <link>https://indexer.example/dl/1/jeton</link>
  <pubDate>Mon, 07 Dec 2026 18:10:51 +0100</pubDate>
  <category>2000</category>
  <description>Fight Club (1999) · Blu-Ray 1080p (AV1) · TrueFrench,English</description>
  <enclosure url="https://indexer.example/dl/1/jeton" length="3542187749" type="application/x-nzb"/>
  <newznab:attr name="category" value="2000"/>
  <newznab:attr name="size" value="3542187749"/>
  <newznab:attr name="imdbid" value="tt0137523"/>
  <newznab:attr name="tmdbid" value="550"/>
</item>
<item>
  <title>Show.S02E05.MULTi.1080p.WEB.x264-GRP.mkv</title>
  <guid isPermaLink="false">ely-2</guid>
  <link>https://indexer.example/dl/2/jeton</link>
  <pubDate>Mon, 07 Dec 2026 18:00:00 +0100</pubDate>
  <description>Une série (2020) · WEB 1080p · TrueFrench,English</description>
  <enclosure url="https://indexer.example/dl/2/jeton" length="709923564" type="application/x-nzb"/>
  <newznab:attr name="category" value="5000"/>
  <newznab:attr name="tmdbid" value="109000"/>
</item>
</channel></rss>`

const treasureSample = `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:newznab="http://www.newznab.com/DTD/2010/feeds/attributes/"><channel>
<item>
  <title>Singapura.S01.FRENCH.1080p.WEB.x265-GRP</title>
  <guid>tm-1</guid>
  <link>https://tm.example/getnzb/abc?r=jeton</link>
  <pubDate>Mon, 07 Dec 2026 17:00:00 +0100</pubDate>
  <newznab:attr name="category" value="5340"/>
  <newznab:attr name="size" value="9000000000"/>
  <newznab:attr name="tmdb" value="252721"/>
  <newznab:attr name="season" value="1"/>
  <newznab:attr name="language" value="French (France)"/>
  <newznab:attr name="password" value="-1"/>
</item>
<item>
  <title>Secret.2020.FRENCH.1080p.WEB.x264-GRP</title>
  <guid>tm-2</guid>
  <link>https://tm.example/getnzb/def?r=jeton</link>
  <pubDate>Mon, 07 Dec 2026 17:00:00 +0100</pubDate>
  <newznab:attr name="category" value="2340"/>
  <newznab:attr name="size" value="4000000000"/>
  <newznab:attr name="tmdb" value="1"/>
  <newznab:attr name="password" value="1"/>
</item>
<item>
  <title>Movie.2021.SUBFRENCH.1080p.BluRay.x264-GRP</title>
  <guid>tm-3</guid>
  <link>https://tm.example/getnzb/ghi?r=jeton</link>
  <pubDate>Mon, 07 Dec 2026 17:00:00 +0100</pubDate>
  <newznab:attr name="category" value="2340"/>
  <newznab:attr name="size" value="4000000000"/>
  <newznab:attr name="tmdb" value="2"/>
  <newznab:attr name="language" value="German"/>
</item>
</channel></rss>`

func parseFeed(t *testing.T, s string) []nzbItem {
	t.Helper()
	var f nzbFeed
	if err := xml.Unmarshal([]byte(s), &f); err != nil {
		t.Fatal(err)
	}
	return f.Items
}

func testSvc() *usenetSvc {
	return &usenetSvc{sffs: config{langs: []string{"fr"}, requireHD: true, remux: true}}
}

func TestRefOfElysium(t *testing.T) {
	s := testSvc()
	ix := usenetIndexer{Name: "Elysium"}
	items := parseFeed(t, elysiumSample)
	m := s.refOf(ix, items[0], false)
	if m == nil || m.TMDB != 550 || m.IMDB != "tt0137523" || m.Title != "Fight Club" || m.Year != 1999 || m.Series || m.Size != 3542187749 {
		t.Fatalf("film : %+v", m)
	}
	if m.Langs != "TrueFrench,English" {
		t.Fatalf("langues : %q", m.Langs)
	}
	e := s.refOf(ix, items[1], false)
	if e == nil || !e.Series || e.TMDB != 109000 || e.Season != 2 || e.Episode != 5 {
		t.Fatalf("épisode : %+v", e)
	}
}

func TestRefOfTreasureMaps(t *testing.T) {
	s := testSvc()
	ix := usenetIndexer{Name: "Treasure-Maps"}
	items := parseFeed(t, treasureSample)
	p := s.refOf(ix, items[0], false)
	if p == nil || !p.Series || p.Season != 1 || p.Episode != 0 || p.TMDB != 252721 {
		t.Fatalf("pack : %+v", p)
	}
	if r := s.refOf(ix, items[1], false); r != nil {
		t.Fatalf("release protégée par mot de passe gardée : %+v", r)
	}
	if r := s.refOf(ix, items[2], false); r != nil {
		t.Fatalf("release sans langue préférée gardée : %+v", r)
	}
}

func TestPickJobFile(t *testing.T) {
	pack := map[string]int64{"Show.S01E01.mkv": 10, "Show.S01E02.mkv": 20}
	if f, ok := pickJobFile(pack, 1, 2); !ok || f != "Show.S01E02.mkv" {
		t.Fatalf("épisode du pack : %q %v", f, ok)
	}
	if f, ok := pickJobFile(pack, 1, 3); ok {
		t.Fatalf("épisode absent du pack servi par %q", f)
	}
	single := map[string]int64{"a1b2c3": 3000}
	if f, ok := pickJobFile(single, 0, 0); !ok || f != "a1b2c3" {
		t.Fatalf("film : %q %v", f, ok)
	}
}

func TestUsenetVersion(t *testing.T) {
	old := usenet
	usenet = &usenetSvc{st: usenetState{Jobs: map[string]*usenetJob{}, Dead: map[string]usenetDead{}}}
	defer func() { usenet = old }()
	cfg := config{langs: []string{"fr"}, remux: true}
	r := &usenetRef{Indexer: "Elysium", GUID: "ely-1", Name: "Fight.Club.1999.MULTi.VFF.1080p.Bluray.x264-GRP.mkv", Size: 1000, TMDB: 550, Langs: "TrueFrench"}
	v := usenetVersion(cfg, r, 0, 0, estimatedFileSize(r.Size))
	if v == nil || !isUsenet(v) || v.sizeExact || v.size != 950 || v.bucket != "1080" || v.langScore != 0 || v.mediaType != "movie" {
		t.Fatalf("version : %+v", v)
	}
	key := r.key()
	usenet.st.Jobs[key] = &usenetJob{Files: map[string]int64{"f.mkv": 900}}
	if v := usenetVersion(cfg, r, 0, 0, 950); v == nil || !v.sizeExact || v.size != 900 {
		t.Fatalf("taille apprise non reprise : %+v", v)
	}
	r2 := &usenetRef{Indexer: "TM", GUID: "x", Name: "Whalefall.2026.MULTi.1080p.WEB.H.264-GRP", Size: 1000, TMDB: 1, Langs: "French"}
	if v := usenetVersion(cfg, r2, 0, 0, 950); v == nil || !strings.HasPrefix(v.name, "Whalefall.2026.MULTi.1080p.WEB.H.264-GRP [nzb") {
		t.Fatalf("nom : %+v", v)
	}
	usenet.st.Dead[key] = usenetDead{Reason: "test"}
	if v := usenetVersion(cfg, r, 0, 0, 950); v != nil {
		t.Fatal("release morte présentée")
	}
}

func TestSelectKeepsOneUsenetPerQuality(t *testing.T) {
	cfg := config{langs: []string{"fr"}, remux: true}
	var vs []*version
	for i := 0; i < 6; i++ {
		vs = append(vs, &version{infoHash: fmt.Sprintf("h%d", i), bucket: "1080", available: true, seeders: 100 - i, releaseKey: fmt.Sprintf("t%d", i)})
	}
	u := &version{infoHash: usenetPrefix + "abc", bucket: "1080", available: true, releaseKey: "u"}
	vs = append(vs, u)
	out := selectVersions(vs, cfg, 0, 5)
	if len(out) != 5 {
		t.Fatalf("%d versions", len(out))
	}
	found := false
	for _, v := range out {
		found = found || v == u
	}
	if !found {
		t.Fatal("release Usenet écartée par les torrents en cache")
	}
}

func TestUsenetSubstitute(t *testing.T) {
	old := usenet
	defer func() { usenet = old }()
	s := &usenetSvc{sffs: config{langs: []string{"fr"}, remux: true}, refs: map[string]*usenetRef{}, byKey: map[gateKey][]*usenetRef{},
		st: usenetState{Jobs: map[string]*usenetJob{}, Dead: map[string]usenetDead{}}}
	s.cfg.Indexers = []usenetIndexer{{Name: "TM"}, {Name: "E"}}
	usenet = s
	k := gateKey{series: true, tmdb: 210763}
	pack := &usenetRef{Indexer: "TM", GUID: "p", Name: "Show.S01.FRENCH.1080p.WEB.x264-A", Size: 9000, Series: true, TMDB: 210763, Season: 1, Langs: "French"}
	ep := &usenetRef{Indexer: "E", GUID: "e", Name: "Show.S01E01.FRENCH.1080p.WEB.x264-B", Size: 900, Series: true, TMDB: 210763, Season: 1, Episode: 1, Langs: "French"}
	other := &usenetRef{Indexer: "E", GUID: "o", Name: "Show.S01E02.FRENCH.1080p.WEB.x264-B", Size: 900, Series: true, TMDB: 210763, Season: 1, Episode: 2, Langs: "French"}
	for _, r := range []*usenetRef{pack, ep, other} {
		s.indexLocked(r)
	}
	v := &version{mediaType: "series", tmdb: 210763, season: 1, episode: 1, bucket: "1080"}
	got := s.bestFor(k, v)
	if got == nil || got.hash != usenetPrefix+ep.key() {
		t.Fatalf("épisode seul attendu : %+v", got)
	}
	s.st.Dead[ep.key()] = usenetDead{}
	if got := s.bestFor(k, v); got == nil || got.hash != usenetPrefix+pack.key() {
		t.Fatalf("pack attendu : %+v", got)
	}
	v3 := &version{mediaType: "series", tmdb: 210763, season: 1, episode: 3, bucket: "1080"}
	if got := s.bestFor(k, v3); got == nil || got.hash != usenetPrefix+pack.key() {
		t.Fatalf("pack pour S01E03 : %+v", got)
	}
	s.st.Dead[pack.key()] = usenetDead{}
	if got := s.bestFor(k, v3); got != nil {
		t.Fatalf("aucune remplaçante attendue : %+v", got)
	}
}

func TestLooksLikeEpisode(t *testing.T) {
	for name, want := range map[string]bool{
		"Blood.Coast.S02E04.1080p.AV1.10bit-MeGusta":                     true,
		"Lupin.S01.German.EAC3.5.1.DL.2160p.NetflixUHD.DV.HDR.HEVC-4SF":  true,
		"The Little Mermaid.S01E03.TRUEFRENCH.1080p.WEB.H265-FTMVHD.mkv": true,
		"Under.Her.Control.2022.MULTi.VFF.1080p.WEB.DDP.5.1x264-VROOMM":  false,
		"Betes.De.Flic.2025.FRENCH.1080p.HDTV.x264-S4LVE":                false,
		"Fight.Club.1999.MULTi.1080p.BluRay.x264-AiRLiNE":                false,
		"Se7en.1995.MULTi.1080p.BluRay.x264":                             false,
	} {
		if got := looksLikeEpisode(name); got != want {
			t.Errorf("%s : %v", name, got)
		}
	}
}
