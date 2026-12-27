package main

import (
	"context"
	"encoding/json"
	"sort"
	"testing"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
)

func TestMusicFlac(t *testing.T) {
	album := func() *dzAlbum {
		return &dzAlbum{ID: "1", Title: "B", Artist: "A", Date: "2020-01-02", Tracks: []dzTrack{
			{ID: "10", Title: "Un", Track: 1, Disc: 1, Duration: 100, Size: 4_000_000, Format: "MP3_320", Flac: 10_000_000},
			{ID: "11", Title: "Deux", Track: 2, Disc: 1, Duration: 100, Size: 4_000_000, Format: "MP3_320"},
		}}
	}
	for flac, want := range map[bool][]string{false: {"01 - Un.mp3", "02 - Deux.mp3"}, true: {"01 - Un.flac", "02 - Deux.mp3"}} {
		root := &fs.Inode{}
		fs.NewNodeFS(root, &fs.Options{})
		m := &musicLib{conf: musicConf{flac: flac}, dir: root}
		m.apply(context.Background(), []*dzAlbum{album()}, false)
		dir := root.GetChild("A").GetChild("B (2020)")
		var got []string
		for n := range dir.Children() {
			got = append(got, n)
		}
		sort.Strings(got)
		if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
			t.Fatalf("flac=%v : %v", flac, got)
		}
		f := dir.GetChild(want[0]).Operations().(*musicFile)
		var p struct {
			Container string  `json:"container"`
			Codec     string  `json:"codec_audio"`
			Bitrate   int     `json:"bitrate"`
			Duration  float64 `json:"duration"`
		}
		_ = json.Unmarshal(f.probe, &p)
		if flac && (f.t.Size != 10_000_000 || p.Container != "flac" || p.Codec != "flac" || p.Bitrate != 800 || p.Duration != 100) {
			t.Fatalf("FLAC : %d %+v", f.t.Size, p)
		}
		if !flac && (f.t.Size != 4_000_000 || p.Container != "mp3" || p.Bitrate != 320) {
			t.Fatalf("MP3 : %d %+v", f.t.Size, p)
		}
	}
}

func TestAlbumStale(t *testing.T) {
	if (&dzAlbum{V: dzAlbumV, Fetched: time.Now()}).stale() || !(&dzAlbum{Fetched: time.Now()}).stale() || !(&dzAlbum{V: dzAlbumV}).stale() {
		t.Fatal("fiche périmée mal reconnue")
	}
}
