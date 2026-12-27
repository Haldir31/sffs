package main

// Séries : chaque torrent (épisode seul, pack de saison ou intégrale) devient une version de
// chacun des épisodes qu'il contient :
//
//	series/<Titre> (<Année>) {tmdb-<id>}/Season 01/<Titre> - S01E01 - <release> [<hash8>].mkv
//
// La liste des épisodes de chaque saison vient de TMDB (un appel par série, mis en cache disque),
// car la base StreamFusion connaît rarement le contenu des packs. À la lecture, StreamFusion
// choisit lui-même le fichier de l'épisode dans le pack (season/episode dans l'URL /playback).

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

type show struct {
	tmdb     int64
	dirName  string
	seasons  map[int][]*version // saison -> versions de tous ses épisodes
	episodes int                // épisodes ayant au moins une version
}

func (s *show) seasonNumbers() []int {
	ns := make([]int, 0, len(s.seasons))
	for n := range s.seasons {
		ns = append(ns, n)
	}
	sort.Ints(ns)
	return ns
}

type seriesParsed struct {
	parsedData
	Seasons  []int `json:"seasons"`
	Episodes []int `json:"episodes"`
	Complete bool  `json:"complete"`
}

// épisode couvert par un torrent
type coverage struct {
	season, episode int
	fileIndex       *int
	size            int64
	exact           bool
	fileName        string
}

