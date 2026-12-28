package main

// Usenet à la demande, sur le modèle de la veille d'Ether : sffs tient une base « tampon » de
// références de releases (nom, taille, langues, TMDB), sans jamais récupérer de NZB pour la
// remplir. Les versions Usenet sont mêlées aux torrents de StreamFusion et passent par la même
// sélection (langue, quota par qualité). Le NZB n'est récupéré qu'à la lecture (armement) : il est
// confié à InfiniDysk (API SABnzbd, catégorie dédiée que Radarr et Sonarr ignorent), qui présente
// aussitôt le fichier et le lit à la demande sur Usenet ; sffs le lit par le WebDAV d'InfiniDysk.
//
//   - Veille : chaque indexeur est lu toutes les poll_minutes (catégories films et séries), page
//     après page jusqu'à une release déjà connue ; quelques pages anciennes par jour complètent la
//     base (backfill_pages).
//   - Recherche par titre : seulement sur événement (titre débloqué, recherche dans Silo), au plus
//     une fois par jour et par titre.
//   - Budgets quotidiens par indexeur (requêtes, NZB) et plafond de NZB sur 10 minutes : rien ne
//     part en masse. Une release dont le NZB ou l'import échoue est retenue comme morte.
//   - Taille : celle de l'indexeur (release entière) sert d'estimation, corrigée à l'armement par
//     la taille réelle du fichier (comme les épisodes de packs) ; elle est ensuite retenue.
//
// Réglages et secrets (clés des indexeurs, InfiniDysk) : SFFS_USENET_CONFIG (fichier 0600). La
// base (liens des NZB compris, qui portent un jeton) : SFFS_USENET_STATE (0600). Rien de secret
// n'est écrit dans le journal.

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"sffs/internal/usenetfs"
)

const usenetPrefix = "usenet:"

func isUsenet(v *version) bool { return strings.HasPrefix(v.infoHash, usenetPrefix) }

type usenetIndexer struct {
	Name          string `json:"name"`
	Kind          string `json:"kind,omitempty"` // vide : Newznab ; rss : flux de NZB (usenet_rss.go)
	URL           string `json:"url"`            // point d'API Newznab (…/api)
	APIKey        string `json:"apikey"`
	MovieCats     string `json:"movie_cats"`
	TVCats        string `json:"tv_cats"`
	Page          int    `json:"page"`           // résultats par page (limite de l'indexeur)
	DailyRequests int    `json:"daily_requests"` // requêtes d'API par jour
	DailyGrabs    int    `json:"daily_grabs"`    // NZB récupérés par jour
	BackfillPages int    `json:"backfill_pages"` // pages anciennes lues par jour et par type
	MovieID       string `json:"movie_id"`       // paramètre de recherche d'un film : tmdbid ou imdbid
	TVID          string `json:"tv_id"`          // d'une série : tmdbid ou imdbid
	// Coupé : plus aucune requête vers lui, et seules ses releases déjà lues restent présentées.
	// Ses références sont gardées : le remettre suffit à les retrouver.
	Disabled bool `json:"disabled,omitempty"`
}

type infiniDyskConfig struct {
	URL         string `json:"url"`
	SABKey      string `json:"sab_key"`
	DavUser     string `json:"dav_user"`
	DavPassword string `json:"dav_password"`
	Category    string `json:"category"`
	MountDir    string `json:"mount_dir"`
}

type usenetConfig struct {
	Indexers   []usenetIndexer  `json:"indexers"`
	InfiniDysk infiniDyskConfig `json:"infinidysk"`
	// Lecture directe (usenetfs) : serveurs NNTP. Sans serveur, les NZB vont à InfiniDysk.
	Providers    []usenetfs.Provider `json:"providers"`
	Passwords    []string            `json:"passwords"`      // mots de passe d'archives essayés en plus
	CacheMB      int                 `json:"cache_mb"`       // articles décodés en mémoire
	ReadAhead    int                 `json:"read_ahead"`     // articles lus d'avance
	ExtractDir   string              `json:"extract_dir"`    // archives compressées (vide : dataDir/extract)
	ExtractMaxGB int                 `json:"extract_max_gb"` // place des extractions

	PollMinutes    int  `json:"poll_minutes"`
	SearchDaily    int  `json:"search_daily"`    // recherches texte (Silo) par jour
	GrabsPer10Min  int  `json:"grabs_per_10min"` // NZB récupérés sur 10 minutes, tous indexeurs
	ShowTitles     bool `json:"show_usenet_titles"`
	MaxRefs        int  `json:"max_refs"`
	RetentionDays  int  `json:"retention_days"`
	ImportTimeoutS int  `json:"import_timeout_s"`
}

// usenetRef : une release connue par l'indexeur, sans son NZB.
type usenetRef struct {
	Indexer string    `json:"i"`
	GUID    string    `json:"g"`
	Name    string    `json:"n"`
	Link    string    `json:"l"` // lien du NZB (porte un jeton : jamais journalisé)
	Size    int64     `json:"s"`
	Pub     time.Time `json:"p"`
	Series  bool      `json:"tv,omitempty"`
	TMDB    int64     `json:"t"`
	IMDB    string    `json:"im,omitempty"`
	Title   string    `json:"ti,omitempty"` // titre de l'œuvre (nom de dossier d'un titre inconnu)
	Year    int       `json:"y,omitempty"`
	Langs   string    `json:"lg,omitempty"` // langues annoncées (texte libre de l'indexeur)
	Season  int       `json:"se,omitempty"`
	Episode int       `json:"ep,omitempty"` // 0 pour un pack de saison
}

func (r *usenetRef) key() string {
	h := sha1.Sum([]byte(r.Indexer + "|" + r.GUID))
	return hex.EncodeToString(h[:6])
}

// usenetJob : release confiée à InfiniDysk (fichiers présentés, taille réelle).
type usenetJob struct {
	Native bool             `json:"native,omitempty"` // lue directement (NZB dans nzbDir)
	How    string           `json:"how,omitempty"`    // lecture directe : direct, rar, 7z… (+ mot de passe)
	NZO    string           `json:"nzo"`
	Dir    string           `json:"dir"`   // dossier de la tâche sous content/<catégorie>/
	Files  map[string]int64 `json:"files"` // fichier vidéo -> taille
	At     time.Time        `json:"at"`
}

type usenetDead struct {
	At     time.Time `json:"at"`
	Reason string    `json:"reason"`
}

type usenetState struct {
	Refs     []*usenetRef          `json:"refs"`
	Jobs     map[string]*usenetJob `json:"jobs"`
	Dead     map[string]usenetDead `json:"dead"`
	Budget   map[string]int        `json:"budget"`            // "AAAA-MM-JJ|indexeur|type" -> nombre
	Cursor   map[string]int        `json:"cursor"`            // "indexeur|movie" -> décalage du rattrapage
	Searched map[string]time.Time  `json:"searched"`          // titre ou texte -> dernière recherche
	Head     map[string]time.Time  `json:"head"`              // "indexeur|films" -> date de la plus récente release vue
	Matched  map[string]feedMatch  `json:"matched,omitempty"` // titres reconnus dans les flux RSS
}

type usenetSvc struct {
	cfg   usenetConfig
	sffs  config
	path  string
	http  *http.Client
	mu    sync.Mutex
	st    usenetState
	refs  map[string]*usenetRef // clé -> référence
	byKey map[gateKey][]*usenetRef
	dirty bool
	grabs []time.Time // NZB récupérés (fenêtre de 10 minutes)
	busy  map[string]chan struct{}
	want  chan gateKey

	engine  *usenetfs.Engine // lecture directe (sans serveur actif : InfiniDysk)
	nzbDir  string           // NZB des releases lues directement
	cfgPath string           // usenet.json (serveurs modifiés depuis l'interface)
	cfgMu   sync.Mutex       // écriture de usenet.json
	ixMu    sync.RWMutex     // cfg.Indexers : liste remplacée d'un bloc, jamais modifiée sur place
	tmdb    tmdbFinder       // tests ; vide : TMDB
	pollNow chan struct{}    // veille demandée tout de suite (indexeur ajouté ou réactivé)
	texts   chan string

	// Suivi pour l'interface web (view).
	events   []usenetEvent         // dernières récupérations de NZB
	polls    map[string]usenetPoll // "indexeur|films" -> dernier passage de la veille
	searches []usenetEvent         // dernières recherches (titre, texte)
}

