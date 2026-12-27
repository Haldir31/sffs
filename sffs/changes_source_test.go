package main

import (
	"context"
	"reflect"
	"testing"

	"github.com/hanwen/go-fuse/v2/fs"
)

// Les ajouts de la surveillance gardent leur source, titre par titre ; les fichiers inchangés ne comptent pas.
func TestTitleChangesSource(t *testing.T) {
	ctx := context.Background()
	mv := func(tmdb int64, dir string, ids ...string) *movie {
		m := &movie{tmdb: tmdb, dirName: dir}
		for _, id := range ids {
			m.versions = append(m.versions, &version{id: id, name: id + ".mkv", size: 1})
		}
		return m
	}
	n := &rootNode{st: &state{cfg: config{series: true}}, movies: []*movie{mv(1, "A {tmdb-1}", "alko-a")}}
	fs.NewNodeFS(n, &fs.Options{})
	stats.mu.Lock()
	stats.changes = nil
	stats.mu.Unlock()
	sh := &show{tmdb: 3, dirName: "C {tmdb-3}", seasons: map[int][]*version{1: {{id: "alko-c1", name: "c1.mkv"}, {id: "nzb-k-s01e02", name: "c2.mkv"}}}}
	n.applyPartial(ctx, []*movie{mv(1, "A {tmdb-1}", "alko-a", "nzb-x"), mv(2, "B {tmdb-2}", "alko-b1", "alko-b2")}, []*show{sh}, []int64{1, 2}, []int64{3})
	n.applyPartial(ctx, nil, nil, []int64{2}, nil)
	got := map[string]map[string]int{}
	for _, c := range stats.recentChanges(0) {
		got[c.Dir+" "+c.State] = c.AddedBy
	}
	want := map[string]map[string]int{
		"A {tmdb-1} modifié": {"usenet": 1},
		"B {tmdb-2} nouveau": {"alko": 2},
		"C {tmdb-3} nouveau": {"alko": 1, "usenet": 1},
		"B {tmdb-2} retiré":  nil,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("sources : %v", got)
	}
	if n.addedBy != nil {
		t.Fatal("compteur gardé après le passage")
	}
}
