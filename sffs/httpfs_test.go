package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
)

// httpBench : un film des Alkodiques servi par le service HTTP, un faux StreamFusion qui compte
// les liens demandés et un faux débrideur.
type httpBench struct {
	srv         *httptest.Server
	h           *httpFS
	links, gets atomic.Int64
	data        []byte
	rel         string
}

func newHTTPBench(t *testing.T) *httpBench {
	t.Helper()
	b := &httpBench{data: make([]byte, 24<<20+123), rel: "films/Essai é (2020) {tmdb-1}/Essai.mkv"}
	for i := range b.data {
		b.data[i] = byte(i * 7 >> 3)
	}
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.gets.Add(1)
		http.ServeContent(w, r, "x", time.Unix(1, 0), bytes.NewReader(b.data))
	}))
	t.Cleanup(cdn.Close)
	sf := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.links.Add(1)
		time.Sleep(50 * time.Millisecond)
		http.Redirect(w, r, cdn.URL+"/f", http.StatusFound)
	}))
	t.Cleanup(sf.Close)
	cfg := config{base: sf.URL, armTTL: time.Hour, noMount: true, strict: true, allowComm: regexp.MustCompile(`^(silo|ffmpeg|ffprobe)$`)}
	st := &state{cfg: cfg, res: newResolver(cfg), data: &http.Client{}, armed: map[string]time.Time{}}
	st.res.links = newLinkGuard(st.isArmed, filepath.Join(t.TempDir(), "links.json"))
	st.files = newStreamFiles(streamTuning{cacheBytes: 64 << 20, ahead: 4, conns: 4}, st.data)
	v := &version{id: "alko-p1234567", name: "Essai.mkv", size: uint64(len(b.data)), sizeExact: true, infoHash: alkoPrefix + "p1234567",
		mtime: time.Unix(1000, 0), probeJSON: []byte(`{"codec_video":"hevc"}`), mediaType: "movie"}
	root := &rootNode{st: st, movies: []*movie{{tmdb: 1, dirName: "Essai é (2020) {tmdb-1}", versions: []*version{v}}}}
	sec := time.Second
	fs.NewNodeFS(root, &fs.Options{EntryTimeout: &sec, AttrTimeout: &sec})
	b.h = &httpFS{st: st, root: root.EmbeddedInode(), key: strings.Repeat("k", 32), prepared: map[string]time.Time{}}
	b.srv = httptest.NewServer(b.h.handler())
	t.Cleanup(b.srv.Close)
	return b
}

func (b *httpBench) api(t *testing.T, path string, q url.Values) (int, []byte) {
	t.Helper()
	req, _ := http.NewRequest("GET", b.srv.URL+path+"?"+q.Encode(), nil)
	req.Header.Set("X-Sffs-Key", b.h.key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, body
}

func (b *httpBench) media() string {
	return b.srv.URL + "/m/" + mediaToken(b.h.key, b.rel) + "/" + base64.RawURLEncoding.EncodeToString([]byte(b.rel)) + ".mkv"
}

func (b *httpBench) read(t *testing.T, from, to int) (int, []byte) {
	t.Helper()
	req, _ := http.NewRequest("GET", b.media(), nil)
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", from, to))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Error(err)
		return 0, nil
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, body
}

// Un scan (listes, tailles, caractéristiques), même répété, et l'armement ne demandent aucun lien.
func TestHTTPScanNeverAsksForLinks(t *testing.T) {
	b := newHTTPBench(t)
	for range 50 {
		code, body := b.api(t, "/v1/dir", url.Values{"p": {"films/Essai é (2020) {tmdb-1}"}})
		var es []httpEntry
		if code != 200 || json.Unmarshal(body, &es) != nil || len(es) != 1 || es[0].Size != int64(len(b.data)) || !strings.Contains(string(es[0].Probe), "hevc") {
			t.Fatalf("dossier : %d %s", code, body)
		}
		b.api(t, "/v1/stat", url.Values{"p": {b.rel}})
		for _, a := range []string{"probe", "armed", "cached", "served", "id"} {
			b.api(t, "/v1/attr", url.Values{"p": {b.rel}, "a": {a}})
		}
		if code, _ := b.read(t, 0, 99); code != http.StatusForbidden {
			t.Fatalf("lecture non armée : %d", code)
		}
	}
	for range 5 {
		if code, v := b.api(t, "/v1/attr", url.Values{"p": {b.rel}, "a": {"arm"}}); code != 200 || string(v) != "1" {
			t.Fatalf("armement : %d %q", code, v)
		}
	}
	if n := b.links.Load(); n != 0 {
		t.Fatalf("%d liens demandés sans lecture", n)
	}
	if n := b.gets.Load(); n != 0 {
		t.Fatalf("%d accès au débrideur sans lecture", n)
	}
}

// Une lecture, même sur plusieurs connexions et avec des sauts, demande un seul lien.
func TestHTTPReadOneLink(t *testing.T) {
	b := newHTTPBench(t)
	b.api(t, "/v1/attr", url.Values{"p": {b.rel}, "a": {"arm"}})
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			from := i * 2_000_000
			code, got := b.read(t, from, from+300_000)
			if code != http.StatusPartialContent || !bytes.Equal(got, b.data[from:from+300_001]) {
				t.Errorf("plage %d : statut %d, %d octets", from, code, len(got))
			}
		}()
	}
	wg.Wait()
	if code, got := b.read(t, 0, len(b.data)-1); code != http.StatusPartialContent || !bytes.Equal(got, b.data) {
		t.Fatalf("lecture entière : %d, %d octets", code, len(got))
	}
	if n := b.links.Load(); n != 1 {
		t.Fatalf("%d liens demandés pour une lecture, 1 attendu", n)
	}
}

