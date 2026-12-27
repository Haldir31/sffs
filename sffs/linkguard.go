package main

// Garde des liens AllDebrid. AllDebrid sanctionne les liens demandés en masse sans être
// téléchargés : un lien n'est demandé que pour un fichier armé (une lecture lancée), et jamais
// au-delà de plafonds par fichier, par heure et par jour. Le compte du jour survit à un
// redémarrage. Plafond atteint : la lecture échoue, aucune demande ne part.

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

var errLinkNotArmed = errors.New("lien refusé : aucune lecture en cours pour ce fichier")

type linkGuard struct {
	armed   func(id string) bool
	perFile int // demandes par fichier et par heure
	perHour int
	perDay  int
	path    string
	now     func() time.Time

	mu    sync.Mutex
	times []time.Time            // demandes des dernières 24 h
	files map[string][]time.Time // par fichier, dernière heure
	bad   map[string]time.Time   // source dont le lien a été refusé -> fin de sa mise à l'écart
	fails int                    // échecs de suite, toutes sources confondues
	pause time.Time              // fin de la suspension générale
}

const (
	badLinkFor    = 30 * time.Minute // source refusée : aucune nouvelle demande avant
	maxLinkFails  = 3                // échecs de suite avant suspension générale
	linkPauseTime = 15 * time.Minute // un seul essai après, puis nouvelle suspension s'il échoue
)

// done note le résultat d'une demande. Un refus écarte la source ; maxLinkFails refus de suite
// (compte bloqué, StreamFusion ou AllDebrid en panne) suspendent toutes les demandes.
func (g *linkGuard) done(source string, ok bool) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if ok {
		g.fails = 0
		delete(g.bad, source)
		return
	}
	now := g.now()
	g.bad[source] = now.Add(badLinkFor)
	if g.fails++; g.fails >= maxLinkFails {
		g.pause = now.Add(linkPauseTime)
		log.Printf("liens AllDebrid : %d refus de suite, demandes suspendues %s", g.fails, linkPauseTime)
	}
}

func newLinkGuard(armed func(string) bool, path string) *linkGuard {
	g := &linkGuard{armed: armed, path: path, now: time.Now, files: map[string][]time.Time{}, bad: map[string]time.Time{},
		perFile: envInt("SFFS_LINKS_PER_FILE", 4), perHour: envInt("SFFS_LINKS_PER_HOUR", 40), perDay: envInt("SFFS_LINKS_PER_DAY", 200)}
	if b, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(b, &g.times)
	}
	return g
}

func since(ts []time.Time, t time.Time) []time.Time {
	out := ts[:0:0]
	for _, x := range ts {
		if x.After(t) {
			out = append(out, x)
		}
	}
	return out
}

// take admet une demande de lien pour le fichier id, servi par source, ou dit pourquoi elle est
// refusée.
func (g *linkGuard) take(id, source string) error {
	if g == nil {
		return nil
	}
	if g.armed == nil || !g.armed(id) {
		return errLinkNotArmed
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	hour := now.Add(-time.Hour)
	g.times = since(g.times, now.Add(-24*time.Hour))
	for k, ts := range g.files {
		if ts = since(ts, hour); len(ts) == 0 {
			delete(g.files, k)
		} else {
			g.files[k] = ts
		}
	}
	lastHour := len(since(g.times, hour))
	for k, until := range g.bad {
		if !now.Before(until) {
			delete(g.bad, k)
		}
	}
	_, bad := g.bad[source]
	switch {
	case now.Before(g.pause):
		return errors.New("lien refusé : demandes suspendues après plusieurs échecs de suite")
	case bad:
		return errors.New("lien refusé : cette source vient d'échouer")
	case len(g.files[id]) >= g.perFile:
		return fmt.Errorf("lien refusé : %d demandes en une heure pour ce fichier", g.perFile)
	case lastHour >= g.perHour:
		return fmt.Errorf("lien refusé : plafond de %d liens par heure", g.perHour)
	case len(g.times) >= g.perDay:
		return fmt.Errorf("lien refusé : plafond de %d liens par jour", g.perDay)
	}
	g.times = append(g.times, now)
	g.files[id] = append(g.files[id], now)
	log.Printf("lien AllDebrid demandé : %s (%d sur 1 h, %d sur 24 h)", id, lastHour+1, len(g.times))
	if g.path != "" {
		b, _ := json.Marshal(g.times)
		if os.WriteFile(g.path+".tmp", b, 0o600) == nil {
			_ = os.Rename(g.path+".tmp", g.path)
		}
	}
	return nil
}

var urlInText = regexp.MustCompile(`https?://\S+`)

// shortDetail résume une réponse d'erreur pour le journal, sans adresse (elles portent des clés).
func shortDetail(b []byte) string {
	s := strings.Join(strings.Fields(urlInText.ReplaceAllString(strings.ToValidUTF8(string(b), "?"), "<adresse>")), " ")
	if r := []rune(s); len(r) > 200 {
		s = string(r[:200]) + "…"
	}
	return s
}
