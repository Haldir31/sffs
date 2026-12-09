package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// Les fichiers des Alkodiques (sans infoHash) sont gardés comme remplaçantes possibles.
func TestFetchKeepsAlkoSources(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"streams":[
{"name":"⚡instant\nAllDebrid\n(2160p)","url":"http://x/playback/CFG/abc","infoHash":"ABCDEF","behaviorHints":{"filename":"Film.2160p.REMUX.mkv"}},
{"name":"⚡ instant\nAllDebrid\n(1080p)","description":"JB23. Film (2012) [1080p x265 MULTI].mkv\n🔎 Les alKODIques","url":"http://x/playback/CFG/alko/038c31be-81d2","infoHash":null,"behaviorHints":{"videoSize":1}},
{"name":"autre","url":"http://x/ailleurs/1","infoHash":null}]}`))
	}))
	defer srv.Close()
	cc := &cacheChecker{client: srv.Client()}
	srcs, err := cc.fetch(config{base: srv.URL, streamCfg: "S"}, "movie", "tt1")
	if err != nil || len(srcs) != 2 {
		t.Fatalf("sources %+v err %v", srcs, err)
	}
	a := srcs[1]
	if a.hash != "alko:038c31be-81d2" || !a.instant || a.bucket != "1080" || a.path != "/playback/CFG/alko/038c31be-81d2" || a.file != "JB23. Film (2012) [1080p x265 MULTI].mkv" {
		t.Fatalf("source Alkodiques %+v", a)
	}
	if got := torrentsOnly([]string{"abcdef", a.hash}); len(got) != 1 || got[0] != "abcdef" {
		t.Fatalf("known %v", got)
	}
}

func TestAlkoVersion(t *testing.T) {
	r := alkoRow{playbackID: "0c9ad62f-df66-48f5-8b5c-0d7f12378484", tmdb: 480530, size: 11198867551,
		filename: "Creed.II.2018.MULTi.VFF.2160p.DV.BluRay.4KLight.TrueHD.Atmos.7.1.x265.mkv",
		media: `{"streams":[{"codec_name":"hevc","codec_type":"video","width":3840,"height":1608},
{"codec_name":"eac3","codec_type":"audio","channels":6,"tags":{"language":"fre"}},
{"codec_name":"truehd","codec_type":"audio","channels":8,"tags":{"language":"eng"}}]}`}
	cfg := config{langs: []string{"fr"}, remux: true, light: true}
	v := alkoVersion(cfg, r, "movie")
	if v == nil {
		t.Fatal("version écartée")
	}
	if v.infoHash != "alko:0c9ad62f-df66-48f5-8b5c-0d7f12378484" || v.bucket != "2160" || v.langScore != 0 || !v.available || !v.sizeExact {
		t.Fatalf("version %+v", v)
	}
	if v.name != "Creed.II.2018.MULTi.VFF.2160p.DV.BluRay.4KLight.TrueHD.Atmos.7.1.x265 [alko0c9a].mkv" {
		t.Fatalf("nom %q", v.name)
	}
	pi, _ := alkoProbe(r, ".mkv")
	if pi.CodecVideo != "hevc" || pi.CodecAudio != "eac3" || pi.Channels != 8 || !pi.DolbyVision || pi.Resolution != "2160p" || len(pi.Languages) != 2 {
		t.Fatalf("analyse %+v", pi)
	}
	if !sameFile([]*version{{size: 11198867551, sizeExact: true}}, r.size) {
		t.Fatal("même fichier qu'un torrent : à écarter")
	}
	res := &resolver{cfg: config{base: "http://sf", streamCfg: "CFG"}}
	if u := res.playbackURL(v); u != "http://sf/playback/CFG/alko/0c9ad62f-df66-48f5-8b5c-0d7f12378484" {
		t.Fatalf("lien %s", u)
	}
	if !res.cached(nil, v) {
		t.Fatal("Alkodiques : toujours en cache")
	}
}

// Torrent hors cache dont les Alkodiques ont le même fichier (même taille) : ce fichier le remplace,
// avant une autre release de même qualité.
func TestSubstituteSameFileFromAlko(t *testing.T) {
	other := streamSrc{hash: "autre", instant: true, bucket: "2160", remux: true}
	twin := streamSrc{hash: "alko:x", instant: true, bucket: "2160", size: 55997527634}
	e := &cacheEntry{at: time.Now(), done: make(chan struct{}), srcs: []streamSrc{other, twin},
		instant: map[string]bool{"autre": true, "alko:x": true}}
	close(e.done)
	r := &resolver{cc: &cacheChecker{entries: map[string]*cacheEntry{"movie/tt1": e}}, cache: map[string]resolved{}}
	v := &version{id: "v", infoHash: "orig", imdb: "tt1", mediaType: "movie", bucket: "2160", remux: true,
		size: 55997527634, sizeExact: true, origSize: 55997527634, origExact: true}
	if !r.cached(context.Background(), v) || r.servedHash(v) != "alko:x" {
		t.Fatalf("servi %s : le même fichier des Alkodiques est attendu", r.servedHash(v))
	}
}

// Sans analyse gardée par StreamFusion, les caractéristiques viennent du nom.
func TestAlkoProbeFromName(t *testing.T) {
	pi, langs := alkoProbe(alkoRow{playbackID: "x", filename: "Skyfall 2012 1080P AVC BLURAY MULTI REMUX DTS 5.1", media: "{}"}, ".mkv")
	if pi.CodecVideo != "h264" || pi.Resolution != "1080p" || pi.CodecAudio != "dts" || pi.Channels != 6 || len(langs) != 1 || langs[0] != "fr" {
		t.Fatalf("analyse %+v langues %v", pi, langs)
	}
}

func TestMergeSameFile(t *testing.T) {
	a := &version{id: "a", infoHash: "aaa", size: 2309702021, sizeExact: true}
	b := &version{id: "b", infoHash: "bbb", size: 2309702021, sizeExact: true}
	c := &version{id: "c", infoHash: "ccc", size: 2309702021, sizeExact: true}
	d := &version{id: "d", infoHash: "ddd", size: 999, sizeExact: true}
	est := &version{id: "e", infoHash: "eee", size: 2309702021} // taille estimée : gardée
	got := mergeSameFile([]*version{a, b, c, d, est})
	if len(got) != 3 || got[0] != a || got[1] != d || got[2] != est || len(a.twins) != 2 || a.twins[0] != "bbb" {
		t.Fatalf("versions %v jumeaux %v", got, a.twins)
	}
	// À la lecture : présentée hors cache, jumeau en cache -> servi à sa place.
	e := &cacheEntry{at: time.Now(), done: make(chan struct{}), srcs: []streamSrc{{hash: "aaa"}, {hash: "ccc", instant: true}},
		instant: map[string]bool{"ccc": true}}
	close(e.done)
	r := &resolver{cc: &cacheChecker{entries: map[string]*cacheEntry{"movie/tt1": e}}, cache: map[string]resolved{}}
	a.imdb, a.mediaType, a.origSize, a.origExact = "tt1", "movie", a.size, true
	if !r.cached(context.Background(), a) || r.servedHash(a) != "ccc" || a.size != 2309702021 {
		t.Fatalf("servi %s", r.servedHash(a))
	}
}

// 4K, 1080p et 720p présents : le 720p disparaît, et les fichiers des Alkodiques écartés
// deviennent les réserves des versions présentées.
func TestSelectDrops720AndKeepsAlkoSpares(t *testing.T) {
	cfg := config{perQuality: 2, langs: []string{"fr"}}
	mk := func(id, bucket string) *version {
		return &version{id: id, infoHash: alkoPrefix + id, bucket: bucket, releaseKey: id, available: true, name: id + ".x265.mkv"}
	}
	all := []*version{mk("a", "2160"), mk("b", "2160"), mk("c", "2160"), mk("d", "1080"), mk("e", "720")}
	shown := selectVersions(append([]*version(nil), all...), cfg, 0, cfg.perQuality)
	attachAlkoSpares(all, shown)
	if len(shown) != 3 || shown[0].id != "a" || shown[1].id != "b" || shown[2].id != "d" {
		t.Fatalf("présentées %v", shown)
	}
	if len(shown[0].spares) != 2 || shown[0].spares[0].id != "c" || shown[0].spares[1].id != "e" {
		t.Fatalf("réserves %v", shown[0].spares)
	}
	// Seul du 720p : gardé.
	if got := selectVersions([]*version{mk("f", "720")}, cfg, 0, 2); len(got) != 1 {
		t.Fatalf("720p seul écarté: %v", got)
	}
}

// Fichier des Alkodiques présenté mis de côté : la réserve de même qualité est servie, puis,
// si elle échoue aussi, la suivante (qualité voisine).
func TestAlkoSpareServedWhenDown(t *testing.T) {
	c := &version{id: "c", infoHash: alkoPrefix + "c", bucket: "2160", name: "c.mkv", size: 30}
	e := &version{id: "e", infoHash: alkoPrefix + "e", bucket: "1080", name: "e.mkv", size: 10}
	v := &version{id: "a", infoHash: alkoPrefix + "a", bucket: "2160", name: "a.mkv", size: 20, sizeExact: true,
		origSize: 20, origExact: true, mediaType: "movie", spares: []*version{e, c}}
	r := newResolver(config{base: "http://sf", streamCfg: "CFG"})
	r.alkoDown[v.infoHash] = time.Now()
	if !r.cached(context.Background(), v) || r.servedHash(v) != c.infoHash || v.sub.path != "/playback/CFG/alko/c" {
		t.Fatalf("servi %s", r.servedHash(v))
	}
	r.alkoDown[c.infoHash] = time.Now()
	r.mu.Lock()
	v.sub = nil
	r.mu.Unlock()
	if !r.cached(context.Background(), v) || r.servedHash(v) != e.infoHash {
		t.Fatalf("servi %s, réserve 1080p attendue", r.servedHash(v))
	}
	// L'original revient : on le sert de nouveau.
	delete(r.alkoDown, v.infoHash)
	if !r.cached(context.Background(), v) || r.servedHash(v) != v.infoHash {
		t.Fatalf("servi %s, original attendu", r.servedHash(v))
	}
}