type usenetEvent struct {
	At      time.Time `json:"at"`
	What    string    `json:"what"`
	Indexer string    `json:"indexer,omitempty"`
	Result  string    `json:"result"`
	OK      bool      `json:"ok"`
	Ms      int64     `json:"ms,omitempty"`
}

type usenetPoll struct {
	At      time.Time `json:"at"`
	Fresh   int       `json:"fresh"`
	Unknown int       `json:"unknown,omitempty"` // flux RSS : titres non reconnus
	Error   string    `json:"error,omitempty"`
}

func (s *usenetSvc) note(list *[]usenetEvent, e usenetEvent) {
	s.mu.Lock()
	*list = append(*list, e)
	if len(*list) > 30 {
		*list = (*list)[len(*list)-30:]
	}
	s.mu.Unlock()
}

// usenet : nil tant que SFFS_USENET n'est pas activé (toutes les méthodes l'acceptent).
var usenet *usenetSvc

// usenetTouched : titres dont les références Usenet ont changé, rechargés par la surveillance.
var usenetTouched = make(chan gateKey, 4096)

func configureUsenet(cfg config, dataDir string) {
	if os.Getenv("SFFS_USENET") != "1" {
		return
	}
	cpath := envOr("SFFS_USENET_CONFIG", filepath.Join(dataDir, "usenet.json"))
	b, err := os.ReadFile(cpath)
	if err != nil {
		log.Printf("usenet : réglages %s illisibles, Usenet désactivé", cpath)
		return
	}
	var uc usenetConfig
	if err := json.Unmarshal(b, &uc); err != nil {
		log.Printf("usenet : réglages %s invalides (%v), Usenet désactivé", cpath, err)
		return
	}
	defaults(&uc)
	s := &usenetSvc{cfg: uc, sffs: cfg, path: envOr("SFFS_USENET_STATE", filepath.Join(dataDir, "usenet-state.json")),
		http:  &http.Client{Timeout: 90 * time.Second},
		busy:  map[string]chan struct{}{},
		polls: map[string]usenetPoll{},
		want:  make(chan gateKey, 256),
		texts: make(chan string, 32),

		pollNow: make(chan struct{}, 1),
	}
	// Moteur de lecture directe toujours prêt : des serveurs ajoutés depuis l'interface servent
	// sans redémarrage. Sans serveur actif, les NZB vont à InfiniDysk.
	ext := uc.ExtractDir
	if ext == "" {
		ext = filepath.Join(dataDir, "extract")
	}
	s.cfgPath = cpath
	s.nzbDir = filepath.Join(dataDir, "nzb")
	os.MkdirAll(s.nzbDir, 0o700)
	s.engine = usenetfs.New(usenetfs.Config{Providers: uc.Providers, Passwords: uc.Passwords, CacheMB: uc.CacheMB,
		ReadAhead: uc.ReadAhead, ExtractDir: ext, ExtractMaxGB: uc.ExtractMaxGB,
		UsageFile: filepath.Join(dataDir, "usenet-usage.json")})
	if s.native() {
		log.Printf("usenet : lecture directe par %s", strings.Join(providerRoles(uc.Providers), ", "))
		go s.checkProviders()
	}
	s.load()
	usenet = s
	names := make([]string, 0, len(uc.Indexers))
	for _, ix := range uc.Indexers {
		name := ix.Name
		if ix.Disabled {
			name += " (coupé)"
		}
		names = append(names, name)
	}
	log.Printf("usenet : %d références, %d releases déjà lues, indexeurs %s", len(s.refs), len(s.st.Jobs), strings.Join(names, ", "))
	go s.pollLoop()
	go s.searchLoop()
}

func defaults(c *usenetConfig) {
	if c.PollMinutes <= 0 {
		c.PollMinutes = 15
	}
	if c.SearchDaily <= 0 {
		c.SearchDaily = 60
	}
	if c.GrabsPer10Min <= 0 {
		c.GrabsPer10Min = 6
	}
	if c.MaxRefs <= 0 {
		c.MaxRefs = 250000
	}
	if c.RetentionDays <= 0 {
		c.RetentionDays = 365
	}
	if c.ImportTimeoutS <= 0 {
		c.ImportTimeoutS = 150
	}
	if c.InfiniDysk.Category == "" {
		c.InfiniDysk.Category = "sffs"
	}
	for i := range c.Indexers {
		ix := &c.Indexers[i]
		if ix.Page <= 0 {
			ix.Page = 100
		}
		if ix.DailyRequests <= 0 {
			ix.DailyRequests = 300
		}
		if ix.DailyGrabs <= 0 {
			ix.DailyGrabs = 60
		}
		if ix.BackfillPages < 0 {
			ix.BackfillPages = 0
		}
		if ix.MovieID == "" {
			ix.MovieID = "tmdbid"
		}
		if ix.TVID == "" {
			ix.TVID = "tmdbid"
		}
	}
}

// ---------------------------------------------------------------- base

func (s *usenetSvc) load() {
	s.st = usenetState{}
	if b, err := os.ReadFile(s.path); err == nil {
		if err := json.Unmarshal(b, &s.st); err != nil {
			log.Printf("usenet : %s illisible, base vide", s.path)
			s.st = usenetState{}
		}
	}
	if s.st.Jobs == nil {
		s.st.Jobs = map[string]*usenetJob{}
	}
	if s.st.Dead == nil {
		s.st.Dead = map[string]usenetDead{}
	}
	if s.st.Budget == nil {
		s.st.Budget = map[string]int{}
	}
	if s.st.Cursor == nil {
		s.st.Cursor = map[string]int{}
	}
	if s.st.Searched == nil {
		s.st.Searched = map[string]time.Time{}
	}
	if s.st.Head == nil {
		s.st.Head = map[string]time.Time{}
	}
	s.refs = map[string]*usenetRef{}
	s.byKey = map[gateKey][]*usenetRef{}
	dropped := 0
	for _, r := range s.st.Refs {
		if !r.Series && looksLikeEpisode(r.Name) {
			dropped++
			continue
		}
		s.indexLocked(r)
	}
	s.st.Refs = nil
	if dropped > 0 {
		s.dirty = true
		log.Printf("usenet : %d épisodes rangés comme films retirés", dropped)
	}
}

