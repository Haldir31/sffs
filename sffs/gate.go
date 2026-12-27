package main

// Catalogue limité aux sources propres (SFFS_ALKO_ONLY=1). Un film ou une série
// n'est présenté que s'il a au moins un fichier des Alkodiques, une release
// Usenet (veille, rattrapage ou recherche), ou s'il a été demandé (plugin de
// demandes de Silo, import groupé, POST /api/unlock) ; ses autres versions
// (torrents de StreamFusion) restent alors proposées. Les autres titres de
// StreamFusion sont masqués : ni l'historique des lectures ni une recherche
// dans Silo ne les débloquent (une recherche interroge seulement les
// indexeurs Usenet). La liste des titres demandés est gardée sur disque
// (SFFS_UNLOCK_FILE). Rien n'est demandé au débrideur ici : la disponibilité
// est vérifiée à la lecture, comme pour toute version.
//
// SFFS_STRICT_SOURCES=1 (implique SFFS_ALKO_ONLY) : les titres non demandés ne montrent que
// leurs fichiers des Alkodiques et leurs releases Usenet, aucun torrent de StreamFusion.
//
// Les torrents d'un titre demandé sont testés chez AllDebrid, les meilleurs d'abord, et seuls
// ceux qui y sont prêts sont présentés (validate.go). Ses versions sont montrées sans filtre de
// langue, de qualité ni d'encodage (open). Un import groupé ne teste aucun torrent.

import (
	"crypto/subtle"
	"encoding/json"
	"log"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

type gateKey struct {
	series bool
	tmdb   int64
}

func (k gateKey) String() string {
	if k.series {
		return "series:" + strconv.FormatInt(k.tmdb, 10)
	}
	return "movie:" + strconv.FormatInt(k.tmdb, 10)
}

func parseGateKey(s string) (gateKey, bool) {
	kind, id, ok := strings.Cut(s, ":")
	n, err := strconv.ParseInt(id, 10, 64)
	if !ok || err != nil || n <= 0 || (kind != "movie" && kind != "series") {
		return gateKey{}, false
	}
	return gateKey{series: kind == "series", tmdb: n}, true
}

type unlockEntry struct {
	At     time.Time `json:"at"`
	Reason string    `json:"reason"`
}

type titleGate struct {
	enabled  bool
	strict   bool // SFFS_STRICT_SOURCES : torrents pour les seuls titres demandés
	path     string
	mu       sync.Mutex
	unlocked map[gateKey]unlockEntry // titres demandés
	requests chan gateKey            // titres à charger maintenant (surveillance)
}

// gate : le filtre du processus (désactivé tant que configureGate n'a pas été appelé).
var gate = &titleGate{unlocked: map[gateKey]unlockEntry{}, requests: make(chan gateKey, 256)}

func configureGate(enabled bool, path string) {
	g := gate
	g.mu.Lock()
	g.enabled, g.path = enabled, path
	g.mu.Unlock()
	if !enabled {
		return
	}
	if dropped := g.load(); dropped > 0 {
		log.Printf("catalogue : %d titres débloqués sans demande (historique, recherche, Usenet) retirés de la liste", dropped)
		g.save()
	}
	if g.strict {
		log.Printf("catalogue : Alkodiques et Usenet seulement, toutes sources pour %d titres demandés", len(g.unlocked))
		return
	}
	log.Printf("catalogue : Alkodiques, Usenet et %d titres demandés", len(g.unlocked))
}

// requested : le déblocage vient-il d'une demande (et non de l'historique, d'une
// recherche ou d'une nouveauté Usenet, comme avant) ?
func requested(reason string) bool {
	return reason == "demande" || strings.HasPrefix(reason, "import ")
}

// load lit la liste et en écarte les déblocages qui ne sont pas des demandes ;
// renvoie leur nombre.
func (g *titleGate) load() int {
	b, err := os.ReadFile(g.path)
	if err != nil {
		return 0
	}
	var raw map[string]unlockEntry
	if json.Unmarshal(b, &raw) != nil {
		log.Printf("catalogue : %s illisible, liste vide", g.path)
		return 0
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	dropped := 0
	for s, e := range raw {
		if k, ok := parseGateKey(s); ok {
			if !requested(e.Reason) {
				dropped++
				continue
			}
			g.unlocked[k] = e
		}
	}
	return dropped
}

func (g *titleGate) save() {
	if g.path == "" {
		return
	}
	g.mu.Lock()
	raw := make(map[string]unlockEntry, len(g.unlocked))
	for k, e := range g.unlocked {
		raw[k.String()] = e
	}
	g.mu.Unlock()
	b, err := json.MarshalIndent(raw, "", " ")
	if err != nil {
		return
	}
	tmp := g.path + ".tmp"
	if os.WriteFile(tmp, b, 0o600) == nil {
		_ = os.Rename(tmp, g.path)
	}
}

// allow : le titre est-il présenté ? own : il a un fichier des Alkodiques ou une
// release Usenet ; sinon il faut qu'il ait été demandé.
func (g *titleGate) allow(series bool, tmdb int64, own bool) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.enabled || own {
		return true
	}
	_, ok := g.unlocked[gateKey{series: series, tmdb: tmdb}]
	return ok
}

// openPerQuality : versions gardées par qualité pour un titre ouvert. Une série populaire a des
// centaines de torrents par épisode.
const openPerQuality = 15

// open : le titre est-il présenté sans filtre ? own : il a un fichier des Alkodiques ou une
// release Usenet.
func (g *titleGate) open(k gateKey, own bool) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.enabled {
		return false
	}
	e, ok := g.unlocked[k]
	return ok && (!own || e.Reason == "demande")
}

