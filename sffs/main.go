// sffs : système de fichiers virtuel (FUSE, lecture seule) qui présente les torrents de films
// de la base StreamFusion comme une bibliothèque Silo :
//
//	<montage>/films/<Titre> (<Année>) {tmdb-<id>}/<release> [<hash8>].<ext>
//
// Rien n'est stocké sur disque. Les métadonnées viennent de la base StreamFusion (lecture seule).
// Les octets ne sont lus chez le débrideur qu'à la lecture, via l'URL /playback de StreamFusion
// (résolue côté serveur : le client ne voit jamais l'URL, qui contient le token AllDebrid).
//
// Garde-fou : un fichier n'est lisible que s'il a été « armé » (getxattr user.sf.arm), ce que
// fait le fork Silo au lancement d'une lecture. Toute autre ouverture (vignettes, analyses en
// tâche de fond…) est refusée sans contacter le débrideur.
//
// Attributs étendus exposés : user.sf.id, user.sf.probe (JSON des caractéristiques), user.sf.arm,
// user.sf.served (hash de la source réellement lue : user.sf.probe ne décrit pas une remplaçante).
package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
	"github.com/jackc/pgx/v5"

	"sffs/internal/usenetfs"
)

// ---------------------------------------------------------------- configuration

type config struct {
	dsn           string
	base          string // http://127.0.0.1:28080
	playbackCfg   string // 1er segment base64 des URL /playback (config StreamFusion)
	streamCfg     string // config Stremio chiffrée (gAAAA…) : liste des sources, pour savoir ce qui est en cache
	mount         string
	tmdb          []int64 // vide = tous les films
	allowComm     *regexp.Regexp
	armTTL        time.Duration
	langs         []string // langues préférées, dans l'ordre (SFFS_LANGS, défaut fr)
	noMount       bool     // SFFS_NO_MOUNT : aucun volume, seulement le service HTTP local (httpfs.go)
	strict        bool     // SFFS_STRICT_SOURCES : aucun torrent de StreamFusion, aucun déblocage par demande (gate.go)
	alkoOnly      bool     // SFFS_ALKO_ONLY : seulement les titres des Alkodiques, plus les titres débloqués (gate.go)
	perQuality    int      // releases gardées par qualité (SFFS_PER_QUALITY, défaut 5, 0 = pas de limite)
	requireHD     bool     // SFFS_REQUIRE_PREFERRED_HD=1 : écarte les films sans version HD dans une langue préférée
	candidates    bool     // chargement de tous les torrents d'un titre, validés ou non (validate.go)
	maxPerQuality int      // avec allVersions : versions gardées par qualité, 0 = toutes (titres demandés, gate.go)
	allVersions   bool     // SFFS_ALL_VERSIONS=1 : toutes les versions lisibles (ni quota, ni filtre de langue, de qualité ou d'encodage léger)
	cachedOnly    bool     // SFFS_CACHED_ONLY=1 : seulement les versions vues en cache (StreamFusion ou sffs)
	remux         bool     // SFFS_REMUX (défaut 1) : 0 = écarter les REMUX
	light         bool     // SFFS_LIGHT (défaut 0) : 1 = garder les encodages légers (HDLight, 4KLight, mHD…)

	series           bool          // SFFS_SERIES=1 : expose aussi les séries sous series/
	seriesTmdb       []int64       // SFFS_SERIES_TMDB : séries limitées à ces IDs (vide = toutes)
	seriesPerQuality int           // SFFS_SERIES_PER_QUALITY : versions gardées par qualité et par épisode (défaut 2, 0 = pas de limite)
	reload           time.Duration // SFFS_RELOAD : relecture périodique de la base StreamFusion (défaut 24h, 0 = jamais)
	tmdbKey          string        // SFFS_TMDB_KEY : liste des épisodes par saison
	tmdbCache        string        // SFFS_TMDB_CACHE : cache disque des réponses TMDB
	partial          bool          // rechargement ciblé (surveillance) : pas de détail dans le journal
}

func loadConfig() config {
	c := config{
		dsn:         os.Getenv("SF_PG_DSN"),
		base:        strings.TrimRight(os.Getenv("SF_BASE"), "/"),
		playbackCfg: os.Getenv("SF_PLAYBACK_CFG"),
		streamCfg:   os.Getenv("SF_STREAM_CFG"),
		mount:       os.Getenv("SFFS_MOUNT"),
		armTTL:      6 * time.Hour,
	}
	if c.dsn == "" || c.base == "" || c.playbackCfg == "" || c.streamCfg == "" || c.mount == "" {
		log.Fatal("SF_PG_DSN, SF_BASE, SF_PLAYBACK_CFG, SF_STREAM_CFG et SFFS_MOUNT sont obligatoires")
	}
	for _, s := range strings.Split(os.Getenv("SFFS_TMDB"), ",") {
		if s = strings.TrimSpace(s); s != "" {
			id, err := strconv.ParseInt(s, 10, 64)
			if err != nil {
				log.Fatalf("SFFS_TMDB: %q invalide", s)
			}
			c.tmdb = append(c.tmdb, id)
		}
	}
	re := os.Getenv("SFFS_ALLOW_COMM")
	if re == "" {
		re = "."
	}
	c.allowComm = regexp.MustCompile(re)
	if v := os.Getenv("SFFS_ARM_TTL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			log.Fatalf("SFFS_ARM_TTL: %v", err)
		}
		c.armTTL = d
	}
	c.langs = []string{"fr"}
	if v := strings.TrimSpace(os.Getenv("SFFS_LANGS")); v != "" {
		c.langs = nil
		for _, l := range strings.Split(v, ",") {
			if l = strings.ToLower(strings.TrimSpace(l)); l != "" {
				c.langs = append(c.langs, l)
			}
		}
	}
	c.perQuality = 5
	if v := os.Getenv("SFFS_PER_QUALITY"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			log.Fatalf("SFFS_PER_QUALITY: %q invalide", v)
		}
		c.perQuality = n
	}
	c.requireHD = os.Getenv("SFFS_REQUIRE_PREFERRED_HD") == "1"
	c.allVersions = os.Getenv("SFFS_ALL_VERSIONS") == "1"
	c.cachedOnly = os.Getenv("SFFS_CACHED_ONLY") == "1"
	c.remux = os.Getenv("SFFS_REMUX") != "0"
	c.light = os.Getenv("SFFS_LIGHT") == "1"

	c.series = os.Getenv("SFFS_SERIES") == "1"
	c.noMount = os.Getenv("SFFS_NO_MOUNT") == "1"
	c.strict = os.Getenv("SFFS_STRICT_SOURCES") == "1"
	c.alkoOnly = c.strict || os.Getenv("SFFS_ALKO_ONLY") == "1"
	c.seriesTmdb = parseIDs("SFFS_SERIES_TMDB")
	c.reload = 24 * time.Hour
	if v := os.Getenv("SFFS_RELOAD"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			log.Fatalf("SFFS_RELOAD: %q invalide", v)
		}
		c.reload = d
	}
	c.seriesPerQuality = 2
	if v := os.Getenv("SFFS_SERIES_PER_QUALITY"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			log.Fatalf("SFFS_SERIES_PER_QUALITY: %q invalide", v)
		}
		c.seriesPerQuality = n
	}
	c.tmdbKey = os.Getenv("SFFS_TMDB_KEY")
	c.tmdbCache = os.Getenv("SFFS_TMDB_CACHE")
	if c.series && c.tmdbKey == "" {
		log.Fatal("SFFS_SERIES=1 demande SFFS_TMDB_KEY")
	}
	return c
}

func parseIDs(env string) []int64 {
	var ids []int64
	for _, s := range strings.Split(os.Getenv(env), ",") {
		if s = strings.TrimSpace(s); s != "" {
			id, err := strconv.ParseInt(s, 10, 64)
			if err != nil {
				log.Fatalf("%s: %q invalide", env, s)
			}
			ids = append(ids, id)
		}
	}
	return ids
}

// ---------------------------------------------------------------- modèle

// probeInfo est lu par le fork Silo (internal/sfvirtual) à la place de ffprobe.
type probeInfo struct {
	Container   string   `json:"container"`
	Resolution  string   `json:"resolution,omitempty"`
	Width       int      `json:"width,omitempty"`
	Height      int      `json:"height,omitempty"`
	CodecVideo  string   `json:"codec_video,omitempty"`
	CodecAudio  string   `json:"codec_audio,omitempty"`
	Channels    int      `json:"channels,omitempty"`
	HDR         bool     `json:"hdr"`
	DolbyVision bool     `json:"dolby_vision"`
	HDR10Plus   bool     `json:"hdr10_plus"`
	BitDepth    int      `json:"bit_depth,omitempty"`
	Languages   []string `json:"languages,omitempty"`
	Quality     string   `json:"quality,omitempty"`
	Release     string   `json:"release"`
	InfoHash    string   `json:"info_hash"`
	Indexer     string   `json:"indexer,omitempty"`
	Duration    float64  `json:"duration,omitempty"` // secondes (analyse de StreamFusion)
	Bitrate     int      `json:"bitrate,omitempty"`  // kb/s
}

