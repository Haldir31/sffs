package main

// Demandes de Silo (plugin silo.requests.sffs) : un titre demandé est débloqué (gate.go), cherché
// chez les indexeurs Usenet (usenet.go) et suivi jusqu'à ce qu'il ait des versions dans le
// catalogue. Tant qu'il n'en a pas, il est recherché de nouveau toutes les 6 heures (au plus
// requestBatch titres par passage, dans les budgets des indexeurs) : une release publiée plus tard
// le rendra disponible, comme la file des titres sans fichier d'Ether-Remix. Rien n'est récupéré
// (ni NZB, ni débridage) avant une lecture.

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"sort"
	"strconv"
	"sync"
	"time"
)

const (
	requestRetry = 6 * time.Hour
	requestBatch = 20
	requestEvery = 30 * time.Minute
)

type titleRequest struct {
	Kind       string    `json:"kind"` // movie | series
	TMDB       int64     `json:"tmdb"`
	Title      string    `json:"title,omitempty"`
	Year       int       `json:"year,omitempty"`
	Requester  string    `json:"requester,omitempty"`
	At         time.Time `json:"at"`
	LastSearch time.Time `json:"last_search,omitempty"`
	Searches   int       `json:"searches,omitempty"`
	Available  time.Time `json:"available,omitempty"`
}

func (t *titleRequest) key() gateKey {
	return gateKey{series: t.Kind == "series", tmdb: t.TMDB}
}

type requestStore struct {
	mu    sync.Mutex
	path  string
	items map[string]*titleRequest
}

var requests = &requestStore{items: map[string]*titleRequest{}}

// catalogRoot : arborescence en service (état des demandes), nil avant le montage.
var catalogRoot *rootNode

func configureRequests(path string) {
	requests.path = path
	if b, err := os.ReadFile(path); err == nil {
		var items map[string]*titleRequest
		if json.Unmarshal(b, &items) == nil && items != nil {
			requests.items = items
		}
	}
	go requests.loop()
}

func (s *requestStore) save() {
	if s.path == "" {
		return
	}
	s.mu.Lock()
	b, err := json.MarshalIndent(s.items, "", " ")
	s.mu.Unlock()
	if err != nil {
		return
	}
	tmp := s.path + ".tmp"
	if os.WriteFile(tmp, b, 0o600) == nil {
		_ = os.Rename(tmp, s.path)
	}
}

// versions : fichiers présentés pour le titre (0 s'il n'est pas dans le catalogue).
func titleVersions(k gateKey) int {
	n := catalogRoot
	if n == nil {
		return 0
	}
	kind := "film"
	if k.series {
		kind = "série"
	}
	t, ok := n.catalogTitle(kind, k.tmdb, 0)
	if !ok || t == nil {
		return 0
	}
	if !k.series {
		return len(t.Files)
	}
	total := 0
	for _, c := range t.Counts {
		total += c
	}
	if total == 0 {
		total = len(t.Files)
	}
	return total
}

type requestState struct {
	Status   string `json:"status"` // completed (disponible) | queued (en recherche)
	Versions int    `json:"versions"`
	Message  string `json:"message"`
	Key      string `json:"key"`
}

func (s *requestStore) state(k gateKey) requestState {
	n := titleVersions(k)
	st := requestState{Key: k.String(), Versions: n}
	s.mu.Lock()
	r := s.items[k.String()]
	if n > 0 && r != nil && r.Available.IsZero() {
		r.Available = time.Now().UTC()
	}
	s.mu.Unlock()
	switch {
	case n > 0:
		st.Status, st.Message = "completed", fmt.Sprintf("Disponible : %d fichiers", n)
	case r != nil && r.Searches > 0:
		st.Status = "queued"
		st.Message = fmt.Sprintf("En attente d'une release (StreamFusion, Usenet) ; dernière recherche %s, nouvelle recherche toutes les %d h",
			r.LastSearch.Local().Format("02/01 15:04"), int(requestRetry.Hours()))
	default:
		st.Status, st.Message = "queued", "Recherche en cours (StreamFusion, Usenet)"
	}
	return st
}

// add enregistre une demande et lance tout de suite déblocage et recherche.
func (s *requestStore) add(k gateKey, title string, year int, who string) requestState {
	s.mu.Lock()
	r := s.items[k.String()]
	fresh := r == nil
	if fresh {
		kind := "movie"
		if k.series {
			kind = "series"
		}
		r = &titleRequest{Kind: kind, TMDB: k.tmdb, Title: title, Year: year, Requester: who, At: time.Now().UTC()}
		s.items[k.String()] = r
	}
	s.mu.Unlock()
	if fresh {
		log.Printf("demande : %s %q (%d) par %s", k, title, year, who)
	}
	if !gate.unlock(k, "demande") {
		// Déjà présenté (ou catalogue sans filtre) : la recherche Usenet se fait quand même.
		usenet.wantTitle(k)
		select {
		case gate.requests <- k:
		default:
		}
	}
	valid.ask(k)
	s.search(r, false)
	s.save()
	return s.state(k)
}

// search note une recherche (faite par usenet.go) ; force ignore le délai entre deux recherches.
func (s *requestStore) search(r *titleRequest, force bool) {
	s.mu.Lock()
	r.LastSearch = time.Now().UTC()
	r.Searches++
	s.mu.Unlock()
	if force && usenet != nil {
		k := r.key()
		go func() {
			if usenet.searchTitleWithin(k, requestRetry) > 0 {
				select {
				case gate.requests <- k:
				default:
				}
			}
		}()
	}
}

