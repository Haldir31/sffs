package main

// Journal sans secret, et sans répétition.

import (
	"errors"
	"fmt"
	"net/url"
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

// refusalLog : un seul message par fichier refusé et par heure (une tâche de Silo en ouvrait
// des centaines de milliers par jour, chacun plusieurs fois).
type refusalLog struct {
	mu   sync.Mutex
	seen map[string]time.Time
}

var refusals = &refusalLog{seen: map[string]time.Time{}}

const refusalQuiet = time.Hour

func (r *refusalLog) first(id string) bool {
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	if t, ok := r.seen[id]; ok && now.Sub(t) < refusalQuiet {
		return false
	}
	if len(r.seen) > 100000 { // purge des entrées échues
		for k, t := range r.seen {
			if now.Sub(t) >= refusalQuiet {
				delete(r.seen, k)
			}
		}
	}
	r.seen[id] = now
	return true
}
