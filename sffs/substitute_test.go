package main

import (
	"context"
	"testing"
	"time"
)

func TestSubstituteRank(t *testing.T) {
	av1 := "Gladiator.2000.MULTi.VFF.1080p.DV.BluRay.HDlight.AC3.AV1-TiFou"
	hevc := "Gladiator 2000 MULTi VFi 1080p BluRay HDR10 E-AC3 x265-Winks"
	avc := "Gladiator.2000.Theatrical.Cut.MULTI.VFF.1080p.WEB.EAC3.5.1.H264-FW"
	if !(substituteRank("hevc", hevc) < substituteRank("hevc", avc) && substituteRank("hevc", avc) < substituteRank("hevc", av1)) {
		t.Error("original HEVC : HEVC, puis H.264, l'AV1 en dernier")
	}
	if substituteRank("av1", av1) != 0 {
		t.Error("original AV1 : l'AV1 en tête")
	}
	if codecOfName(av1) != "av1" || codecOfName(hevc) != "hevc" || codecOfName(avc) != "h264" || codecOfName("Film.1080p.BluRay") != "" {
		t.Error("codecOfName")
	}
}

// Une liste rafraîchie qui annonce de nouveau l'original ne change pas la source d'une version
// remplacée tant que la remplaçante reste en cache (sinon taille et octets changent en lecture).
func TestSubstituteSticksWhileCached(t *testing.T) {
	sub := streamSrc{hash: "remplacante", instant: true, bucket: "2160"}
	e := &cacheEntry{at: time.Now(), done: make(chan struct{}), srcs: []streamSrc{{hash: "orig", instant: true, bucket: "2160"}, sub},
		instant: map[string]bool{"orig": true, "remplacante": true}}
	close(e.done)
	r := &resolver{cc: &cacheChecker{entries: map[string]*cacheEntry{"movie/tt1": e}}, cache: map[string]resolved{}}
	v := &version{id: "v", infoHash: "orig", imdb: "tt1", mediaType: "movie", bucket: "2160", size: 55, sizeExact: true, origSize: 60, sub: &sub}
	if !r.cached(context.Background(), v) || r.servedHash(v) != "remplacante" || v.size != 55 {
		t.Fatalf("servi %s taille %d : la remplaçante doit rester", r.servedHash(v), v.size)
	}
	delete(e.instant, "remplacante")
	if !r.cached(context.Background(), v) || r.servedHash(v) != "orig" || v.size != 60 {
		t.Fatalf("servi %s taille %d : retour à l'original attendu", r.servedHash(v), v.size)
	}
}
