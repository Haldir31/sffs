package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestReleaseTitle(t *testing.T) {
	for _, c := range []struct {
		name   string
		series bool
		title  string
		year   int
	}{
		{"Blade.Runner.2049.2017.MULTi.1080p.BluRay.x264-GRP", false, "Blade Runner 2049", 2017},
		{"2012.2009.FRENCH.2160p.WEB-GRP", false, "2012", 2009},
		{"[FILMS] Le Dîner de cons (1998) FRENCH 1080p.nzb", false, "Le Dîner de cons", 1998},
		{"Film.Sans.Annee.FRENCH.1080p-GRP", false, "", 0},
		{"1917.FRENCH.1080p-GRP", false, "", 0},
		{"The.Office.US.S02E03.MULTi.1080p-GRP", true, "The Office US", 0},
		{"Ghosts.2021.S01.FRENCH.720p-GRP", true, "Ghosts", 2021},
		{"1923.S01E01.FRENCH-GRP", true, "1923", 0},
		{"S01E01.FRENCH-GRP", true, "", 0},
	} {
		if title, year := releaseTitle(c.name, c.series); title != c.title || year != c.year {
			t.Errorf("%s : %q %d", c.name, title, year)
		}
	}
}

func TestPickHit(t *testing.T) {
	h := func(id int64, date string, pop float64) tmdbHit {
		return tmdbHit{ID: id, FirstAir: date, Popularity: pop}
	}
	for i, c := range []struct {
		hits []tmdbHit
		year int
		want int64
	}{
		{nil, 0, 0},
		{[]tmdbHit{h(1, "2021-01-01", 10), h(2, "2019-01-01", 9)}, 0, 0}, // homonymes : écartés
		{[]tmdbHit{h(1, "2021-01-01", 100), h(2, "2019-01-01", 9)}, 0, 1},
		{[]tmdbHit{h(1, "2020-01-01", 100), h(2, "2019-01-01", 1)}, 2019, 2}, // année exacte d'abord
		{[]tmdbHit{h(3, "2020-01-01", 0)}, 2019, 3},
		{[]tmdbHit{h(1, "2020-01-01", 0), h(2, "2020-02-01", 0)}, 2020, 0},
	} {
		m := map[int64]tmdbHit{}
		for _, x := range c.hits {
			m[x.ID] = x
		}
		if got := pickHit(m, c.year); got.ID != c.want {
			t.Errorf("cas %d : %d", i, got.ID)
		}
	}
}

