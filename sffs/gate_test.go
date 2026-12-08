package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func withGate(t *testing.T) *titleGate {
	t.Helper()
	old := gate
	gate = &titleGate{unlocked: map[gateKey]unlockEntry{}, requests: make(chan gateKey, 8)}
	t.Cleanup(func() { gate = old })
	return gate
}

func TestGateOwnSourcesAndRequests(t *testing.T) {
	g := withGate(t)
	dir := t.TempDir()
	list := filepath.Join(dir, "unlocked.json")
	// Liste d'avant : seuls les déblocages venus d'une demande sont gardés.
	os.WriteFile(list, []byte(`{"movie:7":{"at":"2026-11-01T00:00:00Z","reason":"historique"},
"series:81821":{"at":"2026-11-02T00:00:00Z","reason":"recherche"},
"movie:8":{"at":"2026-11-02T00:00:00Z","reason":"nouveauté Usenet"},
"movie:9":{"at":"2026-11-02T00:00:00Z","reason":"import InfiniDysk"},
"series:10":{"at":"2026-11-02T00:00:00Z","reason":"demande"}}`), 0o600)
	configureGate(true, list)

	if g.allow(false, 1, false) {
		t.Fatal("ni Alkodiques, ni Usenet, ni demande : masqué")
	}
	if !g.allow(false, 2, true) {
		t.Fatal("Alkodiques ou Usenet : présenté")
	}
	if g.allow(false, 7, false) || g.allow(true, 81821, false) || g.allow(false, 8, false) {
		t.Fatal("historique, recherche, nouveauté Usenet : plus débloqués")
	}
	if !g.allow(false, 9, false) || !g.allow(true, 10, false) {
		t.Fatal("demandes (import compris) : présentées")
	}
	if !g.unlock(gateKey{tmdb: 1}, "demande") || g.unlock(gateKey{tmdb: 1}, "demande") {
		t.Fatal("déblocage une seule fois")
	}
	if mids, sids := g.pending(); len(mids) != 1 || mids[0] != 1 || len(sids) != 0 {
		t.Fatalf("file %v %v", mids, sids)
	}

	// Redémarrage : la liste nettoyée est relue.
	g2 := withGate(t)
	configureGate(true, list)
	if !g2.allow(false, 1, false) || !g2.allow(false, 9, false) || g2.allow(false, 7, false) {
		t.Fatal("liste perdue ou non nettoyée au redémarrage")
	}
}

func TestGateDisabledShowsAll(t *testing.T) {
	g := withGate(t)
	if !g.allow(false, 1, false) || g.unlock(gateKey{tmdb: 1}, "demande") {
		t.Fatal("mode désactivé : tout est présenté, rien à débloquer")
	}
}

func TestUnlockSocket(t *testing.T) {
	g := withGate(t)
	g.enabled = true
	sock := filepath.Join(t.TempDir(), "s.sock")
	startUnlockSocket(sock)
	c := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", sock)
	}}}
	resp, err := c.Post("http://sffs/api/unlock/search", "application/json", strings.NewReader(`{"q":"introuvable"}`))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(body), `"unlocked":[]`) {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
	if mids, _ := g.pending(); len(mids) != 0 {
		t.Fatalf("une recherche ne débloque plus : file %v", mids)
	}
}
