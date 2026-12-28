package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func ixForm(name, u, key string) usenetIndexer {
	return usenetIndexer{Name: name, URL: u, APIKey: key, MovieCats: "2000", TVCats: "5000", Page: 100,
		DailyRequests: 10, DailyGrabs: 5, MovieID: "tmdbid", TVID: "tmdbid"}
}

func ixSvc(t *testing.T, ixs ...usenetIndexer) *usenetSvc {
	s := offSvc(t, ixs...)
	defaults(&s.cfg)
	s.polls, s.pollNow = map[string]usenetPoll{}, make(chan struct{}, 1)
	s.st.Cursor, s.st.Head, s.st.Searched = map[string]int{}, nil, map[string]time.Time{}
	s.cfgPath = filepath.Join(t.TempDir(), "usenet.json")
	b, _ := json.Marshal(map[string]any{"indexers": ixs, "providers": []any{map[string]any{"name": "P", "pass": "motdepasse"}}, "inconnu": 7})
	os.WriteFile(s.cfgPath, b, 0o600)
	drained(catalogReload)
	return s
}

func drained(c chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

func TestSaveIndexers(t *testing.T) {
	s := ixSvc(t, ixForm("A", "https://a.test/api", "cleA"), ixForm("B", "https://b.test/api", "cleB"))
	ref := func(ix, guid string, tmdb int64) *usenetRef {
		r := &usenetRef{Indexer: ix, GUID: guid, Name: "Film.2020.FRENCH.1080p-" + guid, Link: "https://x.test/get?apikey=cle" + ix + "&id=" + guid, TMDB: tmdb, Pub: time.Now()}
		s.indexLocked(r)
		return r
	}
	a := ref("A", "a", 1)
	ref("B", "b", 2)
	lu := ref("B", "lu", 3)
	s.st.Jobs[lu.key()] = &usenetJob{Native: true}
	s.st.Cursor["B|films"] = 300

	// Clé absente du formulaire : gardée ; couper B masque ses releases et recharge le catalogue.
	fa, fb := ixForm("A", "https://a.test/api", ""), ixForm("B", "https://b.test/api", "")
	fb.Disabled = true
	if err := s.saveIndexers([]usenetIndexer{fa, fb}); err != nil {
		t.Fatal(err)
	}
	if got := s.movieRefs(nil); len(got) != 2 || got[2] != nil || len(s.refs) != 3 {
		t.Fatalf("présentées %v", got)
	}
	if !drained(catalogReload) || drained(s.pollNow) {
		t.Fatal("rechargement attendu, sans veille")
	}
	var doc map[string]json.RawMessage
	raw, _ := os.ReadFile(s.cfgPath)
	json.Unmarshal(raw, &doc)
	for _, w := range []string{"cleA", "cleB", "motdepasse", `"disabled":true`, "inconnu"} {
		if !strings.Contains(strings.ReplaceAll(string(raw), `": `, `":`), w) {
			t.Fatalf("%s perdu : %s", w, raw)
		}
	}
	if fi, _ := os.Stat(s.cfgPath); fi.Mode().Perm() != 0o600 {
		t.Fatal("droits de usenet.json")
	}
	if b, _ := json.Marshal(s.indexersView()); bytes.Contains(b, []byte("cleA")) || !bytes.Contains(b, []byte(`"has_key":true`)) {
		t.Fatalf("vue : %s", b)
	}

	// Réactivé : ses releases reviennent et la veille part tout de suite.
	fb.Disabled = false
	if err := s.saveIndexers([]usenetIndexer{fa, fb}); err != nil || len(s.movieRefs(nil)) != 3 || !drained(catalogReload) || !drained(s.pollNow) {
		t.Fatalf("réactivation : %v", err)
	}

	// Nouvelle clé : mise dans les liens, sans toucher la référence déjà distribuée.
	fa.APIKey = "neuve"
	if err := s.saveIndexers([]usenetIndexer{fa, fb}); err != nil {
		t.Fatal(err)
	}
	if n := s.refs[a.key()]; !strings.Contains(n.Link, "apikey=neuve&") || !strings.Contains(a.Link, "cleA") || s.byKey[gateKey{tmdb: 1}][0] != n {
		t.Fatal("lien pas mis à jour")
	}
	if drained(catalogReload) || drained(s.pollNow) {
		t.Fatal("rien à recharger pour une clé")
	}

	// Supprimé : seule la release déjà lue reste.
	if err := s.saveIndexers([]usenetIndexer{fa}); err != nil {
		t.Fatal(err)
	}
	if got := s.movieRefs(nil); len(got) != 2 || got[3] == nil || len(s.refs) != 2 || s.st.Cursor["B|films"] != 0 {
		t.Fatalf("après suppression %v", got)
	}
}

func TestCheckIndexers(t *testing.T) {
	s := ixSvc(t, ixForm("A", "https://a.test/api", "cleA"))
	bad := map[string]func(*usenetIndexer){
		"nom vide": func(x *usenetIndexer) { x.Name = " " }, "nom réservé": func(x *usenetIndexer) { x.Name = "Tous" },
		"séparateur": func(x *usenetIndexer) { x.Name = "a|b" }, "adresse": func(x *usenetIndexer) { x.URL = "file:///etc/passwd" },
		"clé dans l'adresse": func(x *usenetIndexer) { x.URL += "?apikey=z" }, "clé vers un autre hôte": func(x *usenetIndexer) { x.URL = "https://autre.test/api" },
		"clé en clair": func(x *usenetIndexer) { x.URL = "http://a.test/api" }, "catégories": func(x *usenetIndexer) { x.MovieCats = "films" },
		"sans catégorie": func(x *usenetIndexer) { x.MovieCats, x.TVCats = "", "" }, "limite": func(x *usenetIndexer) { x.DailyRequests = 0 },
		"identifiant": func(x *usenetIndexer) { x.TVID = "x" }, "page": func(x *usenetIndexer) { x.Page = 0 },
	}
	before, _ := os.ReadFile(s.cfgPath)
	for name, f := range bad {
		x := ixForm("A", "https://a.test/api", "")
		f(&x)
		if err := s.saveIndexers([]usenetIndexer{x}); err == nil {
			t.Errorf("%s : accepté", name)
		}
	}
	if err := s.saveIndexers([]usenetIndexer{ixForm("A", "https://a.test", ""), ixForm("a", "https://b.test", "k")}); err == nil {
		t.Error("doublon accepté")
	}
	if after, _ := os.ReadFile(s.cfgPath); !bytes.Equal(before, after) || len(s.indexers()) != 1 {
		t.Fatal("réglages touchés par une saisie refusée")
	}
	if got, err := s.checkIndexers([]usenetIndexer{ixForm("C", "https://c.test/", "k")}); err != nil || got[0].URL != "https://c.test/api" {
		t.Fatalf("%v %v", got, err)
	}
}

// Test du formulaire, puis coupure pendant l'usage : plus aucune requête.
func TestIndexerRequests(t *testing.T) {
	var asked atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		if r.URL.Query().Get("apikey") != "bonne" {
			w.Write([]byte(`<error code="100" description="Incorrect user credentials"/>`))
			return
		}
		w.Write([]byte(`<rss xmlns:n="x"><channel><item><title>A</title><n:attr name="tmdbid" value="12"/></item><item><title>B</title></item></channel></rss>`))
	}))
	defer srv.Close()
	s := ixSvc(t)
	x := ixForm("A", srv.URL, "bonne")
	if r := s.testIndexer(context.Background(), x); !r.OK || r.Items != 2 || r.TMDB != 1 {
		t.Fatalf("%+v", r)
	}
	x.APIKey = "fausse"
	if r := s.testIndexer(context.Background(), x); r.OK || !strings.Contains(r.Error, "Incorrect") {
		t.Fatalf("%+v", r)
	}
	x.APIKey = "bonne"
	if err := s.saveIndexers([]usenetIndexer{x}); err != nil {
		t.Fatal(err)
	}
	stale := s.activeIndexers()[0]
	if _, err := s.query(context.Background(), stale, url.Values{}); err != nil {
		t.Fatal(err)
	}
	x.Disabled = true
	// Lectures concurrentes de la liste pendant qu'elle change (go test -race).
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() { defer wg.Done(); s.view(); s.movieRefs(nil); s.roomForQueue() }()
	}
	if err := s.saveIndexers([]usenetIndexer{x}); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	n := asked.Load()
	if _, err := s.query(context.Background(), stale, url.Values{}); !errors.Is(err, errBudget) || asked.Load() != n {
		t.Fatalf("indexeur coupé encore interrogé : %v", err)
	}
}

func TestSaveIndexersNeedsList(t *testing.T) {
	ixSvc(t, ixForm("A", "https://a.test/api", "cleA"))
	req := httptest.NewRequest("PUT", "/api/usenet/indexers", strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	(&uiServer{}).usenetSaveIndexers(w, req)
	if w.Code != http.StatusBadRequest || len(usenet.indexers()) != 1 {
		t.Fatalf("liste absente : %d", w.Code)
	}
}