func TestFeed(t *testing.T) {
	var lookups, feeds atomic.Int32
	tmdb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lookups.Add(1)
		switch {
		case r.URL.Path == "/find/tt0137523":
			fmt.Fprint(w, `{"movie_results":[{"id":550,"title":"Fight Club","release_date":"1999-10-15"}]}`)
		case r.URL.Path == "/search/movie" && strings.HasPrefix(r.URL.Query().Get("query"), "Dune"):
			fmt.Fprint(w, `{"results":[{"id":438631,"title":"Dune","release_date":"2021-09-15","popularity":50},{"id":841,"title":"Dune","release_date":"1984-12-14","popularity":20},{"id":9,"title":"Dune Drifter","release_date":"2021-01-01","popularity":1}]}`)
		case r.URL.Path == "/search/tv":
			fmt.Fprint(w, `{"results":[{"id":1396,"name":"Breaking Bad","first_air_date":"2008-01-20","popularity":90}]}`)
		default:
			fmt.Fprint(w, `{"results":[]}`)
		}
	}))
	defer tmdb.Close()
	const head = `<?xml version="1.0" encoding="ISO-8859-1"?><rss version="2.0" xmlns:n="http://www.newznab.com/DTD/2010/feeds/attributes/"><channel><title>Flux</title>`
	item := func(title, link, more string) string {
		return `<item><title>` + title + `</title><guid>` + title + `</guid><link>` + link + `</link><pubDate>` + time.Now().UTC().Format(time.RFC1123) + `</pubDate>` + more + `</item>`
	}
	body := head +
		item("Dune.2021.FRENCH.1080p.WEB-GRP", "https://nzb.test/1?key=secret", "<description>Taille : 4,5 Go</description>") +
		item("Breaking.Bad.S01E02.FRENCH.1080p.WEB-GRP", "https://nzb.test/2", "") +
		item("Fc.FRENCH.1080p.WEB-GRP", "https://nzb.test/3", `<n:attr name="imdb" value="0137523"/>`) +
		item("Donn\xe9.2010.FRENCH.1080p.WEB-GRP", "https://nzb.test/4", `<n:attr name="tmdbid" value="77"/>`) +
		item("Inconnu.2020.FRENCH.1080p-GRP", "https://nzb.test/5", "") +
		item("Torrent.2020.FRENCH.1080p-GRP", "magnet:?xt=urn:btih:00", "") +
		item("Torrent2.2020.FRENCH.1080p-GRP", "https://t.test/x.torrent?k=1", "") +
		item("Coupe.2020.FRENCH.1080p-GRP", "https://dl.coupe.test/6", "") + `</channel></rss>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { feeds.Add(1); fmt.Fprint(w, body) }))
	defer srv.Close()

	cut := ixForm("Coupé", "https://api.coupe.test/api", "k")
	cut.Disabled = true
	s := ixSvc(t, cut)
	s.sffs.tmdbKey, s.tmdb = "k", tmdbFinder{base: tmdb.URL, key: "k", http: http.DefaultClient}
	feed := usenetIndexer{Name: "Flux", Kind: kindRSS, URL: srv.URL + "/rss/jeton?r=secret", DailyRequests: 10, DailyGrabs: 5}
	r := s.testIndexer(context.Background(), feed)
	if !r.OK || r.Items != 8 || r.NZB != 5 || r.Torrents != 2 || r.Cut != 1 || r.Tried != 5 || r.TMDB != 4 || len(s.refs) != 0 {
		t.Fatalf("test : %+v", r)
	}
	if err := s.saveIndexers([]usenetIndexer{cut, feed}); err != nil {
		t.Fatal(err)
	}
	n := lookups.Load()
	s.pollFeed(s.activeIndexers()[0])
	if lookups.Load() != n {
		t.Fatal("titres déjà reconnus cherchés de nouveau")
	}
	for _, k := range []gateKey{{tmdb: 438631}, {tmdb: 550}, {tmdb: 77}, {series: true, tmdb: 1396}} {
		if len(s.byKey[k]) != 1 {
			t.Fatalf("%v absent : %v", k, s.byKey)
		}
	}
	if sz := s.byKey[gateKey{tmdb: 438631}][0].Size; len(s.refs) != 4 || sz != 4831838208 {
		t.Fatalf("%d références, taille %d", len(s.refs), sz)
	}
	if p := s.polls["Flux|films"]; p.Fresh != 4 || p.Unknown != 1 || p.Error != "" {
		t.Fatalf("%+v", p)
	}
	if e := s.byKey[gateKey{series: true, tmdb: 1396}][0]; e.Season != 1 || e.Episode != 2 {
		t.Fatalf("%+v", e)
	}
	s.pollFeed(s.activeIndexers()[0])
	if len(s.refs) != 4 || s.polls["Flux|films"].Fresh != 0 {
		t.Fatal("doublons")
	}

	// L'adresse du flux est un secret : seul le site est montré, et le renvoyer la garde.
	v := s.indexersView().Indexers[1]
	if strings.Contains(v.URL, "jeton") || strings.Contains(v.URL, "secret") {
		t.Fatal(v.URL)
	}
	feed.URL, feed.DailyGrabs = v.URL, 9
	if err := s.saveIndexers([]usenetIndexer{cut, feed}); err != nil {
		t.Fatal(err)
	}
	if ix := s.indexers()[1]; ix.URL != srv.URL+"/rss/jeton?r=secret" || ix.DailyGrabs != 9 {
		t.Fatalf("%+v", ix)
	}

	// Jamais cherché : ni titre, ni texte.
	f := feeds.Load()
	s.sffs.dsn = ""
	s.searchFree("un titre quelconque")
	s.searchTitleWithin(gateKey{tmdb: 5}, time.Hour)
	if feeds.Load() != f {
		t.Fatal("flux interrogé par une recherche")
	}
}

// Le flux d'un site coupé est refusé, à l'enregistrement comme au test.
func TestFeedOfCutSite(t *testing.T) {
	cut := ixForm("X", "https://api.site.test/api", "k")
	cut.Disabled = true
	s := ixSvc(t, cut)
	feed := usenetIndexer{Name: "F", Kind: kindRSS, URL: "https://www.site.test/rss?k=1", DailyRequests: 10, DailyGrabs: 5}
	if err := s.saveIndexers([]usenetIndexer{cut, feed}); err == nil || !strings.Contains(err.Error(), "coupé") {
		t.Fatalf("accepté : %v", err)
	}
	if r := s.testIndexer(context.Background(), feed); r.OK || !strings.Contains(r.Error, "coupé") {
		t.Fatalf("%+v", r)
	}
	feed.Disabled = true
	if err := s.saveIndexers([]usenetIndexer{cut, feed}); err != nil {
		t.Fatal(err)
	}
	feed.Kind = ""
	if _, err := s.checkIndexers([]usenetIndexer{feed}); err == nil {
		t.Fatal("type changé")
	}
	if siteOf("https://a.exemple.co.uk/x") != "exemple.co.uk" || siteOf("http://10.0.0.1:80") != "10.0.0.1" {
		t.Fatal(siteOf("https://a.exemple.co.uk/x"))
	}
	os.Remove(s.path)
}