var reEpisodeName = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])s\d{1,2}[ ._-]?e\d{1,3}(?:[^0-9]|$)|(?:^|[._ -])s\d{1,2}(?:[._ -]|$)`)

// looksLikeEpisode : nom de release d'épisode (S01E02) ou de saison (S01).
// La forme 1x02 n'est pas retenue : « 5.1x264 » la contient.
func looksLikeEpisode(name string) bool { return reEpisodeName.MatchString(name) }

func (s *usenetSvc) indexLocked(r *usenetRef) bool {
	k := r.key()
	if _, ok := s.refs[k]; ok {
		return false
	}
	s.refs[k] = r
	gk := gateKey{series: r.Series, tmdb: r.TMDB}
	s.byKey[gk] = append(s.byKey[gk], r)
	return true
}

// save écrit la base si elle a changé (purge des références anciennes au passage).
func (s *usenetSvc) save() {
	s.mu.Lock()
	if !s.dirty {
		s.mu.Unlock()
		return
	}
	s.pruneLocked()
	st := s.st
	st.Refs = make([]*usenetRef, 0, len(s.refs))
	for _, r := range s.refs {
		st.Refs = append(st.Refs, r)
	}
	b, err := json.Marshal(st)
	s.dirty = false
	s.mu.Unlock()
	if err != nil {
		return
	}
	tmp := s.path + ".tmp"
	if os.WriteFile(tmp, b, 0o600) == nil {
		_ = os.Rename(tmp, s.path)
	}
}

func (s *usenetSvc) pruneLocked() {
	today := time.Now().UTC().Format("2006-01-02")
	for k := range s.st.Budget {
		if !strings.HasPrefix(k, today) {
			delete(s.st.Budget, k)
		}
	}
	for k, t := range s.st.Searched {
		if time.Since(t) > 7*24*time.Hour {
			delete(s.st.Searched, k)
		}
	}
	for k, m := range s.st.Matched {
		if !m.fresh() {
			delete(s.st.Matched, k)
		}
	}
	limit := time.Now().AddDate(0, 0, -s.cfg.RetentionDays)
	over := len(s.refs) - s.cfg.MaxRefs
	if over <= 0 {
		over = 0
	}
	var old []*usenetRef
	for _, r := range s.refs {
		if r.Pub.Before(limit) {
			old = append(old, r)
		}
	}
	if over > len(old) {
		all := make([]*usenetRef, 0, len(s.refs))
		for _, r := range s.refs {
			all = append(all, r)
		}
		sort.Slice(all, func(i, j int) bool { return all[i].Pub.Before(all[j].Pub) })
		old = all[:over]
	}
	if len(old) == 0 {
		return
	}
	drop := map[string]bool{}
	for _, r := range old {
		k := r.key()
		if _, used := s.st.Jobs[k]; used {
			continue // déjà lue : gardée
		}
		drop[k] = true
		delete(s.refs, k)
	}
	for gk, rs := range s.byKey {
		kept := rs[:0]
		for _, r := range rs {
			if !drop[r.key()] {
				kept = append(kept, r)
			}
		}
		if len(kept) == 0 {
			delete(s.byKey, gk)
		} else {
			s.byKey[gk] = kept
		}
	}
}

// indexers : liste courante, à ne pas modifier (ixMu ne protège que ce champ : appel possible avec
// ou sans s.mu).
func (s *usenetSvc) indexers() []usenetIndexer {
	s.ixMu.RLock()
	defer s.ixMu.RUnlock()
	return s.cfg.Indexers
}

func (s *usenetSvc) activeIndexers() []usenetIndexer {
	var out []usenetIndexer
	for _, ix := range s.indexers() {
		if !ix.Disabled {
			out = append(out, ix)
		}
	}
	return out
}

// usableLocked retire les releases d'un indexeur coupé ou supprimé dont le NZB n'est pas déjà là.
func (s *usenetSvc) usableLocked(rs []*usenetRef) []*usenetRef {
	on := map[string]bool{}
	for _, ix := range s.activeIndexers() {
		on[ix.Name] = true
	}
	native := s.nativeLocked()
	var out []*usenetRef
	for _, r := range rs {
		if job := s.st.Jobs[r.key()]; on[r.Indexer] || job != nil && job.Native == native {
			out = append(out, r)
		}
	}
	return out
}

// roomForQueue : chaque indexeur a encore plus de la moitié de ses requêtes du jour. La file
// des demandes (requests.go) ne cherche qu'à cette condition, pour laisser la veille et les
// recherches interactives passer.
func (s *usenetSvc) roomForQueue() bool {
	if s == nil {
		return false
	}
	day := time.Now().UTC().Format("2006-01-02") + "|"
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, ix := range s.activeIndexers() {
		if ix.rss() {
			continue // jamais cherché
		}
		if s.st.Budget[day+ix.Name+"|req"]*2 >= ix.DailyRequests {
			return false
		}
	}
	return true
}

// spend admet n unités d'un budget quotidien ; false s'il est épuisé.
func (s *usenetSvc) spend(ix, kind string, limit int) bool {
	k := time.Now().UTC().Format("2006-01-02") + "|" + ix + "|" + kind
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.st.Budget[k] >= limit {
		return false
	}
	s.st.Budget[k]++
	s.dirty = true
	return true
}

// ---------------------------------------------------------------- catalogue

// movieRefs : références des films (ids vide = tous), par TMDB.
func (s *usenetSvc) movieRefs(ids []int64) map[int64][]*usenetRef {
	return s.refsOf(false, ids)
}

func (s *usenetSvc) showRefs(ids []int64) map[int64][]*usenetRef {
	return s.refsOf(true, ids)
}

// sortedRefs copie rs dans un ordre fixe : à égalité, la même release est choisie d'un démarrage à
// l'autre. Sinon des milliers de titres changeraient de fichier, et Silo les rescannerait.
func sortedRefs(rs []*usenetRef) []*usenetRef {
	out := append([]*usenetRef(nil), rs...)
	sort.Slice(out, func(i, j int) bool { return out[i].Indexer+"\x00"+out[i].GUID < out[j].Indexer+"\x00"+out[j].GUID })
	return out
}

func (s *usenetSvc) refsOf(series bool, ids []int64) map[int64][]*usenetRef {
	out := map[int64][]*usenetRef{}
	if s == nil {
		return out
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(ids) > 0 {
		for _, id := range ids {
			if rs := s.usableLocked(s.byKey[gateKey{series: series, tmdb: id}]); len(rs) > 0 {
				out[id] = sortedRefs(rs)
			}
		}
		return out
	}
	for k, rs := range s.byKey {
		if k.series != series {
			continue
		}
		if rs = s.usableLocked(rs); len(rs) > 0 {
			out[k.tmdb] = sortedRefs(rs)
		}
	}
	return out
}

func (s *usenetSvc) isDead(key string) bool {
	if s == nil {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, dead := s.st.Dead[key]
	return dead
}

// knownSize : taille réelle du fichier, apprise à une lecture précédente.
func (s *usenetSvc) knownSize(key string, season, episode int) (int64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.st.Jobs[key]
	if j == nil {
		return 0, false
	}
	if f, ok := pickJobFile(j.Files, season, episode); ok {
		return j.Files[f], true
	}
	return 0, false
}

var langCodesOrder = []string{"fr", "en", "es", "de", "it"}

func langCodes(text string) []string {
	var out []string
	for _, l := range langCodesOrder {
		if langPatterns[l].MatchString(text) {
			out = append(out, l)
		}
	}
	return out
}

// usenetVersion construit la version d'une release (nil si écartée comme un torrent).
func usenetVersion(cfg config, r *usenetRef, season, episode int, size int64) *version {
	if r.Size <= 0 || unplayable(r.Name, "") || excludedByChoice(cfg, r.Name, "") {
		return nil
	}
	key := r.key()
	if usenet.isDead(key) {
		return nil
	}
	name := r.Name
	ext := strings.ToLower(pathExt(name))
	base := name
	if videoExt[ext] {
		base = strings.TrimSuffix(name, pathExt(name))
	} else {
		ext = ".mkv" // « .264-GROUPE » n'est pas une extension
	}
	exact := false
	if n, ok := usenet.knownSize(key, season, episode); ok {
		size, exact = n, true
	}
	pi, _ := alkoProbe(alkoRow{filename: name}, ext)
	pi.InfoHash, pi.Indexer = usenetPrefix+key, r.Indexer+" (Usenet)"
	if codes := langCodes(r.Name + " " + r.Langs); len(codes) > 0 {
		pi.Languages = codes
	}
	probe, _ := json.Marshal(pi)
	mediaType := "movie"
	id := "nzb-" + key
	if r.Series {
		mediaType = "series"
		id = fmt.Sprintf("nzb-%s-s%02de%02d", key, season, episode)
	}
	v := &version{
		id:        id,
		size:      uint64(size),
		mtime:     r.Pub,
		infoHash:  usenetPrefix + key,
		probeJSON: probe,
		imdb:      r.IMDB,
		mediaType: mediaType,
		season:    season,
		episode:   episode,
		sizeExact: exact,
		bucket:    bucketOf(pi.Resolution, name),
		langScore: langScore(cfg.langs, name, []string{r.Langs}),
		available: true, // lisible sans téléchargement préalable (InfiniDysk lit à la demande)
		year:      r.Year,
		remux:     isRemux(name, ""),
		releaseKey: strings.ToLower(strings.Join(strings.Fields(strings.Map(func(c rune) rune {
			if c == '.' || c == '_' || c == '-' {
				return ' '
			}
			return c
		}, base)), " ")) + fmt.Sprintf("|%d", size/(100<<20)),
	}
	v.name = versionFileName(base+ext, "nzb"+key)
	return v
}

// estimatedFileSize : la release entière moins la parité (PAR2, ~5 %).
func estimatedFileSize(total int64) int64 { return total * 95 / 100 }

// ---------------------------------------------------------------- indexeurs

type nzbAttr struct {
	Name  string `xml:"name,attr"`
	Value string `xml:"value,attr"`
}

type nzbItem struct {
	Title       string `xml:"title"`
	GUID        string `xml:"guid"`
	Link        string `xml:"link"`
	PubDate     string `xml:"pubDate"`
	Description string `xml:"description"`
	Category    string `xml:"category"`
	Enclosure   struct {
		URL    string `xml:"url,attr"`
		Length int64  `xml:"length,attr"`
		Type   string `xml:"type,attr"`
	} `xml:"enclosure"`
	Attrs []nzbAttr `xml:"attr"`

	workTitle string // flux « Titre (Année) — release » (usenet_rss.go)
	workYear  int
}

type nzbFeed struct {
	XMLName xml.Name
	Code    string    `xml:"code,attr"`
	Desc    string    `xml:"description,attr"`
	Items   []nzbItem `xml:"channel>item"`
}

var errBudget = errors.New("budget quotidien de l'indexeur atteint")

// errCut : traité comme un budget épuisé (passage suivant, sans bruit dans le journal).
var errCut = fmt.Errorf("indexeur coupé (%w)", errBudget)

// query interroge un indexeur actif, avec ses réglages du moment : une veille en cours s'arrête dès
// qu'il est coupé ou supprimé.
func (s *usenetSvc) query(ctx context.Context, ix usenetIndexer, params url.Values) ([]nzbItem, error) {
	cur, ok := s.indexer(ix.Name)
	if !ok {
		return nil, errCut
	}
	return s.ask(ctx, cur, params)
}

// ask envoie une requête (comptée dans le budget de l'indexeur).
func (s *usenetSvc) ask(ctx context.Context, ix usenetIndexer, params url.Values) ([]nzbItem, error) {
	if !s.spend(ix.Name, "req", ix.DailyRequests) {
		return nil, errBudget
	}
	params.Set("apikey", ix.APIKey)
	params.Set("extended", "1")
	if params.Get("limit") == "" {
		params.Set("limit", strconv.Itoa(ix.Page))
	}
	sep := "?"
	if strings.Contains(ix.URL, "?") {
		sep = "&"
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, ix.URL+sep+params.Encode(), nil)
	req.Header.Set("User-Agent", "sffs")
	resp, err := s.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s : %w", ix.Name, redactErr(err))
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, fmt.Errorf("%s : %w", ix.Name, redactErr(err))
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s : statut %d", ix.Name, resp.StatusCode)
	}
	var f nzbFeed
	if err := xml.Unmarshal(body, &f); err != nil {
		return nil, fmt.Errorf("%s : réponse illisible", ix.Name)
	}
	if f.XMLName.Local == "error" {
		return nil, fmt.Errorf("%s : erreur %s %s", ix.Name, f.Code, f.Desc)
	}
	return f.Items, nil
}

var (
	reTitleYear = regexp.MustCompile(`^(.+?) \(((?:19|20)\d{2})\)`)
	reNameYear  = regexp.MustCompile(`^(.+?)[ ._(\[-]+((?:19|20)\d{2})(?:[ ._)\]-]|$)`)
	reDigits    = regexp.MustCompile(`\d+`)
)

func attrInt(s string) int {
	n, _ := strconv.Atoi(reDigits.FindString(s))
	return n
}

// refOf traduit un résultat de l'indexeur ; nil s'il est inutilisable (pas de TMDB, protégé par
// mot de passe, illisible, aucune langue préférée quand elles sont exigées).
// reSeasonPack : « S03 » seul dans un nom de release (pack de saison).
var reSeasonPack = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])s(\d{1,2})(?:[^0-9e]|$)`)