func TestHTTPRefusals(t *testing.T) {
	b := newHTTPBench(t)
	if resp, _ := http.Get(b.srv.URL + "/v1/dir?p=films"); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("sans clé : %d", resp.StatusCode)
	}
	bad := strings.Replace(b.media(), "/m/", "/m/0", 1)
	if resp, _ := http.Get(bad); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("mauvais jeton : %d", resp.StatusCode)
	}
	if code, _ := b.api(t, "/v1/stat", url.Values{"p": {"films/absent"}}); code != http.StatusNotFound {
		t.Fatalf("absent : %d", code)
	}
	if err := startHTTPFS("0.0.0.0:0", filepath.Join(t.TempDir(), "k"), b.h.st, b.h.root); err == nil {
		t.Fatal("adresse publique acceptée")
	}
}

func TestLinkGuard(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	path := filepath.Join(t.TempDir(), "links.json")
	mk := func() *linkGuard {
		g := newLinkGuard(func(id string) bool { return id != "non-armé" }, path)
		g.now, g.perFile, g.perHour, g.perDay = func() time.Time { return now }, 2, 3, 5
		return g
	}
	g := mk()
	if g.take("non-armé", "s-non-armé") == nil {
		t.Fatal("lien accordé sans lecture")
	}
	if g.take("a", "s-a") != nil || g.take("a", "s-a") != nil || g.take("a", "s-a") == nil {
		t.Fatal("plafond par fichier")
	}
	if g.take("b", "s-b") != nil || g.take("c", "s-c") == nil {
		t.Fatal("plafond par heure")
	}
	now = now.Add(61 * time.Minute)
	g = mk() // redémarrage : le compte du jour est relu
	if g.take("a", "s-a") != nil || g.take("b", "s-b") != nil || g.take("c", "s-c") == nil {
		t.Fatal("plafond par jour perdu au redémarrage")
	}
	now = now.Add(25 * time.Hour)
	if g.take("c", "s-c") != nil {
		t.Fatal("plafonds non levés le lendemain")
	}
}

// Un lien refusé par le débrideur n'est pas redemandé en boucle.
func TestDeadLinkIsBounded(t *testing.T) {
	b := newHTTPBench(t)
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.links.Add(1)
		http.Error(w, "non", http.StatusInternalServerError)
	}))
	defer bad.Close()
	b.h.st.res.cfg.base = bad.URL
	b.api(t, "/v1/attr", url.Values{"p": {b.rel}, "a": {"arm"}})
	for range 20 {
		b.read(t, 0, 99)
	}
	if n := b.links.Load(); n != 1 {
		t.Fatalf("%d demandes pour un lien mort, 1 attendue", n)
	}
}

// Trois refus de suite (compte bloqué, panne) suspendent toutes les demandes.
func TestLinkGuardPausesAfterFailures(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	g := newLinkGuard(func(string) bool { return true }, "")
	g.now = func() time.Time { return now }
	for _, s := range []string{"a", "b", "c"} {
		if err := g.take(s, s); err != nil {
			t.Fatal(err)
		}
		g.done(s, false)
		if g.take(s, s) == nil {
			t.Fatal("source refusée redemandée aussitôt")
		}
	}
	if g.take("d", "d") == nil {
		t.Fatal("demandes non suspendues")
	}
	now = now.Add(linkPauseTime + time.Second)
	if g.take("d", "d") != nil {
		t.Fatal("suspension jamais levée")
	}
	g.done("d", true)
	if g.take("e", "e") != nil || g.take("a", "a") == nil {
		t.Fatal("reprise : e doit passer, a rester écartée")
	}
}

// Avec une clé AllDebrid, le lien est échangé directement, une seule fois ; un compte refusé
// n'est pas relancé.
func TestAlkoDirectUnlock(t *testing.T) {
	for _, refused := range []bool{false, true} {
		b := newHTTPBench(t)
		cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.ServeContent(w, r, "x", time.Unix(1, 0), bytes.NewReader(b.data))
		}))
		defer cdn.Close()
		var unlocks atomic.Int64
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			unlocks.Add(1)
			if r.Header.Get("Authorization") != "Bearer cle-test" || r.FormValue("link") != "https://exemple/f/abc" {
				t.Error("demande mal formée")
			}
			if refused {
				fmt.Fprint(w, `{"status":"error","error":{"code":"AUTH_BLOCKED","message":"compte https://x/y"}}`)
				return
			}
			fmt.Fprintf(w, `{"status":"success","data":{"link":"%s/f"}}`, cdn.URL)
		}))
		defer api.Close()
		oldAPI, oldSrc := allDebridAPI, alkoSourceURL
		allDebridAPI = api.URL
		alkoSourceURL = func(_ context.Context, _, id string) (string, error) {
			if id != "p1234567" {
				t.Errorf("identifiant %q", id)
			}
			return "https://exemple/f/abc", nil
		}
		defer func() { allDebridAPI, alkoSourceURL = oldAPI, oldSrc }()
		file := filepath.Join(t.TempDir(), "k")
		if err := os.WriteFile(file, []byte("cle-test\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("SFFS_ALLDEBRID_KEY_FILE", file)
		b.api(t, "/v1/attr", url.Values{"p": {b.rel}, "a": {"arm"}})
		for range 10 {
			code, got := b.read(t, 100, 5000)
			if !refused && (code != http.StatusPartialContent || !bytes.Equal(got, b.data[100:5001])) {
				t.Fatalf("lecture directe : %d", code)
			}
		}
		if unlocks.Load() != 1 || b.links.Load() != 0 {
			t.Fatalf("refus=%v : %d échanges, %d passages par StreamFusion", refused, unlocks.Load(), b.links.Load())
		}
	}
}
