package main

import (
	"context"
	"testing"
	"time"
)

func TestAlkoDownSubstitutes(t *testing.T) {
	r := newResolver(config{})
	v := &version{id: "alko-1", infoHash: alkoPrefix + "1", imdb: "tt1", mediaType: "movie", bucket: "1080", size: 100, sizeExact: true, origSize: 100, origExact: true}
	done := make(chan struct{})
	close(done)
	e := &cacheEntry{at: time.Now(), done: done, srcs: []streamSrc{
		{hash: alkoPrefix + "1", instant: true, bucket: "1080", size: 100},
		{hash: "abc", instant: true, bucket: "1080", file: "Film.1080p.mkv", path: "/playback/x"},
	}, instant: map[string]bool{alkoPrefix + "1": true, "abc": true}}
	r.cc.entries["movie/tt1"] = e
	if !r.cached(context.Background(), v) || r.substituted(v) {
		t.Fatal("fichier des Alkodiques en service : lu tel quel")
	}
	r.alkoDown[v.infoHash] = time.Now()
	if !r.cached(context.Background(), v) || !r.substituted(v) || r.servedHash(v) != "abc" {
		t.Fatalf("remplaçante attendue, servi %q", r.servedHash(v))
	}
	r.alkoDown[v.infoHash] = time.Now().Add(-7 * time.Hour)
	if !r.cached(context.Background(), v) || r.substituted(v) || v.size != 100 {
		t.Fatal("retour au fichier des Alkodiques après la mise de côté")
	}
}