func (s *usenetSvc) refOf(ix usenetIndexer, it nzbItem, series bool) *usenetRef {
	a := map[string]string{}
	for _, at := range it.Attrs {
		if _, ok := a[at.Name]; !ok {
			a[at.Name] = at.Value
		}
	}
	if a["password"] == "1" || a["password"] == "2" {
		return nil
	}
	tmdb, _ := strconv.ParseInt(firstNonEmpty(a["tmdbid"], a["tmdb"]), 10, 64)
	if tmdb <= 0 {
		return nil
	}
	name := strings.TrimSpace(it.Title)
	link := firstNonEmpty(it.Enclosure.URL, it.Link)
	if name == "" || link == "" {
		return nil
	}
	size := it.Enclosure.Length
	if n, err := strconv.ParseInt(a["size"], 10, 64); err == nil && n > 0 {
		size = n
	}
	pub, _ := time.Parse(time.RFC1123Z, strings.TrimSpace(firstNonEmpty(it.PubDate, a["usenetdate"])))
	if pub.IsZero() {
		pub = time.Now()
	}
	cat := attrInt(firstNonEmpty(a["category"], it.Category))
	if cat >= 5000 && cat < 6000 {
		series = true
	} else if cat >= 2000 && cat < 3000 {
		series = false
	}
	r := &usenetRef{Indexer: ix.Name, GUID: firstNonEmpty(it.GUID, link), Name: name, Link: link, Size: size,
		Pub: pub, Series: series, TMDB: tmdb, Langs: a["language"]}
	if im := firstNonEmpty(a["imdbid"], a["imdb"]); im != "" {
		if !strings.HasPrefix(im, "tt") {
			im = "tt" + im
		}
		r.IMDB = im
	}
	// Titre et année : description « Titre (Année) · … » (Elysium), attributs, ou nom de release.
	desc := strings.TrimSpace(it.Description)
	if m := reTitleYear.FindStringSubmatch(desc); m != nil {
		r.Title, r.Year = m[1], attrInt(m[2])
		if i := strings.LastIndex(desc, " · "); i >= 0 && r.Langs == "" {
			r.Langs = desc[i+len(" · "):]
		}
	} else if t := firstNonEmpty(a["imdbtitle"], a["tvtitle"]); t != "" {
		r.Title, r.Year = t, attrInt(a["imdbyear"])
	} else if m := reNameYear.FindStringSubmatch(name); m != nil {
		r.Title, r.Year = strings.TrimSpace(strings.NewReplacer(".", " ", "_", " ").Replace(m[1])), attrInt(m[2])
	}
	if !series && looksLikeEpisode(name) {
		// Épisode ou saison publié en catégorie film : l'identifiant TMDB est
		// souvent celui d'un film homonyme, le flux séries l'apporte correctement.
		return nil
	}
	if series {
		r.Season, r.Episode = attrInt(a["season"]), attrInt(a["episode"])
		if ps, pe, ok := parseEpisode(name); ok && (r.Season == 0 || r.Episode == 0) {
			r.Season, r.Episode = ps, pe
		}
		if r.Season == 0 {
			if m := reSeasonPack.FindStringSubmatch(name); m != nil {
				r.Season = attrInt(m[1]) // pack de saison
			}
		}
		if r.Season == 0 {
			return nil // intégrale ou numérotation inconnue
		}
	}
	cfg := gate.configFor(s.sffs, gateKey{series: r.Series, tmdb: r.TMDB}, true) // titre demandé : sans filtre
	if unplayable(name, "") || excludedByChoice(cfg, name, "") {
		return nil
	}
	if cfg.requireHD && !cfg.allVersions && langScore(s.sffs.langs, name, []string{r.Langs}) == len(s.sffs.langs) {
		return nil // aucune langue préférée : jamais retenue par la sélection
	}
	return r
}