type version struct {
	id        string
	name      string // nom de fichier présenté
	size      uint64
	mtime     time.Time
	infoHash  string
	fileIndex *int
	privacy   string
	probeJSON []byte

	imdb      string // tt… du film ou de la série (vérification du cache)
	tmdb      int64  // film ou série (remplaçante Usenet)
	mediaType string // "movie" ou "series"
	season    int
	srcSeason int // saison dans la source (fichier, pack, NZB) quand elle diffère de celle de TMDB (seasonFor)
	episode   int
	sizeExact bool  // false : taille estimée (épisode dans un pack), corrigée à l'armement
	namePart  uint8 // séries : étape du nom tant qu'il n'est pas fini (finishName)

	sub       *streamSrc // source en cache servie à la place de celle-ci (hors cache), ou nil
	origSize  uint64
	origExact bool

	// Sélection (comme stremfin) : langue préférée, puis qualité, puis cache et seeders.
	bucket     string // 2160, 1080, 720, 480, unknown
	langScore  int    // rang de la 1re langue préférée trouvée (len(langs) si aucune)
	available  bool   // déjà en cache chez le débrideur selon StreamFusion
	seeders    int
	releaseKey string // release + taille, pour dédoublonner
	year       int
	remux      bool     // release REMUX (gardée en priorité dans sa qualité)
	twins      []string // torrents qui donnent le même fichier (même taille) : remplaçantes à la lecture
	// spares : fichiers des Alkodiques du même film (ou épisode) écartés par la sélection,
	// essayés en premier si cette version des Alkodiques ne répond plus (alko.go).
	spares []*version
}

type movie struct {
	tmdb     int64
	dirName  string
	versions []*version
}

// ---------------------------------------------------------------- base StreamFusion

type parsedData struct {
	ParsedTitle string   `json:"parsed_title"`
	Year        int      `json:"year"`
	Resolution  string   `json:"resolution"`
	Codec       string   `json:"codec"`
	HDR         []string `json:"hdr"`
	Audio       []string `json:"audio"`
	Channels    []string `json:"channels"`
	BitDepth    string   `json:"bit_depth"`
	Languages   []string `json:"languages"`
	Quality     string   `json:"quality"`
}

type torrentFile struct {
	Path      string `json:"path"`
	SizeBytes int64  `json:"size_bytes"`
}

var videoExt = map[string]bool{".mkv": true, ".mp4": true, ".m4v": true, ".avi": true, ".ts": true, ".m2ts": true, ".mov": true, ".wmv": true, ".webm": true, ".mpg": true}

// loadWorkers : goroutines du chargement du catalogue (une par cœur accordé à Go).
func loadWorkers() int { return max(1, runtime.GOMAXPROCS(0)) }

func loadMovies(ctx context.Context, cfg config) ([]*movie, error) {
	conn, err := pgx.Connect(ctx, cfg.dsn)
	if err != nil {
		return nil, fmt.Errorf("connexion base StreamFusion: %w", err)
	}
	defer conn.Close(context.Background())

	q := `select id, raw_title, size, lower(btrim(info_hash)), coalesce(file_name,''), file_index,
	             coalesce(files::text,''), coalesce(privacy,''), coalesce(indexer,''), languages,
	             coalesce(parsed_data::text,''), created_at, tmdb_id, seeders, availability, coalesce(imdb_id,'')
	        from torrent_items
	       where type = 'movie' and tmdb_id is not null and coalesce(btrim(info_hash),'') <> ''`
	args := []any{}
	if len(cfg.tmdb) > 0 {
		q += ` and tmdb_id = any($1)`
		args = append(args, cfg.tmdb)
	}
	q += ` order by tmdb_id, seeders desc, id`
	rows, err := conn.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	byID := map[int64]*movie{}
	titles := map[int64]map[string]int{}
	imdbs := map[int64]map[string]int{}
	seen := map[string]bool{}
	// 1. Lecture des lignes (sans doublon de torrent), 2. décodage en parallèle (JSON de chaque
	// torrent : l'essentiel du temps de chargement), 3. regroupement dans l'ordre de lecture.
	type movieRow struct {
		id, raw, hash, fileName, files, privacy, indexer, parsed, imdb string
		size, created, tmdb                                            int64
		fidx                                                           *int
		langs                                                          []string
		seeders                                                        int32
		available                                                      bool
	}
	type movieRes struct {
		v        *version
		titleKey string
	}
	var mrows []movieRow
	for rows.Next() {
		var (
			r         movieRow
			fileIndex *int32
		)
		if err := rows.Scan(&r.id, &r.raw, &r.size, &r.hash, &r.fileName, &fileIndex, &r.files, &r.privacy, &r.indexer, &r.langs, &r.parsed, &r.created, &r.tmdb, &r.seeders, &r.available, &r.imdb); err != nil {
			return nil, err
		}
		if fileIndex != nil {
			v := int(*fileIndex)
			r.fidx = &v
		}
		key := r.hash + "|" + fmt.Sprint(r.fidx)
		if r.fidx == nil {
			key = r.hash + "|-"
		}
		if seen[key] {
			continue // même torrent proposé par plusieurs indexeurs
		}
		seen[key] = true
		mrows = append(mrows, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()

	res := make([]movieRes, len(mrows))
	next := make(chan int, 1024)
	var mw sync.WaitGroup
	for w := 0; w < loadWorkers(); w++ {
		mw.Add(1)
		go func() {
			defer mw.Done()
			for i := range next {
				r := &mrows[i]
				var pd parsedData
				_ = json.Unmarshal([]byte(r.parsed), &pd)
				if unplayable(r.raw, pd.Quality) || excludedByChoice(gate.configFor(cfg, gateKey{tmdb: r.tmdb}, false), r.raw, pd.Quality) {
					continue // CAM, TS, screener…
				}
				// Fichier réellement lu dans le torrent : taille et nom.
				var tfiles []torrentFile
				_ = json.Unmarshal([]byte(r.files), &tfiles)
				fsize, fileName := r.size, r.fileName
				if r.fidx != nil && *r.fidx >= 0 && *r.fidx < len(tfiles) {
					fsize, fileName = tfiles[*r.fidx].SizeBytes, path.Base(tfiles[*r.fidx].Path)
				} else if len(tfiles) == 1 {
					fsize, fileName = tfiles[0].SizeBytes, path.Base(tfiles[0].Path)
				}
				if fsize <= 0 {
					fsize = r.size
				}
				raw := r.raw
				v := &version{
					id:        r.id,
					size:      uint64(fsize),
					mtime:     time.Unix(r.created, 0),
					infoHash:  r.hash,
					fileIndex: r.fidx,
					privacy:   r.privacy,
					mediaType: "movie",
					sizeExact: true,
					bucket:    bucketOf(pd.Resolution, raw),
					langScore: langScore(cfg.langs, raw, r.langs, pd.Languages),
					available: r.available,
					seeders:   int(r.seeders),
					year:      pd.Year,
					remux:     isRemux(raw, pd.Quality),
					releaseKey: strings.ToLower(strings.Join(strings.Fields(strings.Map(func(r rune) rune {
						if r == '.' || r == '_' || r == '-' {
							return ' '
						}
						return r
					}, raw)), " ")) + fmt.Sprintf("|%d", fsize/(100<<20)),
				}
				base := fileName
				if base == "" {
					base = raw
				}
				v.name = versionFileName(base, r.hash)
				pi := probeFrom(pd, r.langs, path.Ext(v.name), raw, r.hash, r.indexer)
				v.probeJSON, _ = json.Marshal(pi)
				res[i].v = v
				if pd.ParsedTitle != "" {
					res[i].titleKey = fmt.Sprintf("%s\x00%d", pd.ParsedTitle, pd.Year)
				}
			}
		}()
	}
	for i := range mrows {
		next <- i
	}
	close(next)
	mw.Wait()

	for i := range mrows {
		r, v := &mrows[i], res[i].v
		if v == nil {
			continue
		}
		m := byID[r.tmdb]
		if m == nil {
			m = &movie{tmdb: r.tmdb}
			byID[r.tmdb] = m
			titles[r.tmdb] = map[string]int{}
			imdbs[r.tmdb] = map[string]int{}
		}
		if strings.HasPrefix(r.imdb, "tt") {
			imdbs[r.tmdb][r.imdb]++
		}
		if res[i].titleKey != "" {
			titles[r.tmdb][res[i].titleKey]++
		}
		m.versions = append(m.versions, v)
	}
	mrows, res = nil, nil
	// Fichiers des Alkodiques des films déjà connus (sauf ceux qu'un torrent donne déjà).
	ids := cfg.tmdb
	alko, err := loadAlko(ctx, conn, "movie", ids)
	if err != nil {
		return nil, err
	}
	// Releases Usenet (base tampon, usenet.go) : versions de plus, et titres inconnus de StreamFusion.
	nzbs := usenet.movieRefs(ids)
	// Réglages du film : sans filtre de source, de langue ni de qualité s'il a été demandé (gate.go).
	cfgOf := func(tmdb int64) config {
		return gate.configFor(cfg, gateKey{tmdb: tmdb}, len(alko[tmdb]) > 0 || len(nzbs[tmdb]) > 0)
	}
	if cfg.strict { // seulement les torrents validés chez AllDebrid (validate.go)
		for _, m := range byID {
			kept := m.versions[:0]
			for _, v := range m.versions {
				if valid.apply(v) {
					kept = append(kept, v)
				}
			}
			m.versions = kept
		}
	}
	for tmdb, rs := range alko {
		m := byID[tmdb]
		if m == nil {
			continue
		}
		for _, r := range rs {
			if sameFile(m.versions, r.size) {
				continue
			}
			if v := alkoVersion(cfgOf(tmdb), r, "movie"); v != nil {
				m.versions = append(m.versions, v)
			}
		}
	}
	for tmdb, rs := range nzbs {
		m := byID[tmdb]
		if m == nil {
			m = &movie{tmdb: tmdb}
			byID[tmdb] = m
			titles[tmdb] = map[string]int{}
			imdbs[tmdb] = map[string]int{}
		}
		for _, r := range rs {
			if v := usenetVersion(cfgOf(tmdb), r, 0, 0, estimatedFileSize(r.Size)); v != nil {
				m.versions = append(m.versions, v)
				if r.Title != "" {
					titles[tmdb][fmt.Sprintf("%s\x00%d", r.Title, r.Year)]++
				}
				if r.IMDB != "" {
					imdbs[tmdb][r.IMDB]++
				}
			}
		}
	}

	out := make([]*movie, 0, len(byID))
	for tmdb, m := range byID {
		title, year := bestTitle(titles[tmdb])
		if title == "" {
			title = "Film"
		}
		name := cleanName(title)
		if year > 0 {
			name += fmt.Sprintf(" (%d)", year)
		}
		m.dirName = fmt.Sprintf("%s {tmdb-%d}", name, tmdb)
		if !gate.allow(false, tmdb, len(alko[tmdb]) > 0 || len(nzbs[tmdb]) > 0) {
			continue // ni Alkodiques, ni Usenet, ni demande : masqué (gate.go)
		}
		for _, v := range m.versions {
			v.tmdb = tmdb
		}
		if best := majority(imdbs[tmdb]); best != "" {
			for _, v := range m.versions {
				v.imdb = best
				if known.isKnown("movie/"+best, v.infoHash) {
					v.available = true // déjà vu en cache : en tête de la sélection
				}
			}
		}
		for _, v := range m.versions {
			if community.has(v.infoHash) {
				v.available = true // vu en cache par la communauté StreamFusion
			}
		}
		before := len(m.versions)
		all := append([]*version(nil), m.versions...)
		m.versions = selectVersions(m.versions, cfgOf(tmdb), year, cfg.perQuality)
		m.versions = mergeSameFile(m.versions)
		attachAlkoSpares(all, m.versions)
		if len(cfg.tmdb) > 0 && !cfg.partial {
			log.Printf("%s : %d versions retenues sur %d", m.dirName, len(m.versions), before)
		}
		if len(m.versions) == 0 {
			continue
		}
		// Noms de fichiers uniques dans le dossier.
		used := map[string]int{}
		for _, v := range m.versions {
			if n := used[v.name]; n > 0 {
				ext := path.Ext(v.name)
				v.name = fmt.Sprintf("%s (%d)%s", strings.TrimSuffix(v.name, ext), n+1, ext)
			}
			used[v.name]++
		}
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].tmdb < out[j].tmdb })
	return out, nil
}