// loop recherche de nouveau les demandes encore sans version.
func (s *requestStore) loop() {
	tick := time.NewTicker(requestEvery)
	defer tick.Stop()
	for range tick.C {
		s.mu.Lock()
		var due []*titleRequest
		for _, r := range s.items {
			// Plus aucun fichier (torrents jamais validés, release retirée) : de nouveau en attente.
			if !r.Available.IsZero() && catalogRoot != nil && titleVersions(r.key()) == 0 {
				r.Available = time.Time{}
			}
			if r.Available.IsZero() && time.Since(r.LastSearch) >= requestRetry {
				due = append(due, r)
			}
		}
		s.mu.Unlock()
		sort.Slice(due, func(i, j int) bool { return due[i].LastSearch.Before(due[j].LastSearch) })
		done := 0
		for _, r := range due {
			if titleVersions(r.key()) > 0 {
				s.state(r.key())
				continue
			}
			if done >= requestBatch || !usenet.roomForQueue() {
				break
			}
			s.search(r, true)
			done++
		}
		if done > 0 {
			log.Printf("demandes : %d titres recherchés de nouveau", done)
			s.save()
		}
	}
}

type requestView struct {
	titleRequest
	Status   string `json:"status"`
	Versions int    `json:"versions"`
}

func (s *requestStore) view() []requestView {
	s.mu.Lock()
	items := make([]*titleRequest, 0, len(s.items))
	for _, r := range s.items {
		cp := *r
		items = append(items, &cp)
	}
	s.mu.Unlock()
	sort.Slice(items, func(i, j int) bool { return items[i].At.After(items[j].At) })
	out := make([]requestView, 0, len(items))
	for _, r := range items {
		st := s.state(r.key())
		out = append(out, requestView{titleRequest: *r, Status: st.Status, Versions: st.Versions})
	}
	return out
}

// ---------------------------------------------------------------- API (socket et interface web)

// requestTitle : POST /api/request {"kind":"movie"|"series","tmdb":123,"title":"…","year":2020,"requester":"…"}.
func (u *uiServer) requestTitle(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Kind      string `json:"kind"`
		TMDB      int64  `json:"tmdb"`
		Title     string `json:"title"`
		Year      int    `json:"year"`
		Requester string `json:"requester"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&in) != nil || in.TMDB <= 0 {
		http.Error(w, "kind et tmdb attendus", http.StatusBadRequest)
		return
	}
	k := gateKey{series: in.Kind == "series" || in.Kind == "tv" || in.Kind == "série", tmdb: in.TMDB}
	writeJSON(w, requests.add(k, in.Title, in.Year, in.Requester))
}

// requestStatus : GET /api/request/status?kind=movie&tmdb=123.
func (u *uiServer) requestStatus(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	id, err := strconv.ParseInt(q.Get("tmdb"), 10, 64)
	if err != nil || id <= 0 {
		http.Error(w, "tmdb attendu", http.StatusBadRequest)
		return
	}
	kind := q.Get("kind")
	writeJSON(w, requests.state(gateKey{series: kind == "series" || kind == "tv" || kind == "série", tmdb: id}))
}

// requestBulk : POST /api/request/bulk {"requester":"…","items":[{"kind":"movie","tmdb":1,"title":"…","year":2000}]}.
// Import groupé (ex. titres d'InfiniDysk) : titres débloqués sans recherche immédiate puis
// rechargés ; la file des demandes cherche ensuite ceux qui restent sans version, à son rythme.
func (u *uiServer) requestBulk(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Requester string `json:"requester"`
		Items     []struct {
			Kind  string `json:"kind"`
			TMDB  int64  `json:"tmdb"`
			Title string `json:"title"`
			Year  int    `json:"year"`
		} `json:"items"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<20)).Decode(&in) != nil || len(in.Items) == 0 {
		http.Error(w, "items attendus", http.StatusBadRequest)
		return
	}
	var keys []gateKey
	added := 0
	requests.mu.Lock()
	for _, it := range in.Items {
		if it.TMDB <= 0 {
			continue
		}
		k := gateKey{series: it.Kind == "series" || it.Kind == "tv" || it.Kind == "série", tmdb: it.TMDB}
		keys = append(keys, k)
		if _, ok := requests.items[k.String()]; !ok {
			kind := "movie"
			if k.series {
				kind = "series"
			}
			requests.items[k.String()] = &titleRequest{Kind: kind, TMDB: k.tmdb, Title: it.Title, Year: it.Year, Requester: in.Requester, At: time.Now().UTC()}
			added++
		}
	}
	requests.mu.Unlock()
	unlocked := gate.unlockQuiet(keys, "import "+in.Requester)
	requests.save()
	go func() {
		for _, k := range keys {
			usenetTouched <- k // rechargement par la surveillance (par lots de 500)
		}
	}()
	log.Printf("demandes : import de %d titres (%s), %d nouveaux, %d débloqués", len(keys), in.Requester, added, unlocked)
	writeJSON(w, map[string]int{"titles": len(keys), "added": added, "unlocked": unlocked})
}

// usenetStatus : GET /api/usenet (compteurs Usenet et demandes, interface web).
func (u *uiServer) usenetStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{"usenet": usenet.view(), "requests": requests.view()})
}
