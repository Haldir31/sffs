package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"sffs/internal/usenetfs"
)

func offSvc(t *testing.T, ixs ...usenetIndexer) *usenetSvc {
	t.Helper()
	old := usenet
	t.Cleanup(func() { usenet = old })
	usenet = &usenetSvc{cfg: usenetConfig{Indexers: ixs, GrabsPer10Min: 6}, sffs: config{langs: []string{"fr"}, remux: true},
		http: http.DefaultClient, path: t.TempDir() + "/etat.json", busy: map[string]chan struct{}{},
		refs: map[string]*usenetRef{}, byKey: map[gateKey][]*usenetRef{},
		st: usenetState{Jobs: map[string]*usenetJob{}, Dead: map[string]usenetDead{}, Budget: map[string]int{}}}
	usenet.cfg.Providers = []usenetfs.Provider{{Name: "test"}}
	usenet.engine = usenetfs.New(usenetfs.Config{ExtractDir: t.TempDir()})
	if !usenet.native() {
		t.Fatal("lecture directe attendue")
	}
	return usenet
}

// Un indexeur coupé ne présente plus que ses releases déjà lues, et n'est plus jamais interrogé.
func TestDisabledIndexer(t *testing.T) {
	s := offSvc(t, usenetIndexer{Name: "A", DailyRequests: 10}, usenetIndexer{Name: "B", Disabled: true})
	mk := func(ix, guid string, tmdb int64) *usenetRef {
		r := &usenetRef{Indexer: ix, GUID: guid, Name: "Film.2020.FRENCH.1080p.WEB.x264-" + guid, Size: 900, TMDB: tmdb, Langs: "French"}
		s.indexLocked(r)
		return r
	}
	mk("A", "a", 1)
	mk("B", "b", 1)
	mk("B", "seul", 2)
	read := mk("B", "lu", 3)
	s.st.Jobs[read.key()] = &usenetJob{Native: s.native()}
	for _, got := range []map[int64][]*usenetRef{s.movieRefs(nil), s.movieRefs([]int64{1, 2, 3})} {
		if len(got) != 2 || len(got[1]) != 1 || got[1][0].Indexer != "A" || len(got[3]) != 1 {
			t.Fatalf("présentées %v", got)
		}
	}
	if len(s.refs) != 4 {
		t.Fatal("références perdues")
	}
	if ixs := s.activeIndexers(); len(ixs) != 1 || ixs[0].Name != "A" {
		t.Fatalf("interrogés %v", ixs)
	}
	if _, ok := s.indexer("B"); ok {
		t.Fatal("NZB encore demandé à un indexeur coupé")
	}
	if c := s.bestFor(gateKey{tmdb: 2}, &version{mediaType: "movie", tmdb: 2, bucket: "1080"}); c != nil {
		t.Fatalf("remplaçante d'un indexeur coupé : %+v", c)
	}
}

// NZB refusé : le fichier des Alkodiques du titre est servi, et l'indexeur n'est plus sollicité.
func TestUsenetFallsBackToAlko(t *testing.T) {
	var asked atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked.Add(1)
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	s := offSvc(t, usenetIndexer{Name: "A", DailyRequests: 10, DailyGrabs: 10})
	ref := &usenetRef{Indexer: "A", GUID: "a", Name: "Film.2020.FRENCH.1080p.WEB.x264-a", Link: srv.URL, Size: 900, TMDB: 1}
	s.indexLocked(ref)
	alko := &version{id: "alko-c", infoHash: alkoPrefix + "c", bucket: "unknown", name: "c.mkv", size: 30}
	v := &version{id: "nzb-a", infoHash: usenetPrefix + ref.key(), bucket: "1080", name: "a.mkv", size: 20, origSize: 20, mediaType: "movie", tmdb: 1}
	attachAlkoSpares([]*version{v, alko}, []*version{v, alko})
	if len(v.spares) != 1 || len(alko.spares) != 0 {
		t.Fatalf("réserves %v %v", v.spares, alko.spares)
	}
	r := newResolver(config{base: "http://sf", streamCfg: "CFG", strict: true})
	ctx := context.Background()
	if !r.cached(ctx, v) || r.substituted(v) {
		t.Fatal("release Usenet attendue d'abord")
	}
	for range 3 {
		if _, err := r.resolveOne(ctx, v, false); err == nil {
			t.Fatal("refus attendu")
		}
	}
	if asked.Load() != 1 {
		t.Fatalf("%d demandes à l'indexeur", asked.Load())
	}
	if !r.sourceDown(v) || !r.cached(ctx, v) || r.servedHash(v) != alko.infoHash {
		t.Fatalf("servi %s", r.servedHash(v))
	}
	delete(r.alkoDown, v.infoHash)
	if !r.cached(ctx, v) || r.substituted(v) || v.size != 20 {
		t.Fatal("retour à la release après la mise de côté")
	}
}