var remuxRe = regexp.MustCompile(`remux`)

// isRemux : release REMUX (titre ou qualité détectée par StreamFusion).
func isRemux(raw, quality string) bool {
	return remuxRe.MatchString(strings.ToLower(raw + " " + quality))
}

var badQuality = regexp.MustCompile(`\b(cam|camrip|hdcam|ts|hdts|telesync|tc|telecine|scr|screener|dvdscr|r5|3d|sbs|hsbs|fsbs|hou)\b`)

// Images disque (ISO, BDMV, COMPLETE BLURAY, Full BluRay…) : ni ffprobe ni Silo ne savent les lire, et une
// analyse à la lecture téléchargerait le début d'un fichier de plusieurs dizaines de Go.
var discImage = regexp.MustCompile(`(^|[^a-z0-9])(iso|bdmv|bd25|bd50|bd66|bd100|m2ts|(complete|full)[ ._-]*(uhd[ ._-]*)?blu-?ray|full[ ._-]*bd|disc[ ._-]?[0-9])([^a-z0-9]|$)`)

// selfCheck vérifie chaque minute que le montage répond. Après 3 échecs de suite (montage mort,
// « Transport endpoint is not connected »), sffs s'arrête : Docker le relance (restart: always) et le
// démarrage nettoie le montage mort.
func selfCheck(mount string) {
	fails := 0
	for range time.Tick(time.Minute) {
		if _, err := os.Stat(mount + "/films"); err != nil {
			fails++
			log.Printf("contrôle du montage : %v (%d/3)", err, fails)
			if fails >= 3 {
				log.Fatalf("montage %s mort : arrêt pour redémarrage", mount)
			}
			continue
		}
		fails = 0
	}
}

// Encodages légers (HDLight, 4KLight, mHD…) : seulement les formes sans ambiguïté. « LD » (Line
// Dubbed) est un doublage, et « Light » ou « Small » seuls peuvent faire partie du titre.
var lightEncode = regexp.MustCompile(`(^|[^a-z0-9])((hd|4k|uhd|ultra)[ ._-]?light|mhd|mini[ ._-]?(hd|4k)|` +
	`(blu-?ray|1080p|720p|2160p|web(rip|-?dl)?)[ ._-]light|light[ ._-](blu-?ray|ac3|eac3|x26[45]|hevc))([^a-z0-9]|$)`)

// isLight : encodage léger (titre ou qualité détectée par StreamFusion).
func isLight(raw, quality string) bool {
	return lightEncode.MatchString(strings.ToLower(quality + " " + raw))
}

// excludedByChoice : release écartée par les réglages (REMUX, encodages légers).
func excludedByChoice(cfg config, raw, quality string) bool {
	return (!cfg.remux && isRemux(raw, quality)) || (!cfg.light && !cfg.allVersions && isLight(raw, quality))
}

// unplayable : release à écarter (mauvaise qualité ou image disque).
func unplayable(raw, quality string) bool {
	s := strings.ToLower(quality + " " + raw)
	return badQuality.MatchString(s) || discImage.MatchString(s)
}

var langPatterns = map[string]*regexp.Regexp{
	"fr": regexp.MustCompile(`(?i)\b(french|truefrench|vff|vfq|vfi|vf2|vf|vof|multi|fr)\b|🇫🇷`),
	"en": regexp.MustCompile(`(?i)\b(english|eng|en|vo)\b|🇬🇧|🇺🇸`),
	"es": regexp.MustCompile(`(?i)\b(spanish|castellano|latino|esp|es)\b`),
	"de": regexp.MustCompile(`(?i)\b(german|deutsch|ger|de)\b`),
	"it": regexp.MustCompile(`(?i)\b(italian|ita|it)\b`),
}

// langScore : rang de la première langue préférée présente (titre de release ou langues
// détectées par StreamFusion), ou len(prefs) si aucune.
// langPattern : motif d'une langue préférée ; une langue absente de langPatterns est compilée
// une seule fois puis gardée.
var langExtra sync.Map // string -> *regexp.Regexp

func langPattern(p string) *regexp.Regexp {
	if re := langPatterns[p]; re != nil {
		return re
	}
	if re, ok := langExtra.Load(p); ok {
		return re.(*regexp.Regexp)
	}
	re, _ := langExtra.LoadOrStore(p, regexp.MustCompile(`(?i)\b`+regexp.QuoteMeta(p)+`\b`))
	return re.(*regexp.Regexp)
}

func langScore(prefs []string, raw string, lists ...[]string) int {
	text := raw
	for _, l := range lists {
		text += " " + strings.Join(l, " ")
	}
	for i, p := range prefs {
		re := langPattern(p)
		if re.MatchString(text) {
			return i
		}
	}
	return len(prefs)
}

// Compilées une fois : bucketOf est appelé pour chaque version à chaque chargement (des
// centaines de milliers de fois), et une compilation par appel pesait 11 Go d'allocations.
var (
	reBucket2160 = regexp.MustCompile(`2160p|\b4k\b|\buhd\b`)
	reBucket480  = regexp.MustCompile(`480p|576p|\bsd\b|dvdrip`)
)

func bucketOf(resolution, raw string) string {
	t := strings.ToLower(resolution + " " + raw)
	switch {
	case reBucket2160.MatchString(t):
		return "2160"
	case strings.Contains(t, "1080"):
		return "1080"
	case strings.Contains(t, "720p"):
		return "720"
	case reBucket480.MatchString(t):
		return "480"
	}
	return "unknown"
}

