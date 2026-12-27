package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeAD : AllDebrid de test. ready : fichiers des torrents prêts ; own : magnet déjà sur le compte.
type fakeAD struct {
	ready    map[string][]string
	own      map[string]int64
	fail     string
	uploaded []string
	deleted  []string
	ids      map[string]string
}

func (f *fakeAD) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	r.ParseForm()
	ok := func(d any) { json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": d}) }
	switch r.URL.Path {
	case "/v4.1/magnet/status":
		ms := []any{}
		for _, id := range f.own {
			ms = append(ms, map[string]any{"id": id})
		}
		ok(map[string]any{"magnets": ms})
	case "/v4/magnet/upload":
		if f.fail != "" {
			fmt.Fprintf(w, `{"status":"error","error":{"code":%q}}`, f.fail)
			return
		}
		var ms []any
		for _, h := range r.Form["magnets[]"] {
			f.uploaded = append(f.uploaded, h)
			id, mine := f.own[h]
			if !mine {
				id = int64(1000 + len(f.uploaded))
			}
			f.ids[fmt.Sprint(id)] = h
			ms = append(ms, map[string]any{"hash": h, "id": id, "ready": f.ready[h] != nil})
		}
		ok(map[string]any{"magnets": ms})
	case "/v4/magnet/files":
		var ms []any
		for _, id := range r.Form["id[]"] {
			var fs []any
			for _, n := range f.ready[f.ids[id]] {
				fs = append(fs, map[string]any{"n": n, "s": 1 << 30, "l": "https://alldebrid.com/f/" + n})
			}
			ms = append(ms, map[string]any{"id": id, "files": []any{map[string]any{"n": "dossier", "e": fs}}})
		}
		ok(map[string]any{"magnets": ms})
	case "/v4/magnet/delete":
		f.deleted = append(f.deleted, f.ids[r.Form.Get("id")])
		ok(map[string]any{})
	}
}

func newFakeAD(t *testing.T, f *fakeAD) *validStore {
	t.Helper()
	f.ids = map[string]string{}
	srv := httptest.NewServer(f)
	old := allDebridAPI
	allDebridAPI = srv.URL
	t.Cleanup(func() { srv.Close(); allDebridAPI = old })
	key := filepath.Join(t.TempDir(), "k")
	os.WriteFile(key, []byte("cle"), 0o600)
	t.Setenv("SFFS_ALLDEBRID_KEY_FILE", key)
	s := newValidStore(config{langs: []string{"fr"}, strict: true}, filepath.Join(t.TempDir(), "validated.json"))
	s.pause = 0
	return s
}

func film(hash, bucket, rel string, lang int) *version {
	return &version{infoHash: hash, bucket: bucket, releaseKey: rel, langScore: lang, mediaType: "movie"}
}

func TestValidateRanksThenFallsBackToLight(t *testing.T) {
	f := &fakeAD{ready: map[string][]string{"light": {"f.mkv"}, "vo": {"v.mkv"}}}
	s := newFakeAD(t, f)
	vs := []*version{film("light", "1080", "film hdlight 1080p", 0), film("vo", "2160", "film 2160p", 1), film("full", "1080", "film 1080p bluray", 0)}
	tested, found, err := s.run(context.Background(), false, vs)
	if err != nil || tested != 2 || found != 1 {
		t.Fatalf("%d testés, %d prêts, %v", tested, found, err)
	}
	if strings.Join(f.uploaded, ",") != "full,light" {
		t.Fatalf("ordre %v : pleine qualité, puis HDLight, sans aller jusqu'à la VO", f.uploaded)
	}
	if s.file(vs[0]) == nil || s.file(vs[2]) != nil {
		t.Fatal("seul le HDLight est prêt")
	}
	if len(f.deleted) != 2 || len(s.trash) != 0 {
		t.Fatalf("magnets de test non supprimés : %v", f.deleted)
	}
	// Un second passage ne redemande rien.
	if tested, _, _ := s.run(context.Background(), false, vs); tested != 0 {
		t.Fatal("torrents testés deux fois")
	}
}

func TestValidateKeepsUserMagnets(t *testing.T) {
	f := &fakeAD{ready: map[string][]string{"mien": {"f.mkv"}}, own: map[string]int64{"mien": 7}}
	s := newFakeAD(t, f)
	if _, found, err := s.run(context.Background(), false, []*version{film("mien", "1080", "film", 0), film("autre", "1080", "film", 0)}); found != 1 || err != nil {
		t.Fatal(found, err)
	}
	if strings.Join(f.deleted, ",") != "autre" {
		t.Fatalf("supprimés : %v", f.deleted)
	}
}

func TestValidateSeriesPackFirst(t *testing.T) {
	f := &fakeAD{ready: map[string][]string{"pack": {"S.S01E01.mkv", "S.S01E02.mkv"}}}
	s := newFakeAD(t, f)
	ep := func(h string, e int) *version {
		return &version{infoHash: h, bucket: "1080", mediaType: "series", season: 1, episode: e, releaseKey: h}
	}
	vs := []*version{ep("pack", 1), ep("pack", 2), ep("pack", 3), ep("seul3", 3)}
	s.run(context.Background(), true, vs)
	if f.uploaded[0] != "pack" {
		t.Fatalf("ordre %v", f.uploaded)
	}
	if s.file(vs[1]).Name != "S.S01E02.mkv" || s.file(vs[2]) != nil {
		t.Fatal("mauvais fichier du pack")
	}
}

func TestValidateStops(t *testing.T) {
	f := &fakeAD{fail: "AUTH_BAD_APIKEY"}
	s := newFakeAD(t, f)
	var vs []*version
	for i := 0; i < 12; i++ {
		vs = append(vs, film(fmt.Sprint("h", i), "1080", "film", 0))
	}
	if tested, _, err := s.run(context.Background(), false, vs); err == nil || tested != validateBatch || len(s.m) != 0 {
		t.Fatalf("%d testés, %v", tested, err)
	}
	f.fail, s.perHour = "", 8
	if _, _, err := s.run(context.Background(), false, vs); err == nil || len(f.uploaded) != 0 {
		t.Fatalf("plafond ignoré : %v %v", err, f.uploaded)
	}
	// Titre déjà servi par Usenet : aucun torrent testé.
	s.perHour = 100
	if tested, _, _ := s.run(context.Background(), false, append(vs, film(usenetPrefix+"a", "1080", "film", 0))); tested != 0 {
		t.Fatal("torrents testés pour rien")
	}
}
