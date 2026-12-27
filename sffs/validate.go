package main

// Torrents validés chez AllDebrid. Avec SFFS_STRICT_SOURCES=1, un torrent de StreamFusion n'est
// présenté que si sffs l'a trouvé prêt chez AllDebrid. La vérification n'a lieu que pour un titre
// demandé dans Silo, et seulement pour ce qui n'a ni Alkodiques ni Usenet :
//
//   - candidats classés : pleine qualité en langue préférée, encodages légers (HDLight…), puis les
//     mêmes en version originale ; un rang n'est testé que s'il reste quelque chose à trouver ;
//   - petits lots, plafonds par heure et par jour, arrêt à la première erreur d'AllDebrid ;
//   - la liste des magnets du compte est lue avant chaque passage : seuls les magnets créés par le
//     test sont supprimés, jamais ceux qui existaient ;
//   - les fichiers d'un torrent prêt sont retenus (validated.json) : à la lecture, le lien est
//     demandé directement, sous les plafonds de linkguard.go. Rien n'est débridé avant.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	validateBatch     = 5
	validatePerTitle  = 40                 // torrents testés au plus par titre et par passage
	validatePerTier   = 15                 // et par rang, pour atteindre les replis au même passage
	validateMovieGoal = 3                  // versions validées voulues pour un film
	validateRetryNo   = 3 * 24 * time.Hour // torrent absent : pas de nouveau test avant
	validateAgain     = 6 * time.Hour      // titre encore incomplet : nouveau passage
	validateDelay     = 30 * time.Second   // laisse la recherche Usenet passer d'abord
)

type validFile struct {
	Name string `json:"n"`
	Size int64  `json:"s"`
	Link string `json:"l"`
}

type validEntry struct {
	At    time.Time   `json:"at"`
	Files []validFile `json:"files,omitempty"` // vide : torrent absent d'AllDebrid
}

type validStore struct {
	path   string
	cfg    config
	client *http.Client
	delay  time.Duration
	pause  time.Duration // entre deux lots
	want   chan gateKey

	perHour, perDay int

	mu     sync.Mutex
	m      map[string]validEntry
	times  []time.Time // tests des dernières 24 h
	trash  []int64     // magnets de test pas encore supprimés
	titles map[string]time.Time
}

type validState struct {
	Torrents map[string]validEntry `json:"torrents"`
	Times    []time.Time           `json:"times,omitempty"`
	Trash    []int64               `json:"trash,omitempty"`
	Titles   map[string]time.Time  `json:"titles,omitempty"` // dernier passage par titre
}

var valid = newValidStore(config{}, "")

func newValidStore(cfg config, p string) *validStore {
	s := &validStore{path: p, cfg: cfg, client: &http.Client{Timeout: 45 * time.Second}, delay: validateDelay, pause: 3 * time.Second,
		want: make(chan gateKey, 256), m: map[string]validEntry{}, titles: map[string]time.Time{},
		perHour: envInt("SFFS_CHECKS_PER_HOUR", 80), perDay: envInt("SFFS_CHECKS_PER_DAY", 300)}
	if b, err := os.ReadFile(p); err == nil && p != "" {
		var st validState
		if json.Unmarshal(b, &st) == nil {
			if st.Torrents != nil {
				s.m = st.Torrents
			}
			if st.Titles != nil {
				s.titles = st.Titles
			}
			s.times, s.trash = st.Times, st.Trash
		}
	}
	return s
}

// configureValidation : avant le chargement du catalogue, qui en dépend.
func configureValidation(cfg config, dataDir string) {
	valid = newValidStore(cfg, filepath.Join(dataDir, "validated.json"))
}

func (s *validStore) save() {
	if s.path == "" {
		return
	}
	s.mu.Lock()
	b, err := json.Marshal(validState{s.m, s.times, s.trash, s.titles})
	s.mu.Unlock()
	if err == nil && os.WriteFile(s.path+".tmp", b, 0o600) == nil {
		_ = os.Rename(s.path+".tmp", s.path)
	}
}

// file : le fichier validé que lit cette version, nil si son torrent n'est pas validé.
func (s *validStore) file(v *version) *validFile {
	s.mu.Lock()
	e := s.m[v.infoHash]
	s.mu.Unlock()
	return pickValid(e.Files, v)
}