var episodeInPath = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])s(\d{1,2})[ ._-]?e(\d{1,3})(?:[^0-9]|$)|(?:^|[^0-9])(\d{1,2})x(\d{2,3})(?:[^0-9]|$)`)

func parseEpisode(name string) (int, int, bool) {
	m := episodeInPath.FindStringSubmatch(name)
	if m == nil {
		return 0, 0, false
	}
	a, b := m[1], m[2]
	if a == "" {
		a, b = m[3], m[4]
	}
	s, _ := strconv.Atoi(a)
	e, _ := strconv.Atoi(b)
	return s, e, e > 0
}

// ---------------------------------------------------------------- TMDB

type tvInfo struct {
	Name    string      `json:"name"`
	Year    int         `json:"year"`
	Seasons map[int]int `json:"seasons"` // saison -> nombre d'épisodes
	// SeasonYears : saison -> année de sa diffusion (premier épisode), pour les releases
	// numérotées par année (seasonFor).
	SeasonYears map[int]int `json:"season_years"`
	Fetched     int64       `json:"fetched"`
	Missing     bool        `json:"missing"`
}

// seasonFor : saison TMDB d'un épisode. Certaines équipes numérotent les saisons par l'année
// de diffusion (« Zone.interdite.S2026E03 » pour l'épisode 3 de la saison 34, diffusée en
// 2026) : une saison de 1900 ou plus inconnue de TMDB devient la seule saison TMDB diffusée
// cette année-là, si elle a cet épisode. Sinon l'épisode est écarté (false) plutôt que
// présenté dans une saison inventée.
func (info *tvInfo) seasonFor(season, episode int) (int, bool) {
	if season < 1900 || info.Seasons[season] > 0 {
		return season, true
	}
	found := 0
	for n, y := range info.SeasonYears {
		if y != season || n <= 0 {
			continue
		}
		if found != 0 {
			return 0, false // deux saisons la même année : ambigu
		}
		found = n
	}
	if found == 0 || episode > info.Seasons[found] {
		return 0, false
	}
	return found, true
}

// sourceSeason : la saison telle que la source (pack, NZB) la nomme.
func (v *version) sourceSeason() int {
	if v.srcSeason != 0 {
		return v.srcSeason
	}
	return v.season
}

// renumber passe une version dans la saison TMDB, en gardant celle de la source.
// Étapes du nom d'un épisode tant qu'il n'est pas fini (finishName).
const (
	namePartDone    uint8 = iota // v.name est le nom présenté
	namePartRelease              // v.name est le nom de fichier de la release, sans préfixe ni [hash]
	namePartFile                 // v.name est le nom de fichier final, sans préfixe
)

// finishName donne son nom présenté à un épisode retenu : « Série - S01E02 - fichier [hash].ext ».
func (v *version) finishName(show string) {
	switch v.namePart {
	case namePartDone:
		return
	case namePartRelease:
		v.name = versionFileName(v.name, v.infoHash)
	}
	v.name = fmt.Sprintf("%s - S%02dE%02d - %s", show, v.season, v.episode, v.name)
	v.namePart = namePartDone
}

func (v *version) renumber(season int) {
	if season != v.season {
		v.srcSeason, v.season = v.season, season
	}
}

type tmdbClient struct {
	key   string
	path  string
	http  *http.Client
	mu    sync.Mutex
	cache map[int64]*tvInfo
	tick  *time.Ticker
}

const tmdbTTL = 7 * 24 * time.Hour

func newTMDB(cfg config) *tmdbClient {
	c := &tmdbClient{key: cfg.tmdbKey, path: cfg.tmdbCache, http: &http.Client{Timeout: 20 * time.Second}, cache: map[int64]*tvInfo{}, tick: time.NewTicker(30 * time.Millisecond)}
	if c.path != "" {
		if b, err := os.ReadFile(c.path); err == nil {
			_ = json.Unmarshal(b, &c.cache)
		}
	}
	return c
}

func (c *tmdbClient) save() {
	if c.path == "" {
		return
	}
	c.mu.Lock()
	b, err := json.Marshal(c.cache)
	c.mu.Unlock()
	if err == nil {
		tmp := c.path + ".tmp"
		if os.WriteFile(tmp, b, 0o600) == nil {
			_ = os.Rename(tmp, c.path)
		}
	}
}

func (c *tmdbClient) get(ctx context.Context, id int64) *tvInfo {
	c.mu.Lock()
	hit := c.cache[id]
	c.mu.Unlock()
	// Réponse d'avant les années de saison : à relire.
	if hit != nil && time.Since(time.Unix(hit.Fetched, 0)) < tmdbTTL && (hit.Missing || hit.SeasonYears != nil) {
		return hit
	}
	<-c.tick.C // ~30 requêtes/s au plus
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("https://api.themoviedb.org/3/tv/%d?api_key=%s&language=fr-FR", id, c.key), nil)
	resp, err := c.http.Do(req)
	if err != nil {
		return hit // ancienne réponse si on en a une
	}
	defer resp.Body.Close()
	info := &tvInfo{Fetched: time.Now().Unix(), Seasons: map[int]int{}, SeasonYears: map[int]int{}}
	switch resp.StatusCode {
	case http.StatusOK:
		var d struct {
			Name         string `json:"name"`
			FirstAirDate string `json:"first_air_date"`
			Seasons      []struct {
				SeasonNumber int    `json:"season_number"`
				EpisodeCount int    `json:"episode_count"`
				AirDate      string `json:"air_date"`
			} `json:"seasons"`
		}
		if json.NewDecoder(resp.Body).Decode(&d) != nil {
			return hit
		}
		info.Name = d.Name
		if len(d.FirstAirDate) >= 4 {
			info.Year, _ = strconv.Atoi(d.FirstAirDate[:4])
		}
		for _, s := range d.Seasons {
			if s.EpisodeCount > 0 {
				info.Seasons[s.SeasonNumber] = s.EpisodeCount
			}
			if y, err := strconv.Atoi(s.AirDate[:min(4, len(s.AirDate))]); err == nil && y > 0 {
				info.SeasonYears[s.SeasonNumber] = y
			}
		}
	case http.StatusNotFound:
		info.Missing = true
	default:
		return hit
	}
	c.mu.Lock()
	c.cache[id] = info
	c.mu.Unlock()
	return info
}

// ---------------------------------------------------------------- chargement

type seriesRow struct {
	id, raw, hash, fileName, files, privacy, indexer, parsed string
	size, created, tmdb                                      int64
	fileIndex                                                *int32
	langs                                                    []string
	seeders                                                  int32
	available                                                bool
	imdb                                                     string
}

func loadSeries(ctx context.Context, cfg config) ([]*show, error) {
	conn, err := pgx.Connect(ctx, cfg.dsn)
	if err != nil {
		return nil, fmt.Errorf("connexion base StreamFusion: %w", err)
	}
	defer conn.Close(context.Background())

	q := `select id, raw_title, size, lower(btrim(info_hash)), coalesce(file_name,''), file_index,
	             coalesce(files::text,''), coalesce(privacy,''), coalesce(indexer,''), languages,
	             coalesce(parsed_data::text,''), created_at, tmdb_id, seeders, availability, coalesce(imdb_id,'')
	        from torrent_items
	       where type in ('series','show') and tmdb_id is not null
	         and coalesce(tmdb_media_type,'tv') <> 'movie'
	         and coalesce(btrim(info_hash),'') <> ''`
	args := []any{}
	if len(cfg.seriesTmdb) > 0 {
		q += ` and tmdb_id = any($1)`
		args = append(args, cfg.seriesTmdb)
	}
	q += ` order by tmdb_id, seeders desc, id`
	rows, err := conn.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	byShow := map[int64][]seriesRow{}
	for rows.Next() {
		var r seriesRow
		if err := rows.Scan(&r.id, &r.raw, &r.size, &r.hash, &r.fileName, &r.fileIndex, &r.files, &r.privacy, &r.indexer, &r.langs, &r.parsed, &r.created, &r.tmdb, &r.seeders, &r.available, &r.imdb); err != nil {
			rows.Close()
			return nil, err
		}
		byShow[r.tmdb] = append(byShow[r.tmdb], r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	alko, err := loadAlko(ctx, conn, "episode", cfg.seriesTmdb)
	if err != nil {
		return nil, err
	}

	// Releases Usenet (usenet.go), séries inconnues de StreamFusion comprises.
	nzbs := usenet.showRefs(cfg.seriesTmdb)

	tm := newTMDB(cfg)
	ids := make([]int64, 0, len(byShow))
	for id := range byShow {
		ids = append(ids, id)
	}
	for id := range nzbs {
		if _, ok := byShow[id]; !ok {
			ids = append(ids, id)
		}
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })

	// Appels TMDB en parallèle (4), sauvegarde du cache régulière.
	infos := make(map[int64]*tvInfo, len(ids))
	var mu sync.Mutex
	work := make(chan int64)
	var wg sync.WaitGroup
	done := 0
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for id := range work {
				info := tm.get(ctx, id)
				mu.Lock()
				infos[id] = info
				done++
				if done%2000 == 0 {
					log.Printf("TMDB : %d/%d séries", done, len(ids))
					go tm.save()
				}
				mu.Unlock()
			}
		}()
	}
	for _, id := range ids {
		work <- id
	}
	close(work)
	wg.Wait()
	tm.save()

	if n := fixShowYears(infos, byShow, alko); n > 0 {
		log.Printf("séries : %d releases rattachées à la série homonyme de leur année", n)
	}

	// Construction en parallèle (décodage JSON de chaque torrent : l'essentiel du temps de
	// chargement), puis tri du résultat dans l'ordre des séries, comme avant.
	built := make([]*show, len(ids))
	next := make(chan int)
	var bw sync.WaitGroup
	for w := 0; w < loadWorkers(); w++ {
		bw.Add(1)
		go func() {
			defer bw.Done()
			for i := range next {
				id := ids[i]
				if info := infos[id]; info != nil && !info.Missing && info.Name != "" {
					built[i] = buildShow(cfg, id, info, byShow[id], alko[id], nzbs[id])
				}
			}
		}()
	}
	for i := range ids {
		next <- i
	}
	close(next)
	bw.Wait()

	var out []*show
	for i, id := range ids {
		sh := built[i]
		if sh != nil && !gate.allow(true, id, len(alko[id]) > 0 || len(nzbs[id]) > 0) {
			continue // ni Alkodiques, ni Usenet, ni demande : masqué (gate.go)
		}
		if sh != nil {
			out = append(out, sh)
		}
	}
	return out, nil
}

func buildShow(cfg config, tmdb int64, info *tvInfo, rows []seriesRow, alko []alkoRow, nzbs []*usenetRef) *show {
	validOnly := cfg.strict // torrents : seulement ceux validés chez AllDebrid (validate.go)
	cfg = gate.configFor(cfg, gateKey{series: true, tmdb: tmdb}, len(alko) > 0 || len(nzbs) > 0)
	name := cleanName(info.Name)
	if info.Year > 0 {
		name += fmt.Sprintf(" (%d)", info.Year)
	}
	sh := &show{tmdb: tmdb, dirName: fmt.Sprintf("%s {tmdb-%d}", name, tmdb), seasons: map[int][]*version{}}

	imdbCount := map[string]int{}
	for _, r := range rows {
		if strings.HasPrefix(r.imdb, "tt") {
			imdbCount[r.imdb]++
		}
	}
	imdb := majority(imdbCount)
	type epKey struct{ s, e int }
	cands := map[epKey][]*version{}
	showName := cleanName(info.Name)
	seen := map[string]bool{}
	for _, r := range rows {
		if seen[r.hash] {
			continue // même torrent proposé par plusieurs indexeurs
		}
		seen[r.hash] = true
		var pd seriesParsed
		_ = json.Unmarshal([]byte(r.parsed), &pd)
		if unplayable(r.raw, pd.Quality) || excludedByChoice(cfg, r.raw, pd.Quality) {
			continue
		}
		covs := coverOf(r, pd, info)
		if len(covs) == 0 {
			continue
		}
		pi := probeFrom(pd.parsedData, r.langs, ".mkv", r.raw, r.hash, r.indexer)
		probe, _ := json.Marshal(pi)
		bucket := bucketOf(pd.Resolution, r.raw)
		lscore := langScore(cfg.langs, r.raw, r.langs, pd.Languages)
		relKey := strings.ToLower(strings.Join(strings.Fields(strings.Map(func(c rune) rune {
			if c == '.' || c == '_' || c == '-' {
				return ' '
			}
			return c
		}, r.raw)), " "))
		for _, c := range covs {
			season, ok := info.seasonFor(c.season, c.episode)
			if !ok {
				continue
			}
			base := c.fileName
			if base == "" {
				base = r.raw
			}
			ext := strings.ToLower(path.Ext(base))
			pj := probe
			if videoExt[ext] && ext != ".mkv" {
				pi2 := pi
				pi2.Container = strings.TrimPrefix(ext, ".")
				pj, _ = json.Marshal(pi2)
			}
			v := &version{
				id:         fmt.Sprintf("%s-s%02de%02d", r.id, season, c.episode),
				size:       uint64(c.size),
				mtime:      time.Unix(r.created, 0),
				infoHash:   r.hash,
				fileIndex:  c.fileIndex,
				privacy:    r.privacy,
				probeJSON:  pj,
				imdb:       imdb,
				mediaType:  "series",
				season:     c.season,
				episode:    c.episode,
				sizeExact:  c.exact,
				bucket:     bucket,
				langScore:  lscore,
				available:  r.available,
				seeders:    int(r.seeders),
				releaseKey: relKey,
				remux:      isRemux(r.raw, pd.Quality),
			}
			v.renumber(season)
			if validOnly && !valid.apply(v) {
				continue
			}
			// Nom construit après la sélection (finishName) : la plupart des candidats sont
			// écartés, et le nom coûtait des Go d'allocations par chargement.
			v.name, v.namePart = base, namePartRelease
			k := epKey{season, c.episode}
			cands[k] = append(cands[k], v)
		}
	}
	// Fichiers des Alkodiques : un par épisode, sauf ceux qu'un torrent donne déjà.
	for _, r := range alko {
		season, ok := info.seasonFor(r.season, r.episode)
		if !ok {
			continue
		}
		k := epKey{season, r.episode}
		if r.episode <= 0 || sameFile(cands[k], r.size) {
			continue
		}
		if v := alkoVersion(cfg, r, "series"); v != nil {
			v.imdb = imdb
			v.renumber(season)
			v.namePart = namePartFile
			cands[k] = append(cands[k], v)
		}
	}
	// Releases Usenet : un épisode, ou chaque épisode de la saison pour un pack.
	if imdb == "" {
		for _, r := range nzbs {
			if r.IMDB != "" {
				imdb = r.IMDB
				break
			}
		}
	}
	for _, r := range nzbs {
		season, ok := info.seasonFor(r.Season, r.Episode)
		if !ok {
			continue
		}
		eps := []int{r.Episode}
		size := estimatedFileSize(r.Size)
		if r.Episode == 0 {
			n := info.Seasons[season]
			if n == 0 {
				continue
			}
			eps = eps[:0]
			for e := 1; e <= n; e++ {
				eps = append(eps, e)
			}
			size /= int64(n)
		}
		for _, e := range eps {
			if v := usenetVersion(cfg, r, r.Season, e, size); v != nil {
				v.imdb = imdb
				v.renumber(season)
				v.namePart = namePartFile
				k := epKey{season, e}
				cands[k] = append(cands[k], v)
			}
		}
	}
	for k, vs := range cands {
		for _, v := range vs {
			v.tmdb = tmdb
		}
		if imdb != "" {
			key := fmt.Sprintf("series/%s:%d:%d", imdb, k.s, k.e)
			for _, v := range vs {
				if known.isKnown(key, v.infoHash) {
					v.available = true
				}
			}
		}
		for _, v := range vs {
			if community.has(v.infoHash) {
				v.available = true // vu en cache par la communauté StreamFusion
			}
		}
		all := append([]*version(nil), vs...)
		vs = selectVersions(vs, cfg, 0, cfg.seriesPerQuality)
		vs = mergeSameFile(vs)
		attachAlkoSpares(all, vs)
		for _, v := range vs {
			v.finishName(showName)
		}
		for _, v := range all {
			if isAlko(v) { // remplaçantes possibles (spares) : leur nom sert au classement
				v.finishName(showName)
			}
		}
		if len(vs) == 0 {
			continue
		}
		sh.episodes++
		sh.seasons[k.s] = append(sh.seasons[k.s], vs...)
	}
	if sh.episodes == 0 {
		return nil
	}
	for _, vs := range sh.seasons {
		sort.Slice(vs, func(i, j int) bool {
			if vs[i].episode != vs[j].episode {
				return vs[i].episode < vs[j].episode
			}
			if vs[i].name != vs[j].name {
				return vs[i].name < vs[j].name
			}
			return vs[i].id < vs[j].id
		})
		used := map[string]int{}
		for _, v := range vs {
			if n := used[v.name]; n > 0 {
				ext := path.Ext(v.name)
				v.name = fmt.Sprintf("%s (%d)%s", strings.TrimSuffix(v.name, ext), n+1, ext)
			}
			used[v.name]++
		}
	}
	return sh
}

// coverOf liste les épisodes qu'un torrent contient.
func coverOf(r seriesRow, pd seriesParsed, info *tvInfo) []coverage {
	// 1. Liste de fichiers connue : épisodes exacts, avec index et taille.
	var tfiles []torrentFile
	_ = json.Unmarshal([]byte(r.files), &tfiles)
	var out []coverage
	for i, f := range tfiles {
		if !videoExt[strings.ToLower(path.Ext(f.Path))] || f.SizeBytes < 50<<20 {
			continue
		}
		if s, e, ok := parseEpisode(path.Base(f.Path)); ok {
			idx := i
			out = append(out, coverage{season: s, episode: e, fileIndex: &idx, size: f.SizeBytes, exact: true, fileName: path.Base(f.Path)})
		}
	}
	if len(out) > 0 {
		return out
	}
	// 2. Épisode(s) précis dans le titre.
	if len(pd.Seasons) == 1 && len(pd.Episodes) > 0 {
		each := r.size / int64(len(pd.Episodes))
		for _, e := range pd.Episodes {
			out = append(out, coverage{season: pd.Seasons[0], episode: e, size: each, exact: len(pd.Episodes) == 1 && len(tfiles) <= 1})
		}
		return out
	}
	// 3. Pack de saison(s), ou intégrale : épisodes selon TMDB, taille estimée.
	var seasons []int
	switch {
	case len(pd.Seasons) > 0:
		seasons = pd.Seasons
	case pd.Complete:
		for s := range info.Seasons {
			if s > 0 {
				seasons = append(seasons, s)
			}
		}
	}
	total := 0
	for _, s := range seasons {
		total += info.Seasons[s]
	}
	if total == 0 {
		return nil
	}
	each := r.size / int64(total)
	for _, s := range seasons {
		for e := 1; e <= info.Seasons[s]; e++ {
			out = append(out, coverage{season: s, episode: e, size: each})
		}
	}
	return out
}

// ---------------------------------------------------------------- séries homonymes

var (
	releaseYearRe = regexp.MustCompile(`(?:^|[^0-9a-z])((?:19|20)[0-9]{2})(?:[^0-9a-z]|$)`)
	releaseDateRe = regexp.MustCompile(`(?:19|20)[0-9]{2}[.\-_ ][01][0-9][.\-_ ][0-3][0-9]`)
)

// releaseYear : année portée par le nom d'une release (« Titre.2026.S01… »), 0 sans année ou si
// elle n'apparaît que dans une date de diffusion (émissions quotidiennes).
func releaseYear(name string) int {
	name = releaseDateRe.ReplaceAllString(strings.ToLower(name), " ")
	m := releaseYearRe.FindStringSubmatch(name)
	if m == nil {
		return 0
	}
	y, _ := strconv.Atoi(m[1])
	return y
}

var releaseSeasonRe = regexp.MustCompile(`(?:^|[^a-z0-9])(?:s|saison[ ._]?|season[ ._]?)([0-9]{1,2})(?:e[0-9]+|[^a-z0-9]|$)`)

// yearBeforeSeason : saison annoncée par le nom de la release, si une année la précède
// (« Titre.2023.S02… », pas « Titre S08 (2001) »).
func yearBeforeSeason(name string) (int, bool) {
	name = releaseDateRe.ReplaceAllString(strings.ToLower(name), " ")
	s := releaseSeasonRe.FindStringSubmatchIndex(name)
	y := releaseYearRe.FindStringSubmatchIndex(name)
	if s == nil || y == nil || y[2] > s[2] {
		return 0, false
	}
	n, _ := strconv.Atoi(name[s[2]:s[3]])
	return n, true
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

// fixShowYears : StreamFusion rattache parfois les releases d'une série récente à une série
// homonyme plus ancienne (« La Petite Maison dans la prairie » 2026 rangée sous celle de 1974).
// Une release dont le nom porte une autre année que sa série passe à la série du même nom qui
// commence cette année-là, si elle existe. Renvoie le nombre de releases déplacées.
func fixShowYears(infos map[int64]*tvInfo, byShow map[int64][]seriesRow, alko map[int64][]alkoRow) int {
	byName := map[string][]int64{}
	for id, info := range infos {
		if info != nil && !info.Missing && info.Name != "" && info.Year > 0 {
			k := strings.ToLower(cleanName(info.Name))
			byName[k] = append(byName[k], id)
		}
	}
	// homonym : la série homonyme de id qui commence à d ans de l'année y (0 si aucune, ou plusieurs).
	homonym := func(id int64, y, d int) int64 {
		var found int64
		for _, o := range byName[strings.ToLower(cleanName(infos[id].Name))] {
			if o != id && abs(infos[o].Year-y) == d {
				if found != 0 {
					return 0 // deux séries de ce nom à cet écart : on ne choisit pas
				}
				found = o
			}
		}
		return found
	}
	// sibling : série où ranger une release de l'année y. Même année de début d'abord ; sinon à un
	// an près (« Doctor.Who.2023.S02 » : la série de 2024, annoncée et tournée en 2023), si la série
	// actuelle est plus loin, si l'année suit le titre (avant la saison : après, c'est l'année de
	// diffusion de cette saison, « Friends S08 (2001) ») et si la série visée a cette saison.
	sibling := func(id int64, y int, name string) int64 {
		info := infos[id]
		if y == 0 || info == nil || info.Year == 0 || y == info.Year {
			return 0
		}
		if o := homonym(id, y, 0); o != 0 {
			return o
		}
		season, ok := yearBeforeSeason(name)
		if abs(info.Year-y) <= 1 || !ok {
			return 0
		}
		o := homonym(id, y, 1)
		if o == 0 || infos[o].Seasons[season] == 0 {
			return 0
		}
		return o
	}
	moved := 0
	ids := make([]int64, 0, len(byName))
	for _, list := range byName {
		if len(list) > 1 {
			ids = append(ids, list...)
		}
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	for _, id := range ids {
		if rows := byShow[id]; len(rows) > 0 {
			keep := rows[:0:0]
			for _, r := range rows {
				if o := sibling(id, releaseYear(r.raw), r.raw); o != 0 {
					r.tmdb = o
					byShow[o] = append(byShow[o], r)
					moved++
					continue
				}
				keep = append(keep, r)
			}
			byShow[id] = keep
		}
		if rows := alko[id]; len(rows) > 0 {
			keep := rows[:0:0]
			for _, r := range rows {
				if o := sibling(id, releaseYear(r.filename), r.filename); o != 0 {
					r.tmdb = o
					alko[o] = append(alko[o], r)
					moved++
					continue
				}
				keep = append(keep, r)
			}
			alko[id] = keep
		}
	}
	return moved
}
