package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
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