func pickValid(files []validFile, v *version) *validFile {
	var best *validFile
	for i := range files {
		f := &files[i]
		if v.mediaType == "series" {
			sn, ep, ok := parseEpisode(path.Base(f.Name))
			if !ok && len(files) > 1 || ok && (sn != v.sourceSeason() || ep != v.episode) {
				continue
			}
		}
		if best == nil || f.Size > best.Size {
			best = f
		}
	}
	return best
}

// apply ne garde que les torrents validés, avec la taille exacte du fichier lu.
func (s *validStore) apply(v *version) bool {
	f := s.file(v)
	if f == nil {
		return false
	}
	v.size, v.sizeExact, v.available = uint64(f.Size), true, true
	return true
}

// deny : AllDebrid n'a plus ce fichier. Le titre est rechargé et un autre torrent cherché.
func (s *validStore) deny(v *version) {
	s.mu.Lock()
	s.m[v.infoHash] = validEntry{At: time.Now()}
	k := gateKey{series: v.mediaType == "series", tmdb: v.tmdb}
	delete(s.titles, k.String())
	s.mu.Unlock()
	s.save()
	reloadTitle(k)
	s.ask(k)
}

func (s *validStore) ask(k gateKey) {
	if s == nil || !s.cfg.strict {
		return
	}
	select {
	case s.want <- k:
	default:
	}
}

func reloadTitle(k gateKey) {
	select {
	case gate.requests <- k:
	default:
	}
}

// loop traite les titres demandés un par un, et reprend ceux qui restent incomplets.
func (s *validStore) loop() {
	if !s.cfg.strict || allDebridKey() == "" {
		return
	}
	tick := time.NewTicker(30 * time.Minute)
	defer tick.Stop()
	for {
		select {
		case k := <-s.want:
			time.Sleep(s.delay)
			s.title(k)
		case <-tick.C:
			for _, k := range gate.asked() {
				s.mu.Lock()
				due := time.Since(s.titles[k.String()]) > validateAgain
				s.mu.Unlock()
				if due && titleVersions(k) == 0 {
					s.title(k)
				}
			}
		}
	}
}