// selectVersions garde, comme stremfin en mode « releases », les meilleures releases de chaque
// qualité : d'abord la meilleure langue disponible (une VF 1080p passe avant une VO 4K), puis
// celles déjà en cache, puis les plus seedées. Un REMUX 4K et un REMUX 1080p sont gardés d'office
// s'il en existe. SD et qualité inconnue seulement à défaut d'autre.
func selectVersions(vs []*version, cfg config, year, perQuality int) []*version {
	// Mode « en cache seulement » : versions marquées en cache par StreamFusion (availability) ou
	// déjà vues en cache par sffs (known). Un titre sans aucune version en cache n'apparaît pas.
	if cfg.cachedOnly {
		kept := vs[:0:0]
		for _, v := range vs {
			if v.available {
				kept = append(kept, v)
			}
		}
		vs = kept
	}
	// perQuality 0 : pas de quota par qualité, les autres règles (année, langue, doublons) restent.
	// Erreurs de rapprochement de la base : année trop éloignée de celle du film.
	kept := vs[:0:0]
	for _, v := range vs {
		if year > 0 && v.year > 0 && (v.year < year-1 || v.year > year+1) {
			continue
		}
		kept = append(kept, v)
	}
	order := map[string]int{"2160": 0, "1080": 1, "720": 2, "480": 3, "unknown": 4}
	if cfg.allVersions {
		// Tout ce qui est lisible : langue préférée, puis en cache, puis seeders, rangé par qualité.
		sort.SliceStable(kept, func(i, j int) bool {
			a, b := kept[i], kept[j]
			if order[a.bucket] != order[b.bucket] {
				return order[a.bucket] < order[b.bucket]
			}
			if a.langScore != b.langScore {
				return a.langScore < b.langScore
			}
			if a.available != b.available {
				return a.available
			}
			return a.seeders > b.seeders
		})
		if cfg.maxPerQuality > 0 {
			count := map[string]int{}
			var out []*version
			for _, v := range kept {
				// Alkodiques et Usenet ne comptent pas : ils restent tous proposés.
				if !isAlko(v) && !isUsenet(v) {
					if count[v.bucket] >= cfg.maxPerQuality {
						continue
					}
					count[v.bucket]++
				}
				out = append(out, v)
			}
			return out
		}
		return kept
	}
	best := len(cfg.langs)
	for _, v := range kept {
		if v.langScore < best {
			best = v.langScore
		}
	}
	if cfg.requireHD && best == len(cfg.langs) {
		return nil // aucune version dans une langue préférée
	}
	sort.SliceStable(kept, func(i, j int) bool {
		a, b := kept[i], kept[j]
		if a.langScore != b.langScore {
			return a.langScore < b.langScore
		}
		if a.available != b.available {
			return a.available
		}
		return a.seeders > b.seeders
	})
	seenRelease := map[string]bool{}
	count := map[string]int{}
	var out []*version
	// Au moins un REMUX en 4K et en 1080p quand il en existe un (le mieux classé).
	for _, b := range []string{"2160", "1080"} {
		for _, v := range kept {
			if v.remux && v.bucket == b && v.langScore == best && !seenRelease[v.releaseKey] {
				seenRelease[v.releaseKey] = true
				count[b]++
				out = append(out, v)
				break
			}
		}
	}
	// Au moins une release Usenet par qualité quand il en existe une : un autre chemin que le
	// débrideur, lu par InfiniDysk (usenet.go). Elle compte dans le quota de la qualité.
	for _, b := range []string{"2160", "1080", "720"} {
		for _, v := range kept {
			if isUsenet(v) && v.bucket == b && v.langScore == best && !seenRelease[v.releaseKey] && (perQuality <= 0 || count[b] < perQuality) {
				seenRelease[v.releaseKey] = true
				count[b]++
				out = append(out, v)
				break
			}
		}
	}
	for _, v := range kept {
		// Seulement la meilleure langue trouvée pour ce film (comme le pool de stremfin).
		if v.langScore != best || seenRelease[v.releaseKey] {
			continue
		}
		if v.bucket == "480" || v.bucket == "unknown" {
			continue
		}
		if perQuality > 0 && count[v.bucket] >= perQuality {
			continue
		}
		seenRelease[v.releaseKey] = true
		count[v.bucket]++
		out = append(out, v)
	}
	if len(out) == 0 && !cfg.requireHD { // rien en HD : SD / inconnue
		for _, v := range kept {
			if v.langScore == best && !seenRelease[v.releaseKey] && (perQuality == 0 || len(out) < perQuality) {
				seenRelease[v.releaseKey] = true
				out = append(out, v)
			}
		}
	}
	// Du 720p seulement s'il n'y a ni 4K ni 1080p.
	better := false
	for _, v := range out {
		if v.bucket == "2160" || v.bucket == "1080" {
			better = true
		}
	}
	if better {
		hd := out[:0]
		for _, v := range out {
			if v.bucket != "720" {
				hd = append(hd, v)
			}
		}
		out = hd
	}
	sort.SliceStable(out, func(i, j int) bool { return order[out[i].bucket] < order[out[j].bucket] })
	return out
}

func majority(counts map[string]int) string {
	best, n := "", 0
	for k, c := range counts {
		if c > n || (c == n && k < best) {
			best, n = k, c
		}
	}
	return best
}

func bestTitle(counts map[string]int) (string, int) {
	best, bestN := "", 0
	for k, n := range counts {
		if n > bestN || (n == bestN && k < best) {
			best, bestN = k, n
		}
	}
	if best == "" {
		return "", 0
	}
	parts := strings.SplitN(best, "\x00", 2)
	y, _ := strconv.Atoi(parts[1])
	return parts[0], y
}

var badChars = regexp.MustCompile(`[\x00-\x1f/\\:*?"<>|]+`)

func cleanName(s string) string {
	s = badChars.ReplaceAllString(s, " ")
	s = strings.Join(strings.Fields(s), " ")
	return strings.Trim(s, " .")
}

func versionFileName(base, hash string) string {
	base = cleanName(base)
	ext := strings.ToLower(path.Ext(base))
	if videoExt[ext] {
		base = strings.TrimSuffix(base, path.Ext(base))
	} else {
		ext = ".mkv"
	}
	if len(base) > 180 {
		base = strings.TrimSpace(base[:180])
	}
	h := hash
	if len(h) > 8 {
		h = h[:8]
	}
	return fmt.Sprintf("%s [%s]%s", base, h, ext)
}

func probeFrom(pd parsedData, langs []string, ext, raw, hash, indexer string) probeInfo {
	pi := probeInfo{Container: strings.TrimPrefix(strings.ToLower(ext), "."), Release: raw, InfoHash: hash, Indexer: indexer, Quality: pd.Quality}
	if pi.Container == "m4v" {
		pi.Container = "mp4"
	}
	pi.Resolution = strings.ToLower(pd.Resolution)
	switch pi.Resolution {
	case "2160p", "4k":
		pi.Resolution, pi.Width, pi.Height = "2160p", 3840, 2160
	case "1440p":
		pi.Width, pi.Height = 2560, 1440
	case "1080p", "1080i":
		pi.Resolution, pi.Width, pi.Height = "1080p", 1920, 1080
	case "720p":
		pi.Width, pi.Height = 1280, 720
	case "576p":
		pi.Width, pi.Height = 1024, 576
	case "480p":
		pi.Width, pi.Height = 854, 480
	}
	switch c := strings.ToLower(pd.Codec); {
	case strings.Contains(c, "hevc") || strings.Contains(c, "265"):
		pi.CodecVideo = "hevc"
	case strings.Contains(c, "avc") || strings.Contains(c, "264"):
		pi.CodecVideo = "h264"
	case strings.Contains(c, "av1"):
		pi.CodecVideo = "av1"
	case strings.Contains(c, "xvid") || strings.Contains(c, "divx"):
		pi.CodecVideo = "mpeg4"
	case c != "":
		pi.CodecVideo = c
	}
	if len(pd.Audio) > 0 {
		pi.CodecAudio = audioCodec(pd.Audio[0])
	}
	for _, ch := range pd.Channels {
		if n := channelCount(ch); n > pi.Channels {
			pi.Channels = n
		}
	}
	for _, h := range pd.HDR {
		switch strings.ToUpper(h) {
		case "DV", "DOVI", "DOLBY VISION":
			pi.DolbyVision, pi.HDR = true, true
		case "HDR10+":
			pi.HDR10Plus, pi.HDR = true, true
		default:
			pi.HDR = true
		}
	}
	pi.BitDepth, _ = strconv.Atoi(strings.TrimSuffix(pd.BitDepth, "bit"))
	ls := map[string]bool{}
	for _, l := range append(append([]string{}, pd.Languages...), langs...) {
		l = strings.ToLower(strings.TrimSpace(l))
		if l != "" && !ls[l] {
			ls[l] = true
			pi.Languages = append(pi.Languages, l)
		}
	}
	return pi
}

func audioCodec(a string) string {
	a = strings.ToLower(a)
	switch {
	case strings.Contains(a, "truehd"), strings.Contains(a, "atmos"):
		return "truehd"
	case strings.Contains(a, "dts"):
		return "dts"
	case strings.Contains(a, "plus"), strings.Contains(a, "ddp"), strings.Contains(a, "e-ac"), strings.Contains(a, "eac3"):
		return "eac3"
	case strings.Contains(a, "dolby digital"), strings.Contains(a, "ac3"), strings.Contains(a, "ac-3"):
		return "ac3"
	case strings.Contains(a, "aac"):
		return "aac"
	case strings.Contains(a, "flac"):
		return "flac"
	case strings.Contains(a, "opus"):
		return "opus"
	case strings.Contains(a, "mp3"):
		return "mp3"
	}
	return ""
}

func channelCount(c string) int {
	switch strings.TrimSpace(c) {
	case "7.1":
		return 8
	case "6.1":
		return 7
	case "5.1":
		return 6
	case "2.0", "stereo":
		return 2
	case "1.0", "mono":
		return 1
	}
	return 0
}

// ---------------------------------------------------------------- résolution des URL de lecture

type resolver struct {
	cfg    config
	cc     *cacheChecker
	client *http.Client
	mu     sync.Mutex
	cache  map[string]resolved
	// alkoDown : fichiers des Alkodiques dont le lien a échoué à la lecture, mis de côté
	// alkoDownTTL (une remplaçante est choisie à leur place, cache.go).
	alkoDown map[string]time.Time
	flights  sync.Map   // id de version -> chan struct{} (une demande de lien à la fois)
	links    *linkGuard // plafonds de demandes de liens (linkguard.go)
}

type resolved struct {
	url string
	at  time.Time
}

// resolveTTL : durée de réutilisation d'un lien obtenu (un lien mort est redemandé avant, stream.go).
const resolveTTL = 6 * time.Hour

func newResolver(cfg config) *resolver {
	return &resolver{
		cfg:      cfg,
		cc:       &cacheChecker{entries: map[string]*cacheEntry{}, client: &http.Client{Timeout: 90 * time.Second}},
		cache:    map[string]resolved{},
		alkoDown: map[string]time.Time{},
		client: &http.Client{
			// On ne suit pas la redirection : on veut l'URL finale du débrideur.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			Timeout:       3 * time.Minute,
		},
	}
}

func (r *resolver) playbackURL(v *version) string {
	var season, episode any
	if isAlko(v) { // fichier des Alkodiques : lien de StreamFusion avec la config des listes
		return r.cfg.base + "/playback/" + r.cfg.streamCfg + "/alko/" + strings.TrimPrefix(v.infoHash, alkoPrefix)
	}
	typ := "movie"
	if v.mediaType == "series" {
		typ, season, episode = "series", fmt.Sprintf("S%02d", v.sourceSeason()), fmt.Sprintf("E%02d", v.episode)
	}
	q := map[string]any{
		"magnet":           "magnet:?xt=urn:btih:" + v.infoHash,
		"type":             typ,
		"file_index":       v.fileIndex,
		"season":           season,
		"episode":          episode,
		"torrent_download": nil,
		"service":          "AD",
		"privacy":          v.privacy,
	}
	b, _ := json.Marshal(q)
	return r.cfg.base + "/playback/" + r.cfg.playbackCfg + "/" + url.PathEscape(base64.StdEncoding.EncodeToString(b))
}

