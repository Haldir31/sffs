package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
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
		s.cfg.Providers = []usenetfs.Provider{{Name: "t", Host: srv.Host(), Port: srv.Port()}}
		s.engine = usenetfs.New(usenetfs.Config{Providers: s.cfg.Providers})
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

func TestUsenetServersEditing(t *testing.T) {
	a := nntptest.Start(t, nntptest.Options{Username: "u", Password: "secret"})
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "usenet.json")
	os.WriteFile(cfgPath, []byte(`{"indexers":[{"name":"IX","apikey":"k"}],"providers":[{"name":"A","host":"`+a.Host()+`","port":`+strconv.Itoa(a.Port())+`,"user":"u","pass":"secret","conns":4}]}`), 0o600)
	s := &usenetSvc{cfgPath: cfgPath, cfg: usenetConfig{Providers: []usenetfs.Provider{{Name: "A", Host: a.Host(), Port: a.Port(), User: "u", Pass: "secret", Conns: 4}}}}
	s.engine = usenetfs.New(usenetfs.Config{Providers: s.cfg.Providers})
	if !s.native() {
		t.Fatal("lecture directe inactive")
	}
	// Renommé, passé en secours, mot de passe non renvoyé par la page : gardé.
	in := []serverInput{{Provider: usenetfs.Provider{Name: "A2", Host: a.Host(), Port: a.Port(), User: "u", Conns: 9, Backup: true}, PrevName: "A"}}
	if d, err := s.testServer(context.Background(), in[0]); err != nil || d <= 0 {
		t.Fatalf("test : %v", err)
	}
	pw := []string{" x ", "x", "y"}
	if err := s.saveServers(in, &pw); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(cfgPath)
	var doc struct {
		Indexers  []map[string]any    `json:"indexers"`
		Providers []usenetfs.Provider `json:"providers"`
		Passwords []string            `json:"passwords"`
	}
	json.Unmarshal(raw, &doc)
	if len(doc.Indexers) != 1 || len(doc.Providers) != 1 || doc.Providers[0].Pass != "secret" || !doc.Providers[0].Backup ||
		doc.Providers[0].Conns != 9 || strings.Join(doc.Passwords, ",") != "x,y" {
		t.Fatalf("usenet.json : %s", raw)
	}
	v := s.serversView()
	b, _ := json.Marshal(v)
	if strings.Contains(string(b), "secret") || !v.Servers[0].HasPass || v.Passwords != 2 {
		t.Fatalf("vue : %s", b)
	}
	if st := s.engine.Client().States(); len(st) != 1 || st[0].Name != "A2" || !st[0].Backup || st[0].Max != 9 {
		t.Fatalf("pas appliqué à chaud : %+v", st)
	}
	// Erreurs de saisie refusées, fichier intact.
	bad := []serverInput{{Provider: usenetfs.Provider{Name: "B", Host: "h", Port: 0, Conns: 1}}}
	if err := s.saveServers(bad, nil); err == nil {
		t.Fatal("port 0 accepté")
	}
	// Tout désactivé : retour à InfiniDysk.
	off := []serverInput{{Provider: usenetfs.Provider{Name: "A2", Host: a.Host(), Port: a.Port(), Conns: 9, Disabled: true}}}
	if err := s.saveServers(off, nil); err != nil || s.native() {
		t.Fatalf("désactivation : %v", err)
	}
}