// configFor : réglages de sélection du titre, sans filtre s'il est ouvert.
func (g *titleGate) configFor(cfg config, k gateKey, own bool) config {
	if cfg.candidates {
		return cfg
	}
	if g.open(k, own) {
		cfg.strict, cfg.requireHD = false, false
		cfg.allVersions, cfg.remux = true, true
		cfg.maxPerQuality = openPerQuality
	}
	return cfg
}

// isAsked : titre demandé un par un (pas un import groupé), dont les torrents peuvent être testés.
func (g *titleGate) isAsked(k gateKey) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.unlocked[k].Reason == "demande"
}

func (g *titleGate) asked() []gateKey {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []gateKey
	for k, e := range g.unlocked {
		if e.Reason == "demande" {
			out = append(out, k)
		}
	}
	return out
}

// unlock débloque un titre masqué et demande son chargement ; false s'il était déjà présenté.
func (g *titleGate) unlock(k gateKey, reason string) bool {
	g.mu.Lock()
	if !g.enabled {
		g.mu.Unlock()
		return false
	}
	// Un titre d'import redemandé dans Silo devient une vraie demande.
	if e, ok := g.unlocked[k]; ok && (e.Reason == "demande" || reason != "demande") {
		g.mu.Unlock()
		return false
	}
	g.unlocked[k] = unlockEntry{At: time.Now().UTC(), Reason: reason}
	g.mu.Unlock()
	g.save()
	usenet.wantTitle(k) // ses releases Usenet aussi (usenet.go)
	select {
	case g.requests <- k:
	default: // file pleine : le rechargement complet suivant le présentera
	}
	return true
}

// unlockQuiet débloque des titres sans recherche ni rechargement immédiat (l'appelant les fait
// recharger) ; renvoie le nombre de titres nouvellement débloqués.
func (g *titleGate) unlockQuiet(keys []gateKey, reason string) int {
	g.mu.Lock()
	if !g.enabled {
		g.mu.Unlock()
		return 0
	}
	n := 0
	now := time.Now().UTC()
	for _, k := range keys {
		if _, ok := g.unlocked[k]; ok {
			continue
		}
		g.unlocked[k] = unlockEntry{At: now, Reason: reason}
		n++
	}
	g.mu.Unlock()
	if n > 0 {
		g.save()
	}
	return n
}

// pending vide la file des titres à charger.
func (g *titleGate) pending() (mids, sids []int64) {
	for {
		select {
		case k := <-g.requests:
			if k.series {
				sids = append(sids, k.tmdb)
			} else {
				mids = append(mids, k.tmdb)
			}
		default:
			return
		}
	}
}

// authOrKey : session de l'interface web, ou clé « Authorization: Bearer <mot de passe> »
// (appels de Silo).
func (u *uiServer) authOrKey(h http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok &&
			subtle.ConstantTimeCompare([]byte(strings.TrimSpace(tok)), []byte(u.password)) == 1 {
			h(w, r)
			return
		}
		u.auth(h).ServeHTTP(w, r)
	})
}

// unlockTitle : POST /api/unlock {"kind":"movie"|"series","tmdb":123}.
func (u *uiServer) unlockTitle(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Kind string `json:"kind"`
		TMDB int64  `json:"tmdb"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&in) != nil || in.TMDB <= 0 {
		http.Error(w, "kind et tmdb attendus", http.StatusBadRequest)
		return
	}
	k := gateKey{series: in.Kind == "series" || in.Kind == "série" || in.Kind == "tv", tmdb: in.TMDB}
	added := gate.unlock(k, "demande")
	if added {
		log.Printf("déblocage demandé : %s", k)
	}
	writeJSON(w, map[string]any{"unlocked": added, "key": k.String()})
}

// unlockSearch : POST /api/unlock/search {"q":"…"} (recherche de Silo) : interroge les
// indexeurs Usenet ; les titres qu'ils trouvent sont présentés au rechargement. Les
// titres masqués de StreamFusion ne sont plus débloqués par une recherche.
func (u *uiServer) unlockSearch(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Q string `json:"q"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&in) != nil || strings.TrimSpace(in.Q) == "" {
		http.Error(w, "q attendu", http.StatusBadRequest)
		return
	}
	usenet.searchText(in.Q)
	writeJSON(w, map[string]any{"unlocked": []any{}})
}

// startUnlockSocket sert les déblocages sur une socket Unix (SFFS_API_SOCKET) : Silo,
// qui voit le dossier en lecture seule, y transmet ses recherches sans réseau ni mot
// de passe (la socket n'est accessible qu'au propriétaire, 0600).
func startUnlockSocket(path string) {
	if path == "" {
		return
	}
	_ = os.Remove(path)
	ln, err := net.Listen("unix", path)
	if err != nil {
		log.Printf("socket de déblocage %s : %v", path, err)
		return
	}
	_ = os.Chmod(path, 0o600)
	var u *uiServer // les gestionnaires ne lisent que gate
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/unlock", u.unlockTitle)
	mux.HandleFunc("POST /api/unlock/search", u.unlockSearch)
	mux.HandleFunc("POST /api/request", u.requestTitle) // plugin de demandes de Silo (requests.go)
	mux.HandleFunc("GET /api/request/status", u.requestStatus)
	mux.HandleFunc("POST /api/request/bulk", u.requestBulk)
	mux.HandleFunc("POST /api/music/add", musicAdd) // musique Deezer (music.go)
	mux.HandleFunc("GET /api/music", musicStatus)
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := srv.Serve(ln); err != nil {
			log.Printf("socket de déblocage arrêtée : %v", err)
		}
	}()
	log.Printf("socket de déblocage : %s", path)
}