func firstNonEmpty(vs ...string) string {
	for _, v := range vs {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// add range les résultats ; renvoie le nombre de nouvelles références et les titres touchés.
func (s *usenetSvc) add(ix usenetIndexer, items []nzbItem, series bool) (fresh int, touched map[gateKey]bool) {
	touched = map[gateKey]bool{}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, it := range items {
		r := s.refOf(ix, it, series)
		if r == nil {
			continue
		}
		if s.sameReleaseLocked(r) {
			continue
		}
		if s.indexLocked(r) {
			fresh++
			touched[gateKey{series: r.Series, tmdb: r.TMDB}] = true
			s.dirty = true
		}
	}
	return fresh, touched
}

func notify(touched map[gateKey]bool) {
	for k := range touched {
		select {
		case usenetTouched <- k:
		default: // file pleine : le rechargement complet suivant les prendra
		}
	}
}

// ---------------------------------------------------------------- veille

func (s *usenetSvc) pollLoop() {
	time.Sleep(time.Minute) // laisser le premier chargement se terminer
	tick := time.NewTicker(time.Duration(s.cfg.PollMinutes) * time.Minute)
	defer tick.Stop()
	for {
		for _, ix := range s.activeIndexers() {
			if ix.rss() {
				s.pollFeed(ix)
				continue
			}
			for _, series := range []bool{false, true} {
				cats := ix.MovieCats
				if series {
					cats = ix.TVCats
				}
				if cats == "" {
					continue
				}
				s.pollHead(ix, cats, series)
				s.backfill(ix, cats, series)
			}
		}
		s.save()
		select {
		case <-tick.C:
		case <-s.pollNow:
		}
	}
}

const headPages = 5

// pollHead lit les dernières releases jusqu'à une release déjà connue.
func (s *usenetSvc) pollHead(ix usenetIndexer, cats string, series bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	total := 0
	touched := map[gateKey]bool{}
	hk := ix.Name + "|" + kindName(series)
	s.mu.Lock()
	head := s.st.Head[hk]
	s.mu.Unlock()
	newest := head
	pollErr := ""
	for page := 0; page < headPages; page++ {
		items, err := s.query(ctx, ix, url.Values{"t": {"search"}, "cat": {cats}, "offset": {strconv.Itoa(page * ix.Page)}})
		if err != nil {
			pollErr = err.Error()
			if !errors.Is(err, errBudget) {
				log.Printf("usenet : veille %v", err)
			}
			break
		}
		// Arrêt sur une release déjà vue (gardée ou écartée) : date au plus celle de la tête.
		reached := head.IsZero() // premier passage : une page, le rattrapage fait le reste
		for _, it := range items {
			pub, err := time.Parse(time.RFC1123Z, strings.TrimSpace(it.PubDate))
			if err != nil {
				continue
			}
			if pub.After(newest) {
				newest = pub
			}
			if !head.IsZero() && !pub.After(head) {
				reached = true
			}
		}
		n, t := s.add(ix, items, series)
		total += n
		for k := range t {
			touched[k] = true
		}
		if reached || len(items) < ix.Page {
			break
		}
	}
	s.mu.Lock()
	if newest.After(head) {
		s.st.Head[hk] = newest
		s.dirty = true
	}
	s.polls[hk] = usenetPoll{At: time.Now(), Fresh: total, Error: pollErr}
	s.mu.Unlock()
	if total > 0 {
		log.Printf("usenet : %s %s : %d nouvelles releases, %d titres", ix.Name, kindName(series), total, len(touched))
		notify(touched)
	}
}

// backfill lit une page plus ancienne par passage, dans la limite de backfill_pages par jour.
func (s *usenetSvc) backfill(ix usenetIndexer, cats string, series bool) {
	if ix.BackfillPages == 0 {
		return
	}
	ck := ix.Name + "|" + kindName(series)
	s.mu.Lock()
	off, done := s.st.Cursor[ck], s.st.Cursor[ck] < 0
	s.mu.Unlock()
	if done || !s.spend(ix.Name, "backfill-"+kindName(series), ix.BackfillPages) {
		return
	}
	if off == 0 {
		off = ix.Page // la première page est celle de la veille
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	items, err := s.query(ctx, ix, url.Values{"t": {"search"}, "cat": {cats}, "offset": {strconv.Itoa(off)}})
	if err != nil {
		if !errors.Is(err, errBudget) {
			log.Printf("usenet : rattrapage %v", err)
		}
		return
	}
	n, t := s.add(ix, items, series)
	s.mu.Lock()
	if len(items) < ix.Page {
		s.st.Cursor[ck] = -1 // fin du catalogue de l'indexeur
		log.Printf("usenet : %s %s : rattrapage terminé", ix.Name, kindName(series))
	} else {
		s.st.Cursor[ck] = off + len(items)
	}
	s.dirty = true
	s.mu.Unlock()
	if n > 0 {
		notify(t)
	}
}

func kindName(series bool) string {
	if series {
		return "séries"
	}
	return "films"
}

// ---------------------------------------------------------------- recherches sur événement

// wantTitle demande une recherche du titre chez les indexeurs (titre débloqué).
func (s *usenetSvc) wantTitle(k gateKey) {
	if s == nil {
		return
	}
	select {
	case s.want <- k:
	default:
	}
}

// searchText transmet une recherche de Silo (texte libre).
func (s *usenetSvc) searchText(q string) {
	if s == nil {
		return
	}
	select {
	case s.texts <- q:
	default:
	}
}

func (s *usenetSvc) recent(key string, within time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t, ok := s.st.Searched[key]; ok && time.Since(t) < within {
		return true
	}
	s.st.Searched[key] = time.Now()
	s.dirty = true
	return false
}

func (s *usenetSvc) searchLoop() {
	for {
		select {
		case k := <-s.want:
			s.searchTitle(k)
		case q := <-s.texts:
			s.searchFree(q)
		}
		s.save()
	}
}

func (s *usenetSvc) searchTitle(k gateKey) { s.searchTitleWithin(k, 24*time.Hour) }

// searchTitleWithin cherche le titre chez les indexeurs, sauf s'il l'a été depuis moins de within.
func (s *usenetSvc) searchTitleWithin(k gateKey, within time.Duration) int {
	if s.recent("titre|"+k.String(), within) {
		return 0
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	total := 0
	for _, ix := range s.activeIndexers() {
		if ix.rss() {
			continue
		}
		cats, param, t := ix.MovieCats, ix.MovieID, "movie"
		if k.series {
			cats, param, t = ix.TVCats, ix.TVID, "tvsearch"
		}
		if cats == "" {
			continue
		}
		p := url.Values{"t": {t}, "cat": {cats}}
		switch param {
		case "imdbid":
			im := s.imdbOf(ctx, k)
			if im == "" {
				continue
			}
			p.Set("imdbid", strings.TrimPrefix(im, "tt"))
		default:
			p.Set("tmdbid", strconv.FormatInt(k.tmdb, 10))
		}
		items, err := s.query(ctx, ix, p)
		if err != nil {
			if !errors.Is(err, errBudget) {
				log.Printf("usenet : recherche %s %v", k, err)
			}
			continue
		}
		// L'indexeur peut ignorer l'identifiant : ne garder que ce titre.
		kept := items[:0]
		for _, it := range items {
			if r := s.refOf(ix, it, k.series); r != nil && r.TMDB == k.tmdb {
				kept = append(kept, it)
			}
		}
		n, _ := s.add(ix, kept, k.series)
		total += n
	}
	s.note(&s.searches, usenetEvent{At: time.Now(), What: k.String(), Result: fmt.Sprintf("%d nouvelles releases", total), OK: total > 0})
	if total > 0 {
		log.Printf("usenet : recherche %s : %d releases", k, total)
		notify(map[gateKey]bool{k: true})
	}
	return total
}

// imdbOf : identifiant IMDb d'un titre (références connues, sinon base StreamFusion).
func (s *usenetSvc) imdbOf(ctx context.Context, k gateKey) string {
	s.mu.Lock()
	for _, r := range s.byKey[k] {
		if r.IMDB != "" {
			s.mu.Unlock()
			return r.IMDB
		}
	}
	s.mu.Unlock()
	conn, err := pgx.Connect(ctx, s.sffs.dsn)
	if err != nil {
		return ""
	}
	defer conn.Close(context.Background())
	typ := "movie"
	if k.series {
		typ = "series"
	}
	var im string
	_ = conn.QueryRow(ctx, `select imdb_id from torrent_items where type = $1 and tmdb_id = $2 and imdb_id like 'tt%' limit 1`, typ, k.tmdb).Scan(&im)
	return im
}

// searchFree : recherche texte (Silo) ; les titres trouvés sont présentés au rechargement
// (un titre ayant une release Usenet fait partie du catalogue).
func (s *usenetSvc) searchFree(q string) {
	q = strings.TrimSpace(q)
	if len([]rune(fold(q))) < 4 || s.recent("texte|"+fold(q), 6*time.Hour) {
		return
	}
	if !s.spend("tous", "recherche", s.cfg.SearchDaily) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	var order []gateKey
	seen := map[gateKey]bool{}
	for _, ix := range s.activeIndexers() {
		if ix.rss() {
			continue
		}
		cats := strings.Trim(ix.MovieCats+","+ix.TVCats, ",")
		items, err := s.query(ctx, ix, url.Values{"t": {"search"}, "q": {q}, "cat": {cats}, "limit": {"100"}})
		if err != nil {
			if !errors.Is(err, errBudget) {
				log.Printf("usenet : recherche texte %v", err)
			}
			continue
		}
		for _, it := range items {
			if r := s.refOf(ix, it, false); r != nil {
				k := gateKey{series: r.Series, tmdb: r.TMDB}
				if !seen[k] {
					seen[k] = true
					order = append(order, k)
				}
			}
		}
		s.add(ix, items, false)
	}
	touched := map[gateKey]bool{}
	for _, k := range order {
		touched[k] = true
	}
	notify(touched)
	s.note(&s.searches, usenetEvent{At: time.Now(), What: "« " + q + " »", Result: fmt.Sprintf("%d titres", len(order)), OK: len(order) > 0})
	if len(order) > 0 {
		log.Printf("usenet : recherche %q : %d titres", q, len(order))
	}
}

// ---------------------------------------------------------------- lecture

// playable : la version Usenet peut-elle être lue (pas retenue comme morte) ?
func (s *usenetSvc) playable(v *version) bool {
	return s != nil && !s.isDead(strings.TrimPrefix(v.infoHash, usenetPrefix))
}

func (s *usenetSvc) markDead(key, reason string) {
	s.mu.Lock()
	s.st.Dead[key] = usenetDead{At: time.Now().UTC(), Reason: reason}
	s.dirty = true
	s.mu.Unlock()
	go s.save()
}

// resolve renvoie l'adresse WebDAV du fichier chez InfiniDysk, après y avoir confié le NZB si
// besoin. C'est le seul endroit où un NZB est récupéré : à la lecture.
func (s *usenetSvc) resolve(ctx context.Context, v *version) (string, error) {
	return s.resolveKey(ctx, strings.TrimPrefix(v.infoHash, usenetPrefix), v.sourceSeason(), v.episode, v.id)
}

// resolveKey : comme resolve, pour une release donnée (version Usenet ou remplaçante).
func (s *usenetSvc) resolveKey(ctx context.Context, key string, season, episode int, id string) (string, error) {
	if s == nil {
		return "", errNotCached
	}
	v := &version{id: id, season: season, episode: episode}
	// Une seule récupération à la fois par release.
	for {
		s.mu.Lock()
		ch, running := s.busy[key]
		if !running {
			ch = make(chan struct{})
			s.busy[key] = ch
			s.mu.Unlock()
			break
		}
		s.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	defer func() {
		s.mu.Lock()
		close(s.busy[key])
		delete(s.busy, key)
		s.mu.Unlock()
	}()

	s.mu.Lock()
	r := s.refs[key]
	_, dead := s.st.Dead[key]
	job := s.st.Jobs[key]
	s.mu.Unlock()
	if dead || r == nil {
		return "", errNotCached
	}
	native := s.native()
	if job != nil && job.Native == native {
		if u, ok := s.fileURL(job, v); ok {
			return u, nil
		}
	}
	ix, ok := s.indexer(r.Indexer)
	if !ok {
		return "", errNotCached
	}
	if !s.grabAllowed(ix) {
		log.Printf("usenet : %s : plafond de NZB atteint, autre version", v.id)
		s.note(&s.events, usenetEvent{At: time.Now(), What: r.Name, Indexer: r.Indexer, Result: "plafond de NZB atteint"})
		return "", errNotCached
	}
	t0 := time.Now()
	fail := func(err error) {
		s.note(&s.events, usenetEvent{At: time.Now(), What: r.Name, Indexer: r.Indexer, Result: err.Error(), Ms: time.Since(t0).Milliseconds()})
	}
	nzb, err := s.fetchNZB(ctx, r)
	if err != nil {
		fail(err)
		var perm permanentErr
		if errors.As(err, &perm) {
			s.markDead(key, err.Error())
			return "", errNotCached
		}
		return "", err
	}
	if native {
		job, err = s.analyzeNZB(ctx, key, r, nzb)
	} else {
		job, err = s.importNZB(ctx, r, nzb)
	}
	if err != nil {
		fail(err)
		var perm permanentErr
		if errors.As(err, &perm) {
			log.Printf("usenet : %s : %v", v.id, err)
			s.markDead(key, err.Error())
			return "", errNotCached
		}
		return "", err
	}
	s.mu.Lock()
	s.st.Jobs[key] = job
	s.dirty = true
	s.mu.Unlock()
	go s.save()
	u, ok := s.fileURL(job, v)
	if !ok {
		s.markDead(key, "aucun fichier vidéo pour cet épisode")
		return "", errNotCached
	}
	where := "dans InfiniDysk"
	if job.Native {
		where = "en lecture directe"
		if job.How != "" {
			where += " (" + job.How + ")"
		}
	}
	log.Printf("usenet : %s (%s) prêt %s en %s", v.id, r.Indexer, where, time.Since(t0).Round(100*time.Millisecond))
	s.note(&s.events, usenetEvent{At: time.Now(), What: r.Name, Indexer: r.Indexer, Result: "prêt " + where, OK: true, Ms: time.Since(t0).Milliseconds()})
	return u, nil
}

func (s *usenetSvc) indexer(name string) (usenetIndexer, bool) {
	for _, ix := range s.activeIndexers() {
		if ix.Name == name {
			return ix, true
		}
	}
	return usenetIndexer{}, false
}

// grabAllowed : plafond sur 10 minutes (tous indexeurs) et budget quotidien de l'indexeur.
func (s *usenetSvc) grabAllowed(ix usenetIndexer) bool {
	s.mu.Lock()
	now := time.Now()
	kept := s.grabs[:0]
	for _, t := range s.grabs {
		if now.Sub(t) < 10*time.Minute {
			kept = append(kept, t)
		}
	}
	s.grabs = kept
	if len(s.grabs) >= s.cfg.GrabsPer10Min {
		s.mu.Unlock()
		return false
	}
	s.grabs = append(s.grabs, now)
	s.mu.Unlock()
	return s.spend(ix.Name, "nzb", ix.DailyGrabs)
}

type permanentErr struct{ msg string }

func (e permanentErr) Error() string { return e.msg }

func (s *usenetSvc) fetchNZB(ctx context.Context, r *usenetRef) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.Link, nil)
	if err != nil {
		return nil, permanentErr{"lien du NZB invalide"}
	}
	req.Header.Set("User-Agent", "sffs")
	resp, err := s.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("NZB %s : %w", r.Indexer, redactErr(err))
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 128<<20))
	if err != nil {
		return nil, fmt.Errorf("NZB %s : %w", r.Indexer, redactErr(err))
	}
	switch {
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone:
		return nil, permanentErr{fmt.Sprintf("NZB retiré de %s (%d)", r.Indexer, resp.StatusCode)}
	case resp.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("NZB %s : statut %d", r.Indexer, resp.StatusCode)
	case !bytes.Contains(body[:min(len(body), 4096)], []byte("<nzb")):
		return nil, fmt.Errorf("NZB %s : réponse qui n'est pas un NZB", r.Indexer)
	}
	return body, nil
}

var jobNameRe = regexp.MustCompile(`[^A-Za-z0-9._ -]+`)

func (s *usenetSvc) sabURL(params url.Values) string {
	params.Set("apikey", s.cfg.InfiniDysk.SABKey)
	params.Set("output", "json")
	return strings.TrimRight(s.cfg.InfiniDysk.URL, "/") + "/api?" + params.Encode()
}

// importNZB confie le NZB à InfiniDysk et attend que la tâche soit terminée (fichiers présentés).
func (s *usenetSvc) importNZB(ctx context.Context, r *usenetRef, nzb []byte) (*usenetJob, error) {
	base := r.Name
	if videoExt[strings.ToLower(pathExt(base))] {
		base = strings.TrimSuffix(base, pathExt(base))
	}
	name := strings.TrimSpace(jobNameRe.ReplaceAllString(base, "."))
	if name == "" {
		name = "sffs-" + r.key()
	}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, _ := mw.CreateFormFile("name", name+".nzb")
	_, _ = fw.Write(nzb)
	_ = mw.Close()
	u := s.sabURL(url.Values{"mode": {"addfile"}, "cat": {s.cfg.InfiniDysk.Category}, "nzbname": {name}})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, u, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := s.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("InfiniDysk : %w", redactErr(err))
	}
	var add struct {
		Status bool     `json:"status"`
		Error  *string  `json:"error"`
		NZO    []string `json:"nzo_ids"`
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&add)
	resp.Body.Close()
	if err != nil || !add.Status || len(add.NZO) == 0 {
		msg := "refus"
		if add.Error != nil {
			msg = *add.Error
		}
		return nil, fmt.Errorf("InfiniDysk : NZB refusé (%s)", msg)
	}
	nzo := add.NZO[0]
	deadline := time.Now().Add(time.Duration(s.cfg.ImportTimeoutS) * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Second):
		}
		slot, err := s.historySlot(ctx, nzo)
		if err != nil || slot == nil {
			continue // encore dans la file d'InfiniDysk
		}
		switch strings.ToLower(slot.Status) {
		case "completed":
			dir := path.Base(slot.Storage)
			files, err := s.listJob(dir)
			if err != nil {
				return nil, fmt.Errorf("InfiniDysk : dossier %s : %w", dir, err)
			}
			if len(files) == 0 {
				return nil, permanentErr{"aucun fichier vidéo dans la release"}
			}
			return &usenetJob{NZO: nzo, Dir: dir, Files: files, At: time.Now().UTC()}, nil
		case "failed":
			return nil, permanentErr{"InfiniDysk : import échoué : " + slot.Fail}
		}
	}
	return nil, fmt.Errorf("InfiniDysk : import trop long (%ds)", s.cfg.ImportTimeoutS)
}