// dataTransport lit les octets chez le débrideur. SFFS_DEBRID_PROXY (ex. socks5://warp:1080) y
// fait passer les téléchargements : AllDebrid refuse (503) les adresses de datacenter, et le lien
// doit être lu depuis la même sortie que celle qui l'a débloqué (StreamFusion via WARP).
func dataTransport() *http.Transport {
	t := &http.Transport{MaxIdleConnsPerHost: 16, MaxConnsPerHost: 32, ResponseHeaderTimeout: 60 * time.Second}
	if p := os.Getenv("SFFS_DEBRID_PROXY"); p != "" {
		u, err := url.Parse(p)
		if err != nil || u.Host == "" {
			log.Fatalf("SFFS_DEBRID_PROXY invalide : %q", p)
		}
		t.Proxy = http.ProxyURL(u)
		log.Printf("téléchargements via le proxy %s", u.Redacted())
	}
	return t
}

// dataTransportWithUsenet : dataTransport, plus les fichiers Usenet lus directement (nzb://).
func dataTransportWithUsenet() *http.Transport {
	t := dataTransport()
	if rt := usenet.transport(); rt != nil {
		t.RegisterProtocol(usenetfs.Scheme, rt)
	}
	return t
}

// resolve renvoie l'URL directe du débrideur pour une version. Les lectures simultanées d'un même
// fichier (début et fin au lancement, plusieurs connexions) partagent une seule demande de lien.
func (r *resolver) resolve(ctx context.Context, v *version, fresh bool) (string, error) {
	asked := time.Now()
	l, _ := r.flights.LoadOrStore(v.id, make(chan struct{}, 1))
	flight := l.(chan struct{})
	select {
	case flight <- struct{}{}:
		defer func() { <-flight }()
	case <-ctx.Done():
		return "", ctx.Err()
	}
	if fresh { // renouvelé par une autre connexion pendant l'attente : ce lien-là suffit
		r.mu.Lock()
		if hit, ok := r.cache[v.id]; ok && hit.at.After(asked) {
			fresh = false
		}
		r.mu.Unlock()
	}
	return r.resolveOne(ctx, v, fresh)
}

func (r *resolver) resolveOne(ctx context.Context, v *version, fresh bool) (string, error) {
	r.mu.Lock()
	if hit, ok := r.cache[v.id]; ok && !fresh && time.Since(hit.at) < resolveTTL {
		sub := v.sub
		r.mu.Unlock()
		// Lien déjà obtenu (relance) : la lecture reprend le verdict de la précédente.
		if sub != nil {
			stats.playStatusIfUnset(v.id, "substitution", sub.file, sub.bucket, sub.hash)
		} else {
			stats.playStatusIfUnset(v.id, "cache", "", "")
		}
		return hit.url, nil
	}
	r.mu.Unlock()

	// Release Usenet : NZB confié à InfiniDysk, lu par son WebDAV (usenet.go).
	if isUsenet(v) && r.subOf(v) == nil {
		if len(v.spares) > 0 && r.usenetDown(v) { // la réserve est choisie au prochain contrôle
			return "", errNotCached
		}
		t0 := time.Now()
		u, err := usenet.resolve(ctx, v)
		if err != nil {
			if len(v.spares) > 0 && ctx.Err() == nil {
				r.mu.Lock()
				r.alkoDown[v.infoHash] = time.Now()
				r.mu.Unlock()
				log.Printf("Usenet indisponible : %s %q (%v), fichier des Alkodiques cherché", v.id, v.name, redactErr(err))
			}
			return "", err
		}
		stats.playStatus(v.id, "cache", "", "")
		stats.noteResolve(v.id, hostOf(u), time.Since(t0))
		r.mu.Lock()
		r.cache[v.id] = resolved{url: u, at: time.Now()}
		r.mu.Unlock()
		return u, nil
	}

	// Appeler /playback sur un torrent absent du cache le ferait télécharger chez AllDebrid.
	if !r.cached(ctx, v) {
		return "", errNotCached
	}
	r.mu.Lock()
	sub := v.sub
	r.mu.Unlock()
	if isUsenetSub(sub) { // remplaçante Usenet (usenet.go)
		t0 := time.Now()
		season := v.season
		if sub.season > 0 {
			season = sub.season
		}
		u, err := usenet.resolveKey(ctx, strings.TrimPrefix(sub.hash, usenetPrefix), season, v.episode, v.id)
		if err != nil {
			return "", err
		}
		stats.noteResolve(v.id, hostOf(u), time.Since(t0))
		r.mu.Lock()
		r.cache[v.id] = resolved{url: u, at: time.Now()}
		r.mu.Unlock()
		return u, nil
	}
	target := r.playbackURL(v)
	if sub != nil {
		target = r.cfg.base + sub.path
	}
	source := v.infoHash
	if sub != nil {
		source = sub.hash
	}
	if err := r.links.take(v.id, source); err != nil {
		return "", err
	}
	linkOK := false
	defer func() {
		if linkOK || ctx.Err() == nil { // lecture abandonnée pendant la demande : ni succès ni refus
			r.links.done(source, linkOK)
		}
	}()
	// Fichier des Alkodiques qui ne répond pas comme prévu : mis de côté, une remplaçante
	// (torrent en cache, release Usenet) est choisie au prochain contrôle (cache.go).
	alkoFailed := func(reason string) {
		if sub != nil && strings.HasPrefix(sub.hash, alkoPrefix) {
			// Fichier des Alkodiques de réserve qui ne répond pas : un autre au prochain contrôle.
			r.mu.Lock()
			r.alkoDown[sub.hash] = time.Now()
			if v.sub == sub {
				v.sub = nil
				v.size, v.sizeExact = v.origSize, v.origExact
				delete(r.cache, v.id)
			}
			r.mu.Unlock()
			log.Printf("réserve Alkodiques indisponible : %s %q -> %q (%s)", v.id, v.name, sub.file, reason)
			return
		}
		if isAlko(v) && sub == nil {
			r.mu.Lock()
			r.alkoDown[v.infoHash] = time.Now()
			r.mu.Unlock()
			log.Printf("Alkodiques indisponible : %s %q (%s), remplaçante cherchée", v.id, v.name, reason)
		}
	}
	t0 := time.Now()
	if key := allDebridKey(); key != "" && strings.HasPrefix(source, alkoPrefix) {
		link, gone, err := r.unlockAlko(ctx, key, source)
		if err != nil {
			log.Printf("lien refusé : %s : %v", v.id, err)
			if gone {
				alkoFailed(err.Error())
			}
			return "", err
		}
		linkOK = true
		log.Printf("resolve %s (alko direct) -> %s en %s", v.id, hostOf(link), time.Since(t0).Round(time.Millisecond))
		stats.noteResolve(v.id, hostOf(link), time.Since(t0))
		r.mu.Lock()
		r.cache[v.id] = resolved{url: link, at: time.Now()}
		r.mu.Unlock()
		return link, nil
	}
	if key := allDebridKey(); key != "" && r.cfg.strict && sub == nil && !isAlko(v) {
		f := valid.file(v)
		if f == nil {
			return "", errNotCached
		}
		link, gone, err := r.unlockLink(ctx, key, f.Link)
		if err != nil {
			log.Printf("lien refusé : %s : %v", v.id, err)
			if gone {
				valid.deny(v)
				return "", errNotCached
			}
			return "", err
		}
		linkOK = true
		log.Printf("resolve %s (torrent validé) -> %s en %s", v.id, hostOf(link), time.Since(t0).Round(time.Millisecond))
		stats.noteResolve(v.id, hostOf(link), time.Since(t0))
		r.mu.Lock()
		r.cache[v.id] = resolved{url: link, at: time.Now()}
		r.mu.Unlock()
		return link, nil
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	req.Header.Set("Range", "bytes=0-0")
	resp, err := r.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("streamfusion: %w", redactErr(err))
	}
	detail, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	resp.Body.Close()
	if resp.StatusCode >= 400 {
		log.Printf("lien refusé par StreamFusion : %s, statut %d : %s", v.id, resp.StatusCode, shortDetail(detail))
	}
	var final string
	switch {
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		loc, err := resp.Request.URL.Parse(resp.Header.Get("Location"))
		if err != nil || loc.String() == "" {
			return "", fmt.Errorf("streamfusion: redirection sans Location")
		}
		final = loc.String()
		if strings.Contains(final, "/static/videos/") {
			// Vidéo d'attente de StreamFusion (« téléchargement en cours ») : pas en cache.
			alkoFailed("vidéo d'attente de StreamFusion")
			r.markUncached(v)
			return "", errNotCached
		}
	case resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusPartialContent:
		// StreamFusion sert lui-même le flux (proxy) : on lit par lui.
		final = target
	default:
		if resp.StatusCode >= 400 { // 502 : AllDebrid a refusé le lien à StreamFusion
			alkoFailed(fmt.Sprintf("statut %d", resp.StatusCode))
		}
		return "", fmt.Errorf("streamfusion: statut %d", resp.StatusCode)
	}
	linkOK = true
	log.Printf("resolve %s (%s) -> %s en %s", v.id, v.infoHash[:8], hostOf(final), time.Since(t0).Round(time.Millisecond))
	stats.noteResolve(v.id, hostOf(final), time.Since(t0))
	r.mu.Lock()
	r.cache[v.id] = resolved{url: final, at: time.Now()}
	r.mu.Unlock()
	return final, nil
}