func (s *validStore) title(k gateKey) {
	if !gate.isAsked(k) { // import groupé : jamais testé en masse
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	cands, err := s.candidates(ctx, k)
	if err != nil {
		log.Printf("validation %s : %v", k, err)
		return
	}
	tested, found, err := s.run(ctx, k.series, cands)
	s.mu.Lock()
	s.titles[k.String()] = time.Now()
	s.mu.Unlock()
	s.save()
	msg := ""
	if err != nil {
		msg = " ; arrêt : " + err.Error()
	}
	log.Printf("validation %s : %d torrents testés chez AllDebrid, %d prêts%s", k, tested, found, msg)
	if found > 0 {
		reloadTitle(k)
	}
}

// candidates charge toutes les versions du titre, torrents non validés compris.
func (s *validStore) candidates(ctx context.Context, k gateKey) ([]*version, error) {
	c := s.cfg
	c.candidates, c.partial = true, true
	c.strict, c.requireHD, c.cachedOnly = false, false, false
	c.allVersions, c.remux = true, true
	var out []*version
	if !k.series {
		c.tmdb = []int64{k.tmdb}
		movies, err := loadMovies(ctx, c)
		for _, m := range movies {
			out = append(out, m.versions...)
		}
		return out, err
	}
	c.seriesTmdb = []int64{k.tmdb}
	shows, err := loadSeries(ctx, c)
	for _, sh := range shows {
		for _, vs := range sh.seasons {
			out = append(out, vs...)
		}
	}
	return out, err
}

type epID struct{ s, e int }

type validCand struct {
	hash    string
	tier    int
	bucket  int
	remux   bool
	seen    bool // annoncé en cache par StreamFusion
	seeders int
	eps     map[epID]bool
}

// tier : 0 pleine qualité, 1 encodage léger, 2 basse définition ; +3 hors langue préférée.
func (s *validStore) tier(v *version) (tier, bucket int) {
	switch v.bucket {
	case "2160":
		bucket = 0
	case "1080":
		bucket = 1
	case "720":
		bucket = 2
	default:
		bucket = 3
	}
	if isLight(v.releaseKey+" "+v.name, "") {
		tier = 1
	}
	if bucket >= 2 {
		tier = 2
	}
	if len(s.cfg.langs) > 0 && v.langScore >= len(s.cfg.langs) {
		tier += 3
	}
	return
}

// run teste les candidats rang par rang jusqu'à couvrir le film, ou chaque épisode.
func (s *validStore) run(ctx context.Context, series bool, vs []*version) (tested, found int, err error) {
	missing := map[epID]int{} // versions encore voulues
	byHash := map[string]*validCand{}
	for _, v := range vs {
		id := epID{v.season, v.episode}
		if _, ok := missing[id]; !ok {
			missing[id] = 1
			if !series {
				missing[id] = validateMovieGoal
			}
		}
		if isAlko(v) || isUsenet(v) || s.file(v) != nil {
			missing[id] = 0
		}
	}
	for _, v := range vs {
		if isAlko(v) || isUsenet(v) {
			continue
		}
		s.mu.Lock()
		e, known := s.m[v.infoHash]
		s.mu.Unlock()
		if known && (len(e.Files) > 0 || time.Since(e.At) < validateRetryNo) {
			continue
		}
		c := byHash[v.infoHash]
		if c == nil {
			t, b := s.tier(v)
			c = &validCand{hash: v.infoHash, tier: t, bucket: b, remux: v.remux, seen: v.available, seeders: v.seeders, eps: map[epID]bool{}}
			byHash[v.infoHash] = c
		}
		c.eps[epID{v.season, v.episode}] = true
	}
	left := func(c *validCand) int {
		n := 0
		for id := range c.eps {
			if missing[id] > 0 {
				n++
			}
		}
		return n
	}
	var mine map[int64]bool
	for tier := 0; tier < 6; tier++ {
		tierFound, start := false, tested
		for tested < validatePerTitle && tested-start < validatePerTier {
			var cs []*validCand
			for _, c := range byHash {
				if c.tier == tier && left(c) > 0 {
					cs = append(cs, c)
				}
			}
			if len(cs) == 0 {
				break
			}
			// Un pack couvre toute une saison en un seul test : il passe d'abord.
			sort.Slice(cs, func(i, j int) bool {
				a, b := cs[i], cs[j]
				if x, y := left(a), left(b); x != y {
					return x > y
				}
				if a.seen != b.seen {
					return a.seen
				}
				if a.bucket != b.bucket {
					return a.bucket < b.bucket
				}
				if a.remux != b.remux {
					return a.remux
				}
				if a.seeders != b.seeders {
					return a.seeders > b.seeders
				}
				return a.hash < b.hash
			})
			if n := min(validateBatch, validatePerTitle-tested); len(cs) > n {
				cs = cs[:n]
			}
			if err = s.take(len(cs)); err != nil {
				return
			}
			if mine == nil { // magnets déjà sur le compte : jamais supprimés
				if mine, err = s.existing(ctx); err != nil {
					return
				}
			}
			var hashes []string
			for _, c := range cs {
				hashes = append(hashes, c.hash)
				delete(byHash, c.hash)
			}
			tested += len(cs)
			var ready map[string]bool
			if ready, err = s.check(ctx, hashes, mine); err != nil {
				return
			}
			for _, c := range cs {
				if !ready[c.hash] {
					continue
				}
				found++
				tierFound = true
				for id := range c.eps {
					missing[id]--
				}
			}
			select {
			case <-ctx.Done():
				return tested, found, ctx.Err()
			case <-time.After(s.pause):
			}
		}
		if tierFound && !series { // film trouvé à ce rang : pas de repli sur un rang inférieur
			return
		}
	}
	return
}

// take admet n tests sous les plafonds.
func (s *validStore) take(n int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	s.times = since(s.times, now.Add(-24*time.Hour))
	if len(since(s.times, now.Add(-time.Hour)))+n > s.perHour {
		return fmt.Errorf("plafond de %d tests par heure", s.perHour)
	}
	if len(s.times)+n > s.perDay {
		return fmt.Errorf("plafond de %d tests par jour", s.perDay)
	}
	for i := 0; i < n; i++ {
		s.times = append(s.times, now)
	}
	return nil
}

func (s *validStore) api(ctx context.Context, p string, form url.Values, out any) error {
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, allDebridAPI+p+"?agent=sffs", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Authorization", "Bearer "+allDebridKey())
	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("alldebrid : %w", redactErr(err))
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	var d struct {
		Status string          `json:"status"`
		Data   json.RawMessage `json:"data"`
		Error  struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &d) != nil {
		return fmt.Errorf("alldebrid : statut %d, réponse illisible", resp.StatusCode)
	}
	if d.Status != "success" {
		return fmt.Errorf("alldebrid : %s", d.Error.Code)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(d.Data, out)
}

func (s *validStore) existing(ctx context.Context) (map[int64]bool, error) {
	var d struct {
		Magnets []struct {
			ID int64 `json:"id"`
		} `json:"magnets"`
	}
	if err := s.api(ctx, "/v4.1/magnet/status", url.Values{}, &d); err != nil {
		return nil, err
	}
	if d.Magnets == nil {
		return nil, errors.New("alldebrid : liste des magnets illisible")
	}
	ids := map[int64]bool{}
	for _, m := range d.Magnets {
		ids[m.ID] = true
	}
	s.mu.Lock()
	for _, id := range s.trash { // restes d'un test précédent : à nous
		delete(ids, id)
	}
	s.mu.Unlock()
	return ids, nil
}

// check demande à AllDebrid lesquels de ces torrents sont prêts et retient leurs fichiers.
func (s *validStore) check(ctx context.Context, hashes []string, mine map[int64]bool) (map[string]bool, error) {
	form := url.Values{}
	for _, h := range hashes {
		form.Add("magnets[]", h)
	}
	var up struct {
		Magnets []struct {
			Hash  string `json:"hash"`
			ID    int64  `json:"id"`
			Ready bool   `json:"ready"`
		} `json:"magnets"`
	}
	if err := s.api(ctx, "/v4/magnet/upload", form, &up); err != nil {
		return nil, err
	}
	byID := map[int64]string{}
	ask := url.Values{}
	s.mu.Lock()
	for _, m := range up.Magnets {
		if m.ID == 0 {
			continue
		}
		if !mine[m.ID] {
			s.trash = append(s.trash, m.ID)
		}
		if m.Ready {
			byID[m.ID] = strings.ToLower(m.Hash)
			ask.Add("id[]", strconv.FormatInt(m.ID, 10))
		}
	}
	s.mu.Unlock()
	s.save() // retenus avant tout : supprimés au passage suivant si sffs s'arrête ici
	// Les magnets de test sont supprimés même si la lecture a été interrompue.
	defer s.cleanup()

	ready := map[string]bool{}
	files := map[string][]validFile{}
	if len(byID) > 0 {
		var fd struct {
			Magnets []struct {
				ID    json.Number `json:"id"`
				Files []adNode    `json:"files"`
			} `json:"magnets"`
		}
		if err := s.api(ctx, "/v4/magnet/files", ask, &fd); err != nil {
			return nil, err
		}
		for _, m := range fd.Magnets {
			id, _ := m.ID.Int64()
			if h := byID[id]; h != "" {
				files[h] = videoFiles(m.Files, nil)
			}
		}
	}
	now := time.Now()
	s.mu.Lock()
	for _, h := range hashes {
		s.m[h] = validEntry{At: now, Files: files[h]}
		ready[h] = len(files[h]) > 0
	}
	s.mu.Unlock()
	return ready, nil
}

// adNode : fichier (n, s, l) ou dossier (n, e) d'un magnet.
type adNode struct {
	N string   `json:"n"`
	S int64    `json:"s"`
	L string   `json:"l"`
	E []adNode `json:"e"`
}

func videoFiles(ns []adNode, out []validFile) []validFile {
	for _, n := range ns {
		if len(n.E) > 0 {
			out = videoFiles(n.E, out)
			continue
		}
		if n.L != "" && n.S >= 50<<20 && videoExt[strings.ToLower(path.Ext(n.N))] {
			out = append(out, validFile{Name: n.N, Size: n.S, Link: n.L})
		}
	}
	return out
}

func (s *validStore) cleanup() {
	s.mu.Lock()
	ids := append([]int64(nil), s.trash...)
	s.mu.Unlock()
	for _, id := range ids {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		err := s.api(ctx, "/v4/magnet/delete", url.Values{"id": {strconv.FormatInt(id, 10)}}, nil)
		cancel()
		if err != nil && !strings.Contains(err.Error(), "MAGNET_INVALID_ID") {
			log.Printf("validation : magnet de test non supprimé, nouvel essai au prochain passage : %v", err)
			break
		}
		s.mu.Lock()
		for i, t := range s.trash {
			if t == id {
				s.trash = append(s.trash[:i], s.trash[i+1:]...)
				break
			}
		}
		s.mu.Unlock()
	}
	s.save()
}
