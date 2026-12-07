package main

// Catalogue limité aux Alkodiques, comme Ether-Remix réglé sur « Films / Séries :
// uniquement les Alkodiques » avec une recherche sur tout le catalogue
// (SFFS_ALKO_ONLY=1). Un film ou une série n'est présenté que s'il a au moins
// un fichier des Alkodiques ; ses autres versions (torrents) restent proposées.
// Les autres titres de StreamFusion restent connus mais masqués : une recherche
// (Silo, ou POST /api/unlock/search) ou une demande (POST /api/unlock) les
// « débloque », et ils sont alors présentés avec leurs torrents, comme un titre
// trouvé par la recherche d'Ether se lit avec les autres sources. Les titres
// déjà lus (historique) sont débloqués d'office, pour que rien de ce qui a été
// regardé ne disparaisse. La liste est gardée sur disque (SFFS_UNLOCK_FILE).
// Rien n'est demandé au débrideur ici : la disponibilité est vérifiée à la
// lecture, comme pour toute version.

import (
	"crypto/subtle"
	"encoding/json"
	"log"
	"net"
	"net/http"
	"os"
	"regexp"
	"sort"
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
	path     string
	mu       sync.Mutex
	unlocked map[gateKey]unlockEntry
	hidden   map[gateKey]string // titres masqués -> nom du dossier (recherche)
	requests chan gateKey       // titres à charger maintenant (surveillance)
}

// gate : le filtre du processus (désactivé tant que configureGate n'a pas été appelé).
var gate = &titleGate{unlocked: map[gateKey]unlockEntry{}, hidden: map[gateKey]string{}, requests: make(chan gateKey, 256)}

func configureGate(enabled bool, path, historyPath string) {
	g := gate
	g.mu.Lock()
	g.enabled, g.path = enabled, path
	g.mu.Unlock()
	if !enabled {
		return
	}
	fresh := g.load()
	if fresh {
		n := g.seedFromHistory(historyPath)
		log.Printf("catalogue Alkodiques : %d titres déjà lus débloqués d'office", n)
		g.save()
	}
	log.Printf("catalogue Alkodiques : titres sans fichier des Alkodiques masqués, %d débloqués", len(g.unlocked))
}

// load lit la liste ; true si le fichier n'existait pas (premier démarrage du mode).
func (g *titleGate) load() bool {
	b, err := os.ReadFile(g.path)
	if err != nil {
		return true
	}
	var raw map[string]unlockEntry
	if json.Unmarshal(b, &raw) != nil {
		log.Printf("catalogue Alkodiques : %s illisible, liste vide", g.path)
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for s, e := range raw {
		if k, ok := parseGateKey(s); ok {
			g.unlocked[k] = e
		}
	}
	return false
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

var historyTMDB = regexp.MustCompile(`^(films|series)/[^/]*\{tmdb-(\d+)\}`)

// seedFromHistory débloque les titres de l'historique des lectures.
func (g *titleGate) seedFromHistory(path string) int {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	var plays []struct {
		Path string    `json:"path"`
		At   time.Time `json:"at"`
	}
	if json.Unmarshal(b, &plays) != nil {
		return 0
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	n := 0
	for _, p := range plays {
		m := historyTMDB.FindStringSubmatch(p.Path)
		if m == nil {
			continue
		}
		id, _ := strconv.ParseInt(m[2], 10, 64)
		k := gateKey{series: m[1] == "series", tmdb: id}
		if _, ok := g.unlocked[k]; !ok {
			g.unlocked[k] = unlockEntry{At: p.At, Reason: "historique"}
			n++
		}
	}
	return n
}

// allow : le titre est-il présenté ? Sinon il est retenu comme masqué (recherche).
func (g *titleGate) allow(series bool, tmdb int64, hasAlko bool, dirName string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.enabled {
		return true
	}
	k := gateKey{series: series, tmdb: tmdb}
	if hasAlko {
		delete(g.hidden, k)
		return true
	}
	if _, ok := g.unlocked[k]; ok {
		delete(g.hidden, k)
		return true
	}
	g.hidden[k] = dirName
	return false
}

// unlock débloque un titre masqué et demande son chargement ; false s'il était déjà présenté.
func (g *titleGate) unlock(k gateKey, reason string) bool {
	g.mu.Lock()
	if !g.enabled {
		g.mu.Unlock()
		return false
	}
	if _, ok := g.unlocked[k]; ok {
		g.mu.Unlock()
		return false
	}
	g.unlocked[k] = unlockEntry{At: time.Now().UTC(), Reason: reason}
	delete(g.hidden, k)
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
		delete(g.hidden, k)
		n++
	}
	g.mu.Unlock()
	if n > 0 {
		g.save()
	}
	return n
}

type gateHit struct {
	Kind string `json:"kind"` // film | série
	TMDB int64  `json:"tmdb"`
	Dir  string `json:"dir"`
}

// searchHidden : titres masqués dont le nom contient tous les mots de q.
func (g *titleGate) searchHidden(q string, limit int) []gateHit {
	words := strings.Fields(fold(q))
	if len(words) == 0 {
		return nil
	}
	g.mu.Lock()
	var hits []gateHit
	for k, d := range g.hidden {
		f := fold(d)
		ok := true
		for _, w := range words {
			if !strings.Contains(f, w) {
				ok = false
				break
			}
		}
		if ok {
			kind := "film"
			if k.series {
				kind = "série"
			}
			hits = append(hits, gateHit{Kind: kind, TMDB: k.tmdb, Dir: d})
		}
	}
	g.mu.Unlock()
	// Titre commençant par la recherche d'abord, puis le plus court (le plus proche).
	prefix := strings.Join(words, " ")
	sort.Slice(hits, func(i, j int) bool {
		pi, pj := strings.HasPrefix(fold(hits[i].Dir), prefix), strings.HasPrefix(fold(hits[j].Dir), prefix)
		if pi != pj {
			return pi
		}
		if len(hits[i].Dir) != len(hits[j].Dir) {
			return len(hits[i].Dir) < len(hits[j].Dir)
		}
		return hits[i].Dir < hits[j].Dir
	})
	if limit > 0 && len(hits) > limit {
		hits = hits[:limit]
	}
	return hits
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

// unlockSearch : POST /api/unlock/search {"q":"…"} débloque les 5 premiers titres masqués
// trouvés, comme la recherche d'Ether-Remix met ses 5 premiers résultats en tête de file.
func (u *uiServer) unlockSearch(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Q string `json:"q"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&in) != nil || strings.TrimSpace(in.Q) == "" {
		http.Error(w, "q attendu", http.StatusBadRequest)
		return
	}
	usenet.searchText(in.Q) // titres absents de StreamFusion : chez les indexeurs Usenet (usenet.go)
	hits := gate.searchHidden(in.Q, searchUnlockLimit)
	var unlocked []gateHit
	for _, h := range hits {
		if gate.unlock(gateKey{series: h.Kind == "série", tmdb: h.TMDB}, "recherche") {
			unlocked = append(unlocked, h)
		}
	}
	if len(unlocked) > 0 {
		log.Printf("recherche %q : %d titres débloqués", in.Q, len(unlocked))
	}
	if unlocked == nil {
		unlocked = []gateHit{}
	}
	writeJSON(w, map[string]any{"unlocked": unlocked})
}

const searchUnlockLimit = 5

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
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := srv.Serve(ln); err != nil {
			log.Printf("socket de déblocage arrêtée : %v", err)
		}
	}()
	log.Printf("socket de déblocage : %s", path)
}