func hostOf(u string) string {
	p, err := url.Parse(u)
	if err != nil {
		return "?"
	}
	return p.Host
}

// ---------------------------------------------------------------- FUSE

type state struct {
	cfg   config
	res   *resolver
	data  *http.Client
	silo  *siloNotifier // sessions de Silo (application qui lit), nil avant le montage
	files *streamFiles  // blocs lus chez le débrideur, partagés entre ouvertures (stream.go)
	mu    sync.Mutex
	armed map[string]time.Time
}

func (s *state) arm(id string) {
	s.mu.Lock()
	s.armed[id] = time.Now().Add(s.cfg.armTTL)
	s.mu.Unlock()
}

func (s *state) isArmed(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	exp, ok := s.armed[id]
	if ok && time.Now().After(exp) {
		delete(s.armed, id)
		return false
	}
	return ok
}

type rootNode struct {
	fs.Inode
	st     *state
	movies []*movie // chargement initial, vidé après le montage
	shows  []*show

	mu            sync.Mutex // un seul rechargement à la fois
	films, series *fs.Inode
	movieDirs     map[int64]string // tmdb -> nom de dossier (gardé d'un rechargement à l'autre)
	showDirs      map[int64]string
	addedBy       map[string]int // fichiers ajoutés par source au titre en cours (applyPartial), nil sinon
}

var _ = (fs.NodeOnAdder)((*rootNode)(nil))

func (n *rootNode) OnAdd(ctx context.Context) {
	n.films = n.NewPersistentInode(ctx, &fs.Inode{}, fs.StableAttr{Mode: syscall.S_IFDIR})
	n.AddChild("films", n.films, true)
	if n.st.cfg.series {
		n.series = n.NewPersistentInode(ctx, &fs.Inode{}, fs.StableAttr{Mode: syscall.S_IFDIR})
		n.AddChild("series", n.series, true)
	}
	n.movieDirs, n.showDirs = map[int64]string{}, map[int64]string{}
	_, _, _ = n.apply(ctx, n.movies, n.shows, false)
	n.movies, n.shows = nil, nil
}

// apply met l'arborescence en conformité avec les listes chargées : ajoute les nouveaux
// fichiers, retire ceux qui ne sont plus retenus et garde tels quels ceux qui n'ont pas changé
// (même nœud, donc même substitution et même taille apprise). Les dossiers existants gardent
// leur nom même si le titre majoritaire a changé dans la base. notify : prévenir le noyau.
// changed : dossiers modifiés ("films/<dossier>", "series/<dossier>"), pour Silo.
func (n *rootNode) apply(ctx context.Context, movies []*movie, shows []*show, notify bool) (added, removed int, changed []string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	defer func() { stats.noteTree(added, removed, len(n.movieDirs), len(n.showDirs)) }()
	want := map[string]bool{}
	for _, m := range movies {
		if !n.pinMovie(m, want) {
			continue
		}
		want[m.dirName] = true
		a, r := n.syncFiles(ctx, n.films, m.dirName, m.versions, notify)
		added, removed = added+a, removed+r
		if a+r > 0 {
			changed = append(changed, "films/"+m.dirName)
		}
	}
	r, gone := n.pruneDirs(n.films, want, notify)
	removed += r
	for _, d := range gone {
		changed = append(changed, "films/"+d)
	}
	for id, name := range n.movieDirs {
		if !want[name] {
			delete(n.movieDirs, id)
		}
	}
	if n.series == nil {
		return
	}
	want = map[string]bool{}
	for _, sh := range shows {
		if !n.pinShow(sh, want) {
			continue
		}
		want[sh.dirName] = true
		a, r := n.syncShow(ctx, sh, notify)
		added, removed = added+a, removed+r
		if a+r > 0 {
			changed = append(changed, "series/"+sh.dirName)
		}
	}
	r, gone = n.pruneDirs(n.series, want, notify)
	removed += r
	for _, d := range gone {
		changed = append(changed, "series/"+d)
	}
	for id, name := range n.showDirs {
		if !want[name] {
			delete(n.showDirs, id)
		}
	}
	return
}

// applyPartial applique un rechargement limité aux films mids et aux séries sids : ceux qui
// n'ont plus aucune version retenue disparaissent, le reste de l'arborescence n'est pas touché.
func (n *rootNode) applyPartial(ctx context.Context, movies []*movie, shows []*show, mids, sids []int64) (added, removed int, changed []string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	defer func() { stats.noteTree(added, removed, len(n.movieDirs), len(n.showDirs)) }()
	var details []titleChange // titres touchés, pour l'interface
	defer func() { stats.noteTitleChanges(details) }()
	note := func(kind, dir string, a, r int, state string) {
		details = append(details, titleChange{Kind: kind, Dir: dir, Added: a, Removed: r, State: state, AddedBy: n.addedBy})
	}
	defer func() { n.addedBy = nil }()
	seen := map[int64]bool{}
	for _, m := range movies {
		seen[m.tmdb] = true
		_, existed := n.movieDirs[m.tmdb]
		if !n.pinMovie(m, nil) {
			continue
		}
		n.addedBy = map[string]int{}
		a, r := n.syncFiles(ctx, n.films, m.dirName, m.versions, true)
		added, removed = added+a, removed+r
		if a+r > 0 {
			changed = append(changed, "films/"+m.dirName)
			note("film", m.dirName, a, r, map[bool]string{true: "modifié", false: "nouveau"}[existed])
		}
	}
	for _, id := range mids {
		if name, ok := n.movieDirs[id]; ok && !seen[id] {
			r := n.removeDir(n.films, name)
			removed += r
			delete(n.movieDirs, id)
			changed = append(changed, "films/"+name)
			n.addedBy = nil
			note("film", name, 0, r, "retiré")
		}
	}
	if n.series == nil {
		return
	}
	seen = map[int64]bool{}
	for _, sh := range shows {
		seen[sh.tmdb] = true
		_, existed := n.showDirs[sh.tmdb]
		if !n.pinShow(sh, nil) {
			continue
		}
		n.addedBy = map[string]int{}
		a, r := n.syncShow(ctx, sh, true)
		added, removed = added+a, removed+r
		if a+r > 0 {
			changed = append(changed, "series/"+sh.dirName)
			note("série", sh.dirName, a, r, map[bool]string{true: "modifié", false: "nouveau"}[existed])
		}
	}
	for _, id := range sids {
		if name, ok := n.showDirs[id]; ok && !seen[id] {
			r := n.removeDir(n.series, name)
			removed += r
			delete(n.showDirs, id)
			changed = append(changed, "series/"+name)
			n.addedBy = nil
			note("série", name, 0, r, "retiré")
		}
	}
	return
}

// pinMovie garde le nom de dossier déjà attribué à ce film ; refuse un nouveau film dont le
// nom est déjà pris par un autre (want : noms pris pendant ce passage, nil = arborescence).
func (n *rootNode) pinMovie(m *movie, want map[string]bool) bool {
	if old, ok := n.movieDirs[m.tmdb]; ok {
		m.dirName = old
		return true
	}
	if want != nil && want[m.dirName] || want == nil && n.films.GetChild(m.dirName) != nil {
		return false
	}
	n.movieDirs[m.tmdb] = m.dirName
	return true
}

func (n *rootNode) pinShow(sh *show, want map[string]bool) bool {
	if old, ok := n.showDirs[sh.tmdb]; ok {
		sh.dirName = old
		return true
	}
	if want != nil && want[sh.dirName] || want == nil && n.series.GetChild(sh.dirName) != nil {
		return false
	}
	n.showDirs[sh.tmdb] = sh.dirName
	return true
}

func (n *rootNode) syncShow(ctx context.Context, sh *show, notify bool) (added, removed int) {
	dir, created := n.ensureDir(ctx, n.series, sh.dirName, notify)
	sNotify := notify && !created // dossier tout neuf : le noyau ne le connaît pas encore
	seasons := map[string]bool{}
	for _, sn := range sh.seasonNumbers() {
		name := fmt.Sprintf("Season %02d", sn)
		seasons[name] = true
		a, r := n.syncFiles(ctx, dir, name, sh.seasons[sn], sNotify)
		added, removed = added+a, removed+r
	}
	removed += n.prune(dir, seasons, sNotify)
	return
}

// pruneDirs : comme prune, en renvoyant aussi les noms des dossiers retirés.
func (n *rootNode) pruneDirs(dir *fs.Inode, want map[string]bool, notify bool) (int, []string) {
	var gone []string
	for name := range dir.Children() {
		if !want[name] {
			gone = append(gone, name)
		}
	}
	return n.prune(dir, want, notify), gone
}

func (n *rootNode) removeDir(parent *fs.Inode, name string) int {
	ch := parent.GetChild(name)
	if ch == nil {
		return 0
	}
	files := forgetTree(ch)
	parent.RmChild(name)
	parent.NotifyEntry(name)
	return files
}

func (n *rootNode) ensureDir(ctx context.Context, parent *fs.Inode, name string, notify bool) (*fs.Inode, bool) {
	if d := parent.GetChild(name); d != nil {
		return d, false
	}
	d := parent.NewPersistentInode(ctx, &fs.Inode{}, fs.StableAttr{Mode: syscall.S_IFDIR})
	parent.AddChild(name, d, true)
	if notify {
		parent.NotifyEntry(name)
	}
	return d, true
}

