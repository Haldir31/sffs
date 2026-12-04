package main

// Journal sans secret, et sans répétition.

import (
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

// redactErr retire l'URL d'une erreur HTTP : celle de /playback ou de la liste StreamFusion
// porte la configuration de l'addon (clé AllDebrid comprise, en base64), celle du débrideur un
// lien signé. Seuls l'opération et l'hôte restent.
func redactErr(err error) error {
	var ue *url.Error
	if err == nil || !errors.As(err, &ue) {
		return err
	}
	host := "?"
	if u, perr := url.Parse(ue.URL); perr == nil && u.Host != "" {
		host = u.Host
	}
	return fmt.Errorf("%s %s: %w", ue.Op, host, ue.Err)
}

// refusalLog : les ouvertures refusées faute d'armement sont résumées une fois par heure.
// Silo retente des dizaines de milliers de fichiers différents chaque heure : même limité à un
// message par fichier et par heure, le journal grossissait de 300 Mo par jour. Seule la première
// de chaque période est écrite telle quelle ; le détail reste dans l'interface (stats.refused).
type refusalLog struct {
	mu    sync.Mutex
	start time.Time
	opens int
	files map[string]struct{}
	comms map[string]int
}

var refusals = &refusalLog{}

const refusalQuiet = time.Hour

// note compte un refus. first indique la première de la période (à écrire en entier) ;
// summary, s'il n'est pas vide, résume la période précédente, qui vient de se terminer.
func (r *refusalLog) note(id, comm string, now time.Time) (first bool, summary string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.files != nil && now.Sub(r.start) >= refusalQuiet {
		summary = r.summaryLocked(now)
		r.files = nil
	}
	if r.files == nil {
		r.start, r.opens, r.files, r.comms = now, 0, map[string]struct{}{}, map[string]int{}
		first = true
	}
	r.opens++
	r.files[id] = struct{}{}
	r.comms[comm]++
	return first, summary
}

func (r *refusalLog) summaryLocked(now time.Time) string {
	names := make([]string, 0, len(r.comms))
	for c := range r.comms {
		names = append(names, c)
	}
	sort.Slice(names, func(i, j int) bool { return r.comms[names[i]] > r.comms[names[j]] })
	parts := make([]string, 0, len(names))
	for i, c := range names {
		if i == 3 {
			parts = append(parts, "…")
			break
		}
		parts = append(parts, fmt.Sprintf("%s %d", c, r.comms[c]))
	}
	return fmt.Sprintf("refus open : %d ouvertures non armées sur %d fichiers en %s (%s)",
		r.opens, len(r.files), now.Sub(r.start).Round(time.Minute), strings.Join(parts, ", "))
}
