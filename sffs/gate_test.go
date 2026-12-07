package main

import (
	"os"
	"path/filepath"
	"testing"
)

func withGate(t *testing.T) *titleGate {
	t.Helper()
	old := gate
	gate = &titleGate{unlocked: map[gateKey]unlockEntry{}, hidden: map[gateKey]string{}, requests: make(chan gateKey, 8)}
	t.Cleanup(func() { gate = old })
	return gate
}

func TestGateAlkoOnlyAndUnlock(t *testing.T) {
	g := withGate(t)
	dir := t.TempDir()
	hist := filepath.Join(dir, "play-history.json")
	os.WriteFile(hist, []byte(`[{"path":"films/Vu (2001) {tmdb-7}/Vu [aa].mkv","at":"2026-11-01T00:00:00Z"},
{"path":"series/Drama (2018) {tmdb-81821}/Season 01/Drama - S01E01 - x [bb].mkv","at":"2026-11-02T00:00:00Z"}]`), 0o600)
	configureGate(true, filepath.Join(dir, "unlocked.json"), hist)

	if g.allow(false, 1, false, "Ancien (1968) {tmdb-1}") {
		t.Fatal("sans fichier des Alkodiques : masqué")
	}
	if !g.allow(false, 2, true, "Alien (1979) {tmdb-2}") {
		t.Fatal("titre des Alkodiques : présenté")
	}
	if !g.allow(false, 7, false, "Vu (2001) {tmdb-7}") || !g.allow(true, 81821, false, "Drama (2018) {tmdb-81821}") {
		t.Fatal("déjà lus (historique) : débloqués d'office")
	}
	hits := g.searchHidden("ancien", 5)
	if len(hits) != 1 || hits[0].TMDB != 1 || hits[0].Kind != "film" {
		t.Fatalf("recherche %+v", hits)
	}
	if !g.unlock(gateKey{tmdb: 1}, "recherche") || g.unlock(gateKey{tmdb: 1}, "recherche") {
		t.Fatal("déblocage une seule fois")
	}
	if mids, sids := g.pending(); len(mids) != 1 || mids[0] != 1 || len(sids) != 0 {
		t.Fatalf("file %v %v", mids, sids)
	}
	if !g.allow(false, 1, false, "Ancien (1968) {tmdb-1}") || len(g.searchHidden("ancien", 5)) != 0 {
		t.Fatal("débloqué : présenté, plus dans les masqués")
	}

	// Redémarrage : la liste est relue, l'historique n'est pas réimporté.
	g2 := withGate(t)
	configureGate(true, filepath.Join(dir, "unlocked.json"), hist)
	if !g2.allow(false, 1, false, "x") || !g2.allow(false, 7, false, "x") {
		t.Fatal("liste perdue au redémarrage")
	}
}

func TestGateDisabledShowsAll(t *testing.T) {
	g := withGate(t)
	if !g.allow(false, 1, false, "x") || g.unlock(gateKey{tmdb: 1}, "demande") {
		t.Fatal("mode désactivé : tout est présenté, rien à débloquer")
	}
}