// syncFiles aligne le dossier parent/name sur la liste de versions.
func (n *rootNode) syncFiles(ctx context.Context, parent *fs.Inode, name string, vs []*version, notify bool) (added, removed int) {
	dir, created := n.ensureDir(ctx, parent, name, notify)
	notify = notify && !created
	want := make(map[string]bool, len(vs))
	for _, v := range vs {
		if want[v.name] {
			continue
		}
		want[v.name] = true
		if dir.GetChild(v.name) != nil {
			continue // fichier inchangé : on garde le nœud existant
		}
		f := dir.NewPersistentInode(ctx, &fileNode{st: n.st, v: v}, fs.StableAttr{Mode: syscall.S_IFREG})
		dir.AddChild(v.name, f, true)
		if notify {
			dir.NotifyEntry(v.name)
		}
		added++
		if n.addedBy != nil {
			src, _ := sourceOfID(v.id)
			n.addedBy[src]++
		}
	}
	return added, n.prune(dir, want, notify)
}

// prune retire de dir les entrées absentes de want (sous-arborescence comprise).
func (n *rootNode) prune(dir *fs.Inode, want map[string]bool, notify bool) int {
	removed := 0
	for name, ch := range dir.Children() {
		if want[name] {
			continue
		}
		removed += forgetTree(ch)
		dir.RmChild(name)
		if notify {
			dir.NotifyEntry(name)
		}
	}
	return removed
}

// forgetTree libère un nœud et ses descendants ; renvoie le nombre de fichiers retirés.
func forgetTree(in *fs.Inode) int {
	files := 0
	if in.IsDir() {
		for _, ch := range in.Children() {
			files += forgetTree(ch)
		}
	} else {
		files = 1
	}
	in.ForgetPersistent()
	return files
}

// reloadLoop relit toute la base StreamFusion à intervalle régulier (filet de sécurité de la
// surveillance : sources supprimées, rapprochements TMDB tardifs…) sans démonter.
func (n *rootNode) reloadLoop(every time.Duration, silo *siloNotifier) {
	var tick <-chan time.Time // SFFS_RELOAD=0 : seulement sur demande
	if every > 0 {
		tick = time.Tick(every)
	}
	for {
		select {
		case <-tick:
		case <-catalogReload: // indexeur coupé, réactivé ou supprimé
		}
		ctx := context.Background()
		t0 := time.Now()
		movies, shows, err := loadAll(ctx, n.st.cfg)
		if err != nil {
			log.Printf("rechargement : %v (arborescence inchangée)", err)
			stats.noteReload(0, 0, 0, time.Since(t0), err)
			continue
		}
		added, removed, changed := n.apply(ctx, movies, shows, true)
		log.Printf("rechargement : %d fichiers ajoutés, %d retirés, %d dossiers modifiés en %s", added, removed, len(changed), time.Since(t0).Round(time.Second))
		stats.noteReload(added, removed, len(changed), time.Since(t0), nil)
		silo.add(changed)
		movies, shows = nil, nil
		debug.FreeOSMemory()
	}
}

type fileNode struct {
	fs.Inode
	st *state
	v  *version
}

var (
	_ = (fs.NodeGetattrer)((*fileNode)(nil))
	_ = (fs.NodeOpener)((*fileNode)(nil))
	_ = (fs.NodeGetxattrer)((*fileNode)(nil))
	_ = (fs.NodeListxattrer)((*fileNode)(nil))
)

func (f *fileNode) Getattr(ctx context.Context, fh fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	out.Mode = syscall.S_IFREG | 0o444
	out.Size = f.v.size
	out.Blocks = (f.v.size + 511) / 512
	out.Blksize = 1 << 20
	t := uint64(f.v.mtime.Unix())
	out.Mtime, out.Ctime, out.Atime = t, t, t
	out.SetTimeout(time.Minute)
	return 0
}

var xattrNames = []string{"user.sf.id", "user.sf.probe", "user.sf.arm", "user.sf.armed", "user.sf.cached", "user.sf.served"}

func (f *fileNode) Getxattr(ctx context.Context, attr string, dest []byte) (uint32, syscall.Errno) {
	var val []byte
	switch attr {
	case "user.sf.id":
		val = []byte(f.v.id)
	case "user.sf.probe":
		val = f.v.probeJSON
	case "user.sf.cached": // en cache chez le débrideur ? (liste des sources StreamFusion, rien n'est téléchargé)
		val = []byte("0")
		if f.st.res.cached(ctx, f.v) {
			val = []byte("1")
			if f.st.res.substituted(f.v) && !f.v.sizeExact {
				f.learnSize(ctx, false)
			}
		} else {
			log.Printf("pas en cache : %s %q", f.v.id, f.v.name)
		}
	case "user.sf.served": // hash de la source réellement servie (remplaçante comprise), vide si hors cache
		if !f.st.res.cached(ctx, f.v) {
			return 0, syscall.ENODATA
		}
		if f.st.res.substituted(f.v) && !f.v.sizeExact {
			f.learnSize(ctx, false)
		}
		val = []byte(f.st.res.servedHash(f.v))
	case "user.sf.armed": // consultation sans effet
		val = []byte("0")
		if f.st.isArmed(f.v.id) {
			val = []byte("1")
		}
	case "user.sf.arm":
		if !f.st.isArmed(f.v.id) {
			comm := callerComm(ctx)
			log.Printf("arm %s %q (par %s)", f.v.id, f.v.name, comm)
			stats.playStart(f.v.id, f.Path(nil), comm)
			go f.st.silo.identifyClient(f.v.id, f.v, f.Path(nil), time.Now())
			f.st.arm(f.v.id)
			// En-tête (taille réelle) puis fin du fichier : l'analyse qui suit les trouve en mémoire.
			// Sans montage, un fichier de taille connue attend la première lecture réelle
			// (httpfs.go) : armer sans lire ne demande alors aucun lien.
			if !f.st.cfg.noMount || !f.v.sizeExact {
				f.learnSize(ctx, true)
			}
		}
		f.st.arm(f.v.id)
		val = []byte("1")
	default:
		return 0, syscall.ENODATA
	}
	if len(dest) == 0 {
		return uint32(len(val)), 0
	}
	if len(dest) < len(val) {
		return uint32(len(val)), syscall.ERANGE
	}
	return uint32(copy(dest, val)), 0
}

func (f *fileNode) Listxattr(ctx context.Context, dest []byte) (uint32, syscall.Errno) {
	var b []byte
	for _, n := range xattrNames {
		b = append(append(b, n...), 0)
	}
	if len(dest) == 0 {
		return uint32(len(b)), 0
	}
	if len(dest) < len(b) {
		return uint32(len(b)), syscall.ERANGE
	}
	return uint32(copy(dest, b)), 0
}

// learnSize remplace la taille estimée d'un épisode de pack par la taille réelle annoncée par le
// débrideur (Content-Range de la première requête) ; tail demande aussi la fin du fichier (index
// du conteneur), lue juste après par l'analyse de la lecture.
func (f *fileNode) learnSize(ctx context.Context, tail bool) {
	wait := 30 * time.Second
	if isUsenet(f.v) || f.v.imdb != "" { // Usenet (version ou remplaçante) : recherche, NZB, import (jusqu'à 2 minutes)
		wait = 3 * time.Minute
	}
	cctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	rf := f.remote(cctx, false)
	if err := rf.prefetch(cctx, tail); err != nil {
		log.Printf("taille %s : %v", f.v.id, redactErr(err))
		// Source mise de côté pendant cet essai : on recommence avec sa remplaçante.
		if !f.st.res.sourceDown(f.v) || f.st.res.substituted(f.v) {
			return
		}
		rf = f.remote(cctx, false)
		if !f.st.res.substituted(f.v) {
			return
		}
		if err := rf.prefetch(cctx, tail); err != nil {
			log.Printf("taille %s (remplaçante) : %v", f.v.id, redactErr(err))
			return
		}
	}
	f.v.sizeExact = true
}

var errSourceChanged = errors.New("source servie remplacée pendant la lecture")

// remote renvoie le fichier distant (blocs partagés) de la source actuellement servie.
func (f *fileNode) remote(ctx context.Context, ref bool) *remoteFile {
	v, st := f.v, f.st
	// La liste des sources en cache décide d'une éventuelle remplaçante : la consulter avant de
	// figer la source, sinon le premier armement fige l'originale et toutes les lectures
	// échouent ensuite (« source servie remplacée »).
	st.res.cached(ctx, v)
	src := st.res.servedHash(v)
	return st.files.get(v.id, src,
		func() int64 { return int64(v.size) },
		func(total int64) {
			if uint64(total) != v.size {
				v.size = uint64(total)
				notifyContent(f)
			}
			v.sizeExact = true
		},
		func(ctx context.Context, fresh bool) (string, error) {
			// Une autre source a d'autres octets : jamais dans les blocs de celle-ci.
			if st.res.servedHash(v) != src {
				return "", errSourceChanged
			}
			return st.res.resolve(ctx, v, fresh)
		},
		ref)
}

func callerPID(ctx context.Context) int {
	if ctx.Value(httpCallerKey{}) != nil {
		return 0
	}
	if caller, ok := fuse.FromContext(ctx); ok {
		return int(caller.Pid)
	}
	return 0
}

func callerComm(ctx context.Context) string {
	if c, ok := ctx.Value(httpCallerKey{}).(string); ok {
		return c // service HTTP local (httpfs.go)
	}
	caller, ok := fuse.FromContext(ctx)
	if !ok {
		return "?"
	}
	comm, err := procComm(caller.Pid)
	if err != nil {
		return fmt.Sprintf("pid %d", caller.Pid)
	}
	return comm
}