type sabSlot struct {
	NZO     string `json:"nzo_id"`
	Status  string `json:"status"`
	Storage string `json:"storage"`
	Fail    string `json:"fail_message"`
}

func (s *usenetSvc) historySlot(ctx context.Context, nzo string) (*sabSlot, error) {
	u := s.sabURL(url.Values{"mode": {"history"}, "category": {s.cfg.InfiniDysk.Category}, "limit": {"200"}})
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	resp, err := s.http.Do(req)
	if err != nil {
		return nil, redactErr(err)
	}
	defer resp.Body.Close()
	var h struct {
		History struct {
			Slots []sabSlot `json:"slots"`
		} `json:"history"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&h); err != nil {
		return nil, err
	}
	for i := range h.History.Slots {
		if h.History.Slots[i].NZO == nzo {
			return &h.History.Slots[i], nil
		}
	}
	return nil, nil
}

// listJob liste les fichiers vidéo d'une tâche (montage d'InfiniDysk).
func (s *usenetSvc) listJob(dir string) (map[string]int64, error) {
	base := filepath.Join(s.cfg.InfiniDysk.MountDir, "content", s.cfg.InfiniDysk.Category, dir)
	entries, err := os.ReadDir(base)
	if err != nil {
		return nil, err
	}
	files := map[string]int64{}
	var biggest string
	var bigSize int64
	for _, e := range entries {
		info, err := e.Info()
		if err != nil || info.IsDir() {
			continue
		}
		if info.Size() > bigSize {
			biggest, bigSize = e.Name(), info.Size()
		}
		if videoExt[strings.ToLower(pathExt(e.Name()))] && !strings.Contains(strings.ToLower(e.Name()), "sample") {
			files[e.Name()] = info.Size()
		}
	}
	// Noms obfusqués (sans extension) : le plus gros fichier est la vidéo.
	if len(files) == 0 && biggest != "" && bigSize > 50<<20 {
		files[biggest] = bigSize
	}
	return files, nil
}

// pickJobFile : fichier de l'épisode demandé (pack), ou le plus gros (film, épisode seul).
func pickJobFile(files map[string]int64, season, episode int) (string, bool) {
	var best string
	var bestSize int64
	if episode > 0 && len(files) > 1 {
		for f, n := range files {
			if s, e, ok := parseEpisode(f); ok && s == season && e == episode && n > bestSize {
				best, bestSize = f, n
			}
		}
		// Pack sans le fichier de cet épisode : jamais un autre épisode à sa place.
		return best, best != ""
	}
	for f, n := range files {
		if n > bestSize {
			best, bestSize = f, n
		}
	}
	return best, best != ""
}

// fileURL : adresse du fichier de la version : nzb://… en lecture directe, sinon WebDAV
// d'InfiniDysk (avec identifiants) s'il y est toujours présenté.
func (s *usenetSvc) fileURL(job *usenetJob, v *version) (string, bool) {
	f, ok := pickJobFile(job.Files, v.sourceSeason(), v.episode)
	if !ok {
		return "", false
	}
	if job.Native {
		if _, err := os.Stat(filepath.Join(s.nzbDir, job.Dir)); err != nil {
			return "", false
		}
		return usenetfs.URL(job.Dir[:len(job.Dir)-len(".nzb")], f), true
	}
	local := filepath.Join(s.cfg.InfiniDysk.MountDir, "content", s.cfg.InfiniDysk.Category, job.Dir, f)
	if _, err := os.Stat(local); err != nil {
		return "", false // retiré d'InfiniDysk : NZB à reprendre
	}
	u, err := url.Parse(strings.TrimRight(s.cfg.InfiniDysk.URL, "/"))
	if err != nil {
		return "", false
	}
	u.User = url.UserPassword(s.cfg.InfiniDysk.DavUser, s.cfg.InfiniDysk.DavPassword)
	u.Path = "/" + path.Join("content", s.cfg.InfiniDysk.Category, job.Dir, f)
	return u.String(), true
}

// ---------------------------------------------------------------- interface web

type usenetIndexerView struct {
	Name      string     `json:"name"`
	Refs      int        `json:"refs"`
	Requests  int        `json:"requests"`
	ReqLimit  int        `json:"requests_limit"`
	Grabs     int        `json:"grabs"`
	GrabLimit int        `json:"grabs_limit"`
	Movies    usenetPoll `json:"movies"`
	Shows     usenetPoll `json:"shows"`
	Backfill  string     `json:"backfill"`
	Disabled  bool       `json:"disabled"`
}

type usenetView struct {
	Enabled     bool                `json:"enabled"`
	Refs        int                 `json:"refs"`
	Movies      int                 `json:"movies"`
	Shows       int                 `json:"shows"`
	Jobs        int                 `json:"jobs"`
	Dead        int                 `json:"dead"`
	ShowTitles  bool                `json:"show_titles"`
	PollMinutes int                 `json:"poll_minutes"`
	Searches    int                 `json:"searches_today"`
	SearchLimit int                 `json:"searches_limit"`
	Indexers    []usenetIndexerView `json:"indexers"`
	Events      []usenetEvent       `json:"events"`
	Recent      []usenetEvent       `json:"recent_searches"`
}

func (s *usenetSvc) view() usenetView {
	if s == nil {
		return usenetView{}
	}
	day := time.Now().UTC().Format("2006-01-02") + "|"
	s.mu.Lock()
	defer s.mu.Unlock()
	v := usenetView{Enabled: true, Refs: len(s.refs), Jobs: len(s.st.Jobs), Dead: len(s.st.Dead), ShowTitles: s.cfg.ShowTitles,
		PollMinutes: s.cfg.PollMinutes, Searches: s.st.Budget[day+"tous|recherche"], SearchLimit: s.cfg.SearchDaily,
		Events: append([]usenetEvent(nil), s.events...), Recent: append([]usenetEvent(nil), s.searches...)}
	perIx := map[string]int{}
	for k, rs := range s.byKey {
		if k.series {
			v.Shows++
		} else {
			v.Movies++
		}
		for _, r := range rs {
			perIx[r.Indexer]++
		}
	}
	for _, ix := range s.indexers() {
		iv := usenetIndexerView{Name: ix.Name, Disabled: ix.Disabled, Refs: perIx[ix.Name], Requests: s.st.Budget[day+ix.Name+"|req"], ReqLimit: ix.DailyRequests,
			Grabs: s.st.Budget[day+ix.Name+"|nzb"], GrabLimit: ix.DailyGrabs,
			Movies: s.polls[ix.Name+"|films"], Shows: s.polls[ix.Name+"|séries"]}
		var parts []string
		for _, kind := range []string{"films", "séries"} {
			switch c := s.st.Cursor[ix.Name+"|"+kind]; {
			case ix.BackfillPages == 0:
			case c < 0:
				parts = append(parts, kind+" terminé")
			default:
				parts = append(parts, fmt.Sprintf("%s : %d releases lues", kind, c))
			}
		}
		iv.Backfill = strings.Join(parts, " · ")
		v.Indexers = append(v.Indexers, iv)
	}
	return v
}

// substitute : release Usenet pour remplacer une version torrent hors cache (même film, ou même
// épisode, pack de la saison compris). D'abord dans la base ; sinon une recherche du titre chez
// les indexeurs (au plus une par heure et par titre), à la lecture seulement.
func (s *usenetSvc) substitute(ctx context.Context, v *version) *streamSrc {
	if s == nil || v.tmdb <= 0 {
		return nil
	}
	k := gateKey{series: v.mediaType == "series", tmdb: v.tmdb}
	if c := s.bestFor(k, v); c != nil {
		return c
	}
	if s.searchTitleWithin(k, time.Hour) == 0 {
		return nil
	}
	return s.bestFor(k, v)
}

func (s *usenetSvc) bestFor(k gateKey, v *version) *streamSrc {
	s.mu.Lock()
	refs := append([]*usenetRef(nil), s.usableLocked(s.byKey[k])...)
	s.mu.Unlock()
	order := map[string]int{}
	for i, b := range fallbackBuckets[v.bucket] {
		order[b] = i
	}
	var best *version
	var bestRef *usenetRef
	rank := func(c *version, r *usenetRef) [4]int {
		pack := 0
		if r.Series && r.Episode == 0 {
			pack = 1 // un épisode seul avant un pack (NZB plus petit)
		}
		return [4]int{c.langScore, order[c.bucket], pack, -int(r.Pub.Unix() / 3600)}
	}
	for _, r := range refs {
		// Saison TMDB ou celle de la release d'origine (« S2026E03 », seasonFor).
		if k.series && (r.Season != v.season && r.Season != v.sourceSeason() || (r.Episode != 0 && r.Episode != v.episode)) {
			continue
		}
		c := usenetVersion(s.sffs, r, r.Season, v.episode, estimatedFileSize(r.Size))
		if c == nil {
			continue
		}
		if best == nil {
			best, bestRef = c, r
			continue
		}
		a, b := rank(c, r), rank(best, bestRef)
		for i := range a {
			if a[i] != b[i] {
				if a[i] < b[i] {
					best, bestRef = c, r
				}
				break
			}
		}
	}
	if best == nil || best.langScore >= len(s.sffs.langs) && s.sffs.requireHD {
		return nil
	}
	return &streamSrc{hash: best.infoHash, instant: true, bucket: best.bucket, file: bestRef.Name, remux: best.remux, season: bestRef.Season}
}

// indexerOf : indexeur d'une release Usenet d'après sa clé ("" si inconnue).
func (s *usenetSvc) indexerOf(key string) string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if r := s.refs[key]; r != nil {
		return r.Indexer
	}
	return ""
}

// ---------------------------------------------------------------- lecture directe

// analyzeNZB garde le NZB et analyse la release (noms, archives, mots de passe, articles présents).
func (s *usenetSvc) analyzeNZB(ctx context.Context, key string, r *usenetRef, nzb []byte) (*usenetJob, error) {
	name := key + ".nzb"
	if err := os.WriteFile(filepath.Join(s.nzbDir, name), nzb, 0o600); err != nil {
		return nil, err
	}
	rel, err := s.engine.Analyze(ctx, key, nzb, usenetfs.Hint{Name: r.Name})
	if err != nil {
		var perm *usenetfs.PermanentError
		if errors.As(err, &perm) {
			os.Remove(filepath.Join(s.nzbDir, name))
			return nil, permanentErr{perm.Msg}
		}
		return nil, err
	}
	files := map[string]int64{}
	var how []string
	for _, e := range rel.Entries {
		files[e.Name] = e.Size
		how = append(how, e.How)
	}
	slices.Sort(how)
	how = slices.Compact(how)
	desc := strings.Join(how, ", ")
	if rel.Password {
		desc += ", mot de passe"
	}
	log.Printf("usenet : %s : %d fichier(s) (%s)", r.Indexer, len(files), desc)
	return &usenetJob{Native: true, How: desc, Dir: name, Files: files, At: time.Now().UTC()}, nil
}

// nzbSource : NZB d'une release déjà lue (relu après un redémarrage de sffs).
func (s *usenetSvc) nzbSource(ctx context.Context, key string) ([]byte, usenetfs.Hint, error) {
	b, err := os.ReadFile(filepath.Join(s.nzbDir, key+".nzb"))
	if err != nil {
		return nil, usenetfs.Hint{}, err
	}
	s.mu.Lock()
	var h usenetfs.Hint
	if r := s.refs[key]; r != nil {
		h.Name = r.Name
	}
	s.mu.Unlock()
	return b, h, nil
}

// transport : protocole nzb:// pour le lecteur d'octets (nil sans lecture directe).
func (s *usenetSvc) transport() http.RoundTripper {
	if s == nil || s.engine == nil {
		return nil
	}
	return &usenetfs.Transport{E: s.engine, Source: s.nzbSource, OnPermanent: func(key string, err error) {
		log.Printf("usenet : release %s illisible : %v", key, err)
		s.markDead(key, err.Error())
	}}
}

// checkProviders : connexion et identifiants de chaque serveur, au démarrage.
func (s *usenetSvc) checkProviders() {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	for name, err := range s.engine.Client().Check(ctx) {
		if err != nil {
			log.Printf("usenet : serveur %s : %v", name, redactErr(err))
		} else {
			log.Printf("usenet : serveur %s : connecté", name)
		}
	}
}
