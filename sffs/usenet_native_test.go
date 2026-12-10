package main

import (
	"bytes"
	"context"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"sffs/internal/nntptest"
	"sffs/internal/usenetfs"
)

// Lecture directe de bout en bout : NZB pris chez l'indexeur à la lecture, analysé, servi en
// nzb:// au lecteur d'octets ; puis relu après un « redémarrage » (moteur neuf).
func TestUsenetNativeResolve(t *testing.T) {
	srv := nntptest.Start(t, nntptest.Options{})
	film := make([]byte, 3<<20)
	rand.New(rand.NewSource(1)).Read(film)
	copy(film, []byte{0x1a, 0x45, 0xdf, 0xa3})
	p, err := srv.Post(map[string][]byte{"Film.2024.MULTi.1080p.WEB.mkv": film}, 64<<10, nntptest.PostOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ix := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(p.NZB) }))
	defer ix.Close()

	dir := t.TempDir()
	newSvc := func() *usenetSvc {
		s := &usenetSvc{cfg: usenetConfig{Indexers: []usenetIndexer{{Name: "IX", DailyGrabs: 10}}, GrabsPer10Min: 5},
			path: filepath.Join(dir, "state.json"), http: ix.Client(), busy: map[string]chan struct{}{},
			nzbDir: dir, refs: map[string]*usenetRef{}, byKey: map[gateKey][]*usenetRef{},
			st: usenetState{Jobs: map[string]*usenetJob{}, Dead: map[string]usenetDead{}, Budget: map[string]int{}}}
		s.engine = usenetfs.New(usenetfs.Config{Providers: []usenetfs.Provider{{Name: "t", Host: srv.Host(), Port: srv.Port()}}})
		return s
	}
	s := newSvc()
	ref := &usenetRef{Indexer: "IX", GUID: "g1", Name: "Film.2024.MULTi.1080p.WEB", Link: ix.URL + "/nzb", TMDB: 1}
	key := ref.key()
	s.refs[key] = ref

	u, err := s.resolveKey(context.Background(), key, 0, 0, "v1")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(u, "nzb://") || !s.st.Jobs[key].Native {
		t.Fatalf("adresse %q, tâche %+v", u, s.st.Jobs[key])
	}
	read := func(s *usenetSvc, u string) []byte {
		tr := &http.Transport{}
		tr.RegisterProtocol(usenetfs.Scheme, s.transport())
		req, _ := http.NewRequest(http.MethodGet, u, nil)
		req.Header.Set("Range", "bytes=1000-2000000")
		resp, err := (&http.Client{Transport: tr}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return b
	}
	if got := read(s, u); !bytes.Equal(got, film[1000:2000001]) {
		t.Fatalf("contenu différent (%d octets)", len(got))
	}
	if n, ok := s.knownSize(key, 0, 0); !ok || n != int64(len(film)) {
		t.Fatalf("taille retenue %d", n)
	}

	// Redémarrage : même tâche, moteur vide ; le NZB gardé suffit (pas de nouvelle récupération).
	s2 := newSvc()
	s2.refs[key] = ref
	s2.st.Jobs[key] = s.st.Jobs[key]
	ix.Close()
	u2, err := s2.resolveKey(context.Background(), key, 0, 0, "v1")
	if err != nil || u2 != u {
		t.Fatalf("après redémarrage : %q %v", u2, err)
	}
	if got := read(s2, u2); !bytes.Equal(got, film[1000:2000001]) {
		t.Fatal("contenu différent après redémarrage")
	}
}