func (f *fileNode) Open(ctx context.Context, flags uint32) (fs.FileHandle, uint32, syscall.Errno) {
	if flags&(syscall.O_WRONLY|syscall.O_RDWR|syscall.O_TRUNC|syscall.O_APPEND) != 0 {
		return nil, 0, syscall.EROFS
	}
	comm := callerComm(ctx)
	if !f.st.isArmed(f.v.id) {
		first, summary := refusals.note(f.v.id, comm, time.Now())
		if summary != "" {
			log.Print(summary)
		}
		if first {
			log.Printf("refus open %s %q par %s : non armé (les suivants sont résumés toutes les heures)", f.v.id, f.v.name, comm)
		}
		stats.noteOpenRefused(f.v.name, comm, "ouverture sans armement")
		return nil, 0, syscall.EACCES
	}
	if !f.st.cfg.allowComm.MatchString(comm) {
		log.Printf("refus open %s par %s : processus non autorisé", f.v.id, comm)
		stats.noteOpenRefused(f.v.name, comm, "programme non autorisé")
		return nil, 0, syscall.EACCES
	}
	stats.noteOpen(f.v.id, comm, callerPID(ctx), f.v.size)
	return &handle{st: f.st, v: f.v, rf: f.remote(ctx, true), last: -1}, fuse.FOPEN_DIRECT_IO, 0
}

type handle struct {
	st *state
	v  *version
	rf *remoteFile
	mu sync.Mutex
	// last : dernier bloc lu par cette ouverture (-1 avant la première lecture) ; une lecture
	// qui le suit déclenche la lecture anticipée, un saut non.
	last     int64
	released bool
}

var (
	_ = (fs.FileReader)((*handle)(nil))
	_ = (fs.FileReleaser)((*handle)(nil))
)

func (h *handle) Release(ctx context.Context) syscall.Errno {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.released {
		h.released = true
		h.st.files.release(h.rf)
	}
	return 0
}

// Read lit dans les blocs partagés du fichier ; aucun verrou n'est tenu pendant l'attente
// réseau (une fermeture n'attend jamais un flux bloqué).
func (h *handle) Read(ctx context.Context, dest []byte, off int64) (fuse.ReadResult, syscall.Errno) {
	first := off / blockSize
	h.mu.Lock()
	sequential := h.last >= 0 && first >= h.last && first <= h.last+2
	h.mu.Unlock()
	t0 := time.Now()
	n, err := h.rf.readAt(ctx, dest, off, sequential, h)
	if n > 0 {
		h.mu.Lock()
		h.last = (off + int64(n) - 1) / blockSize
		h.mu.Unlock()
		stats.noteRead(h.v.id, n, off+int64(n), time.Since(t0))
	}
	if err != nil && !errors.Is(err, io.EOF) && n == 0 {
		if ctx.Err() == nil {
			log.Printf("lecture %s offset %d : %v", h.v.id, off, redactErr(err))
			stats.noteReadError(h.v.id, err)
		}
		return nil, syscall.EIO
	}
	return fuse.ReadResultData(dest[:n]), 0
}

// ---------------------------------------------------------------- main

// loadAll lit films et séries dans la base StreamFusion et applique la sélection des versions.
func loadAll(ctx context.Context, cfg config) ([]*movie, []*show, error) {
	t0 := time.Now()
	community.refresh(ctx, cfg.dsn)
	movies, err := loadMovies(ctx, cfg)
	if err != nil {
		return nil, nil, err
	}
	nv := 0
	for _, m := range movies {
		nv += len(m.versions)
	}
	log.Printf("%d films, %d versions chargés en %s", len(movies), nv, time.Since(t0).Round(time.Millisecond))

	var shows []*show
	if cfg.series {
		t1 := time.Now()
		shows, err = loadSeries(ctx, cfg)
		if err != nil {
			return nil, nil, err
		}
		ne, nsv := 0, 0
		for _, sh := range shows {
			for _, vs := range sh.seasons {
				nsv += len(vs)
			}
			ne += sh.episodes
		}
		log.Printf("%d séries, %d épisodes, %d versions d'épisodes chargés en %s", len(shows), ne, nsv, time.Since(t1).Round(time.Millisecond))
	}
	initOrig(movies, shows)
	stats.noteLoad(movies, shows, time.Since(t0))
	return movies, shows, nil
}

func main() {
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	cfg := loadConfig()
	ctx := context.Background()
	startPprof()

	knownPath := os.Getenv("SFFS_KNOWN_CACHE")
	if knownPath == "" {
		knownPath = os.Getenv("HOME") + "/silo-test/run/known-cached.json"
	}
	loadKnown(knownPath)
	dataDir := filepath.Dir(knownPath)
	gate.strict = cfg.strict
	configureGate(cfg.alkoOnly, envOr("SFFS_UNLOCK_FILE", filepath.Join(dataDir, "unlocked.json")))
	if _, musicOn := loadMusicConf(dataDir); cfg.alkoOnly || musicOn {
		startUnlockSocket(os.Getenv("SFFS_API_SOCKET"))
	}
	configureCommunity()
	configureValidation(cfg, dataDir)
	configureUsenet(cfg, dataDir)
	configureRequests(envOr("SFFS_REQUESTS_FILE", filepath.Join(dataDir, "requests.json")))

	wc := loadWatchConfig()
	stats.watchEvery = wc.every
	ui := startUI(cfg, wc, filepath.Dir(knownPath))
	wm, err := watermark(ctx, cfg.dsn) // avant le chargement : rien n'est perdu entre les deux
	if err != nil {
		log.Fatal(err)
	}
	var fps map[titleKey]titleFP
	fpWithAvailability = cfg.cachedOnly
	if wc.every > 0 {
		if fps, err = allFingerprints(ctx, cfg.dsn); err != nil {
			log.Fatal(err)
		}
	}
	movies, shows, err := loadAll(ctx, cfg)
	if err != nil {
		log.Fatal(err)
	}
	if os.Getenv("SFFS_DRY_RUN") == "1" {
		if os.Getenv("SFFS_DRY_LIST") == "1" { // liste des versions retenues par film
			for _, m := range movies {
				for _, v := range m.versions {
					log.Printf("%s | %s | remux=%v | %s", m.dirName, v.bucket, v.remux, v.name)
				}
			}
		}
		log.Printf("SFFS_DRY_RUN=1 : pas de montage")
		return
	}

	st := &state{
		cfg:   cfg,
		res:   newResolver(cfg),
		data:  &http.Client{Transport: dataTransportWithUsenet()},
		armed: map[string]time.Time{},
	}
	st.res.links = newLinkGuard(st.isArmed, filepath.Join(dataDir, "links.json"))
	st.files = newStreamFiles(loadStreamTuning(), st.data)
	root := &rootNode{st: st, movies: movies, shows: shows}
	catalogRoot = root
	go valid.loop()
	silo := newSiloNotifier(wc)
	st.silo = silo
	go root.reloadLoop(cfg.reload, silo)
	if wc.every > 0 {
		go root.watchLoop(wc, wm, fps, silo)
	}
	go community.loop(ctx, cfg.dsn)
	// Le chargement initial a alloué plusieurs fois le catalogue final : rendre au système la
	// mémoire libérée plutôt que la garder réservée jusqu'au prochain rechargement.
	debug.FreeOSMemory()
	sec := time.Minute
	serveHTTP := func() {
		if addr := os.Getenv("SFFS_HTTP"); addr != "" {
			if err := startHTTPFS(addr, filepath.Join(dataDir, "http-key"), st, root.EmbeddedInode()); err != nil {
				log.Fatalf("service HTTP local : %v", err)
			}
		}
	}
	if cfg.noMount {
		if os.Getenv("SFFS_HTTP") == "" {
			log.Fatal("SFFS_NO_MOUNT=1 demande SFFS_HTTP")
		}
		fs.NewNodeFS(root, &fs.Options{EntryTimeout: &sec, AttrTimeout: &sec}) // même arborescence, sans noyau
		startMusic(ctx, root.EmbeddedInode(), st, silo, dataDir)
		serveHTTP()
		stats.setPhase("service HTTP local")
		ui.setState(st, root)
		go silo.libraryLoop(cfg.series)
		go silo.healLoop(5 * time.Minute)
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
		<-sig
		log.Printf("arrêt")
		return
	}
	server, err := fs.Mount(cfg.mount, root, &fs.Options{
		MountOptions: fuse.MountOptions{
			FsName:       "sffs",
			Name:         "sffs",
			SyncRead:     true, // lectures dans l'ordre : un seul flux HTTP par ouverture
			MaxReadAhead: 1 << 20,
			MaxWrite:     1 << 20,
			// Les lectures sont servies depuis la mémoire (ReadResultData) : le splice n'apporte
			// rien et échoue sur les lectures de 1 Mio (« trySplice … max pipe size »), une ligne
			// de journal par lecture.
			DisableSplice: true,
			// SFFS_ALLOW_OTHER=1 : fichiers lisibles par les autres utilisateurs (ex. Silo lancé sous
			// un autre UID dans Docker). Pour un utilisateur non root, demande user_allow_other
			// dans /etc/fuse.conf.
			AllowOther: os.Getenv("SFFS_ALLOW_OTHER") == "1",
			Options:    platformMountOptions(),
		},
		EntryTimeout: &sec,
		AttrTimeout:  &sec,
	})
	if err != nil {
		log.Fatalf("montage %s: %v", cfg.mount, err)
	}
	log.Printf("monté sur %s", cfg.mount)
	startMusic(ctx, root.EmbeddedInode(), st, silo, dataDir)
	serveHTTP()
	stats.setPhase("monté")
	ui.setState(st, root)
	go silo.libraryLoop(cfg.series)
	go silo.healLoop(5 * time.Minute)
	go selfCheck(cfg.mount)

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sig
		log.Printf("démontage")
		// Une copie du montage dans un conteneur (propagation rslave) peut retenir la connexion
		// FUSE : Wait ne rendrait jamais la main. On s'arrête quand même.
		time.AfterFunc(15*time.Second, func() {
			log.Printf("démontage incomplet (montage encore tenu ailleurs) : arrêt")
			os.Exit(0)
		})
		server.Unmount()
	}()
	server.Wait()
}
