package main

// Cache AllDebrid, sans rien télécharger : on lit la liste de sources Stremio de StreamFusion
// pour le titre (ou l'épisode). StreamFusion y marque « ⚡instant » les torrents prêts chez le
// débrideur (il le vérifie lui-même, puis supprime aussitôt ses magnets de test).
//
//   - Une version marquée instant est lue telle quelle.
//   - Sinon, sffs la remplace pour cette lecture par une source instant de la même qualité (ou
//     de la plus proche, comme stremfin) : la lecture démarre sans téléchargement.
//   - Sans aucune source instant, la version est « hors cache » : sffs n'appelle jamais
//     /playback, qui lancerait le téléchargement, et Silo bascule sur une autre version.
//
// Les torrents vus instant sont retenus sur disque (known) : au rechargement suivant, la
// sélection les place en tête, pour que les versions proposées par Silo soient en cache.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

var errNotCached = errors.New("pas en cache chez le débrideur")

const cacheTTL = 10 * time.Minute

// streamSrc est une source de la liste StreamFusion.
type streamSrc struct {
	hash    string
	instant bool
	bucket  string
	path    string // /playback/<config>/<requête>, à appeler sur SF_BASE
	file    string
	remux   bool
	size    int64 // taille annoncée (fichiers des Alkodiques), 0 si inconnue
	season  int   // remplaçante Usenet : saison telle que sa release la nomme
}

type cacheEntry struct {
	at      time.Time
	srcs    []streamSrc
	instant map[string]bool
	err     error
	done    chan struct{}
}

type cacheChecker struct {
	mu      sync.Mutex
	entries map[string]*cacheEntry
	client  *http.Client
}

func (r *resolver) streamKey(v *version) (kind, id string) {
	if v.mediaType == "series" {
		return "series", fmt.Sprintf("%s:%d:%d", v.imdb, v.season, v.episode)
	}
	return "movie", v.imdb
}

func (r *resolver) entry(v *version) *cacheEntry {
	kind, id := r.streamKey(v)
	key := kind + "/" + id
	cc := r.cc
	cc.mu.Lock()
	e := cc.entries[key]
	if e != nil {
		select {
		case <-e.done:
			if time.Since(e.at) > cacheTTL || e.err != nil {
				e = nil
			}
		default: // requête en cours : on l'attendra
		}
	}
	if e == nil {
		e = &cacheEntry{done: make(chan struct{})}
		cc.entries[key] = e
		cc.mu.Unlock()
		e.srcs, e.err = cc.fetch(r.cfg, kind, id)
		e.instant = map[string]bool{}
		var instant []string
		for _, s := range e.srcs {
			if s.instant {
				e.instant[s.hash] = true
				instant = append(instant, s.hash)
			}
		}
		e.at = time.Now()
		close(e.done)
		if e.err != nil {
			log.Printf("cache %s : %v", key, e.err)
		} else {
			log.Printf("cache %s : %d sources, %d en cache", key, len(e.srcs), len(instant))
			known.record(key, torrentsOnly(instant))
		}
		return e
	}
	cc.mu.Unlock()
	<-e.done
	return e
}

var fallbackBuckets = map[string][]string{
	"2160":    {"2160", "1080", "720", "480", "unknown"},
	"1080":    {"1080", "720", "2160", "480", "unknown"},
	"720":     {"720", "1080", "480", "2160", "unknown"},
	"480":     {"480", "720", "1080", "2160", "unknown"},
	"unknown": {"1080", "720", "2160", "480", "unknown"},
}

// cached indique si la version peut être lue sans téléchargement, en la remplaçant si besoin
// par une source en cache de qualité proche, ou à défaut par une release Usenet (usenet.go) :
// comme Ether cherche une source au moment de la lecture, un épisode présenté reste lisible même
// quand son torrent n'est plus dans le cache du débrideur.
func (r *resolver) cached(ctx context.Context, v *version) bool {
	if r.cachedDebrid(ctx, v) {
		return true
	}
	if isUsenet(v) {
		return false
	}
	s := usenet.substitute(ctx, v)
	if s == nil {
		return false
	}
	r.mu.Lock()
	v.sub = s
	v.sizeExact = false // taille réelle apprise à l'armement
	delete(r.cache, v.id)
	r.mu.Unlock()
	log.Printf("substitution %s %q -> Usenet %q (%s)", v.id, v.name, s.file, s.bucket)
	stats.playStatus(v.id, "substitution", s.file, s.bucket, s.hash)
	return true
}

// subOf : remplaçante actuelle de v (nil si aucune).
func (r *resolver) subOf(v *version) *streamSrc {
	r.mu.Lock()
	defer r.mu.Unlock()
	return v.sub
}

func isUsenetSub(s *streamSrc) bool { return s != nil && strings.HasPrefix(s.hash, usenetPrefix) }

const alkoDownTTL = 6 * time.Hour

// isAlkoDown : fichier des Alkodiques mis de côté après un échec de lien.
func (r *resolver) isAlkoDown(v *version) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	t, ok := r.alkoDown[v.infoHash]
	if ok && time.Since(t) > alkoDownTTL {
		delete(r.alkoDown, v.infoHash)
		return false
	}
	return ok
}

// usenetDown : release Usenet morte, ou dont le NZB vient d'être refusé (même mise de côté que
// pour les Alkodiques).
func (r *resolver) usenetDown(v *version) bool {
	return isUsenet(v) && (r.isAlkoDown(v) || !usenet.playable(v))
}

// sourceDown : la source d'origine de v est mise de côté.
func (r *resolver) sourceDown(v *version) bool {
	return isAlko(v) && r.isAlkoDown(v) || r.usenetDown(v)
}

func (r *resolver) cachedDebrid(ctx context.Context, v *version) bool {
	alkoDown := isAlko(v) && r.isAlkoDown(v)
	if isAlko(v) && !alkoDown { // stocké chez AllDebrid : toujours lisible
		if v.sub != nil { // remplaçante d'un échec passé : retour au fichier
			r.mu.Lock()
			v.sub = nil
			v.size, v.sizeExact = v.origSize, v.origExact
			delete(r.cache, v.id)
			r.mu.Unlock()
		}
		stats.playStatus(v.id, "cache", "", "")
		return true
	}
	if (alkoDown || r.usenetDown(v)) && len(v.spares) > 0 { // un autre fichier des Alkodiques du même titre (alko.go)
		r.mu.Lock()
		ok := r.useAlkoSpare(v)
		r.mu.Unlock()
		if ok {
			return true
		}
	}
	if isUsenet(v) { // lu à la demande par InfiniDysk, sauf release retenue comme morte
		r.mu.Lock()
		if v.sub != nil { // réserve qui ne sert plus : retour à la release
			v.sub = nil
			v.size, v.sizeExact = v.origSize, v.origExact
			delete(r.cache, v.id)
		}
		r.mu.Unlock()
		ok := usenet.playable(v)
		if !ok {
			stats.playStatus(v.id, "uncached", "", "")
		}
		return ok
	}
	if r.cfg.strict && !isAlko(v) { // torrent validé chez AllDebrid, sinon rien (validate.go)
		if valid.file(v) == nil {
			stats.playStatus(v.id, "uncached", "", "")
			return false
		}
		stats.playStatus(v.id, "cache", "", "")
		return true
	}
	if r.cfg.strict && isUsenetSub(r.subOf(v)) && !usenet.isDead(strings.TrimPrefix(r.subOf(v).hash, usenetPrefix)) {
		return true // remplaçante Usenet déjà choisie : mêmes octets
	}
	if r.cfg.strict { // aucun torrent, même en remplacement : une release Usenet ou rien (gate.go)
		stats.playStatus(v.id, "uncached", "", "")
		return false
	}
	if v.imdb == "" {
		stats.playStatus(v.id, "no_imdb", "", "") // sans IMDb, pas de liste StreamFusion à consulter
		return false
	}
	e := r.entry(v)
	if e.err != nil {
		stats.playStatus(v.id, "list_error", "", "")
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	// Une remplaçante Usenet reste servie tant que sa release n'est pas morte (mêmes octets).
	if isUsenetSub(v.sub) {
		if !usenet.isDead(strings.TrimPrefix(v.sub.hash, usenetPrefix)) {
			stats.playStatus(v.id, "substitution", v.sub.file, v.sub.bucket, v.sub.hash)
			return true
		}
		v.sub = nil
		v.size, v.sizeExact = v.origSize, v.origExact
		delete(r.cache, v.id)
	}
	// Une remplaçante encore en cache reste servie, même si la liste rafraîchie annonce de
	// nouveau l'original : revenir à lui en cours de lecture change la taille et les octets du
	// fichier (le lecteur s'arrête : « byte ranges with other bytes »), et l'original avait été
	// remplacé parce que le débrideur l'avait démenti, alors que la liste le disait en cache.
	if v.sub != nil && e.instant[v.sub.hash] {
		stats.playStatus(v.id, "substitution", v.sub.file, v.sub.bucket, v.sub.hash)
		return true
	}
	if e.instant[v.infoHash] && !alkoDown {
		if v.sub != nil { // la remplaçante n'est plus en cache : on revient à l'original
			v.sub = nil
			v.size, v.sizeExact = v.origSize, v.origExact
			delete(r.cache, v.id)
		}
		stats.playStatus(v.id, "cache", "", "")
		return true
	}
	// Pas vérifié par StreamFusion (hors de sa liste) mais vu en cache par la communauté.
	if communityFallback(e, v.infoHash) {
		if v.sub != nil {
			v.sub = nil
			v.size, v.sizeExact = v.origSize, v.origExact
			delete(r.cache, v.id)
		}
		log.Printf("cache communautaire : %s %q joué tel quel (non vérifié par StreamFusion)", v.id, v.name)
		stats.playStatus(v.id, "community", "", "")
		return true
	}
	// Un torrent jumeau (même fichier, regroupé par mergeSameFile) en cache : rien ne change pour Silo.
	for _, h := range v.twins {
		if !e.instant[h] {
			continue
		}
		for i := range e.srcs {
			if e.srcs[i].hash == h {
				s := e.srcs[i]
				log.Printf("substitution %s %q -> %s (même fichier, autre torrent)", v.id, v.name, short8(h))
				v.sub = &s
				delete(r.cache, v.id)
				stats.playStatus(v.id, "substitution", s.file, s.bucket, s.hash)
				return true
			}
		}
	}
	// Le même fichier (même taille, à l'octet) chez les Alkodiques : remplaçante idéale.
	if v.origExact {
		for i := range e.srcs {
			s := e.srcs[i]
			if s.instant && s.size > 0 && uint64(s.size) == v.origSize && s.hash != v.infoHash {
				log.Printf("substitution %s %q -> %s %q (%s, même fichier)", v.id, v.name, short8(s.hash), s.file, s.bucket)
				v.sub = &s
				v.sizeExact = false
				delete(r.cache, v.id)
				stats.playStatus(v.id, "substitution", s.file, s.bucket, s.hash)
				return true
			}
		}
	}
	// Un REMUX hors cache est remplacé d'abord par un autre REMUX en cache de même qualité.
	for i := range e.srcs {
		s := e.srcs[i]
		if v.remux && s.instant && s.remux && s.bucket == v.bucket && s.hash != v.infoHash {
			log.Printf("substitution %s %q -> %s %q (%s, remux)", v.id, v.name, short8(s.hash), s.file, s.bucket)
			v.sub = &s
			v.sizeExact = false
			delete(r.cache, v.id)
			stats.playStatus(v.id, "substitution", s.file, s.bucket, s.hash)
			return true
		}
	}
	orig := codecOfVersion(v)
	for _, b := range fallbackBuckets[v.bucket] {
		best := -1
		for i := range e.srcs {
			s := e.srcs[i]
			if s.instant && s.hash != v.infoHash && s.bucket == b && (best < 0 || substituteRank(orig, s.file) < substituteRank(orig, e.srcs[best].file)) {
				best = i
			}
		}
		if best >= 0 {
			s := e.srcs[best]
			log.Printf("substitution %s %q -> %s %q (%s)", v.id, v.name, short8(s.hash), s.file, b)
			v.sub = &s
			v.sizeExact = false // taille réelle apprise juste après
			delete(r.cache, v.id)
			stats.playStatus(v.id, "substitution", s.file, b, s.hash)
			return true
		}
	}
	stats.playStatus(v.id, "uncached", "", "")
	return false
}

var (
	reAV1  = regexp.MustCompile(`(?i)\bav1\b`)
	reHEVC = regexp.MustCompile(`(?i)(x265|h\.?265|hevc)`)
	reAVC  = regexp.MustCompile(`(?i)(x264|h\.?264|\bavc\b)`)
)

// codecOfName devine le codec vidéo d'une release d'après son nom (vide si inconnu).
func codecOfName(name string) string {
	switch {
	case reAV1.MatchString(name):
		return "av1"
	case reHEVC.MatchString(name):
		return "hevc"
	case reAVC.MatchString(name):
		return "h264"
	}
	return ""
}

func codecOfVersion(v *version) string {
	var pi probeInfo
	if json.Unmarshal(v.probeJSON, &pi) == nil && pi.CodecVideo != "" {
		return pi.CodecVideo
	}
	return codecOfName(v.name)
}

// substituteRank classe les remplaçantes d'une même qualité (plus petit = préférée) : même codec
// que l'original, puis H.264/HEVC, l'AV1 en dernier (peu de lecteurs le décodent en matériel,
// Apple TV compris), sauf si l'original est lui-même en AV1. À égalité, l'ordre de StreamFusion.
func substituteRank(orig, file string) int {
	c := codecOfName(file)
	switch {
	case c != "" && c == orig:
		return 0
	case c == "h264" || c == "hevc":
		return 1
	case c == "":
		return 2
	}
	return 3 // av1 (ou autre) alors que l'original ne l'est pas
}

// servedHash renvoie le hash du torrent réellement lu pour cette version (la remplaçante s'il y en a une).
func (r *resolver) servedHash(v *version) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if v.sub != nil {
		return v.sub.hash
	}
	return v.infoHash
}

// substituted indique si la version est actuellement servie par une autre source.
func (r *resolver) substituted(v *version) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return v.sub != nil
}

// markUncached retire une source de la liste « en cache » (StreamFusion s'est trompé).
func (r *resolver) markUncached(v *version) {
	kind, id := r.streamKey(v)
	hash := v.infoHash
	r.mu.Lock()
	if v.sub != nil {
		hash = v.sub.hash
		v.sub = nil
	}
	r.mu.Unlock()
	community.drop(hash) // démenti par la lecture
	stats.playStatus(v.id, "denied", "", "")
	r.cc.mu.Lock()
	if e := r.cc.entries[kind+"/"+id]; e != nil {
		select {
		case <-e.done:
			delete(e.instant, hash)
			for i := range e.srcs {
				if e.srcs[i].hash == hash {
					e.srcs[i].instant = false
				}
			}
		default:
		}
	}
	r.cc.mu.Unlock()
}

var resInName = regexp.MustCompile(`(?i)(2160p|4k|1080p|720p|576p|480p)`)

func (cc *cacheChecker) fetch(cfg config, kind, id string) (_ []streamSrc, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	t0 := time.Now()
	defer func() { stats.noteList(time.Since(t0), err) }()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/%s/stream/%s/%s.json", cfg.base, cfg.streamCfg, kind, id), nil)
	resp, err := cc.client.Do(req)
	if err != nil {
		return nil, redactErr(err) // l'URL porte la configuration de l'addon
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("statut %d", resp.StatusCode)
	}
	var d struct {
		Streams []struct {
			Name          string `json:"name"`
			Description   string `json:"description"`
			URL           string `json:"url"`
			InfoHash      string `json:"infoHash"`
			BehaviorHints struct {
				VideoSize int64  `json:"videoSize"`
				Filename  string `json:"filename"`
			} `json:"behaviorHints"`
		} `json:"streams"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&d); err != nil {
		return nil, err
	}
	var out []streamSrc
	for _, s := range d.Streams {
		h := strings.ToLower(strings.TrimSpace(s.InfoHash))
		u, perr := url.Parse(s.URL)
		if perr != nil || !strings.HasPrefix(u.Path, "/playback/") {
			continue
		}
		file := s.BehaviorHints.Filename
		if h == "" {
			// Fichier des Alkodiques (déjà stocké chez AllDebrid, sans torrent) : remplaçante
			// possible, identifiée par son jeton.
			tok, ok := alkoToken(u.Path)
			if !ok {
				continue
			}
			h = alkoPrefix + tok
			if file == "" {
				file, _, _ = strings.Cut(s.Description, "\n")
				file = strings.TrimSpace(file)
			}
		}
		b := "unknown"
		if m := resInName.FindString(s.Name); m != "" {
			b = bucketOf(m, "")
		}
		out = append(out, streamSrc{
			hash:    h,
			instant: strings.Contains(strings.ToLower(s.Name), "instant"),
			bucket:  b,
			path:    u.EscapedPath(),
			file:    file,
			remux:   isRemux(s.Name, file),
			size:    s.BehaviorHints.VideoSize,
		})
	}
	return out, nil
}

// ---------------------------------------------------------------- cache appris

const knownTTL = 14 * 24 * time.Hour

type knownStore struct {
	path string
	mu   sync.Mutex
	m    map[string]map[string]int64 // clé de titre -> info_hash -> vu instant (unix)
}

var known = &knownStore{m: map[string]map[string]int64{}}

func loadKnown(path string) {
	known.path = path
	if b, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(b, &known.m)
	}
}

func (k *knownStore) record(key string, hashes []string) {
	if len(hashes) == 0 {
		return
	}
	now := time.Now().Unix()
	k.mu.Lock()
	if k.m[key] == nil {
		k.m[key] = map[string]int64{}
	}
	for _, h := range hashes {
		k.m[key][h] = now
	}
	b, err := json.Marshal(k.m)
	k.mu.Unlock()
	if err == nil && k.path != "" {
		tmp := k.path + ".tmp"
		if os.WriteFile(tmp, b, 0o600) == nil {
			_ = os.Rename(tmp, k.path)
		}
	}
}

// isKnown indique si le torrent a été vu en cache récemment pour ce titre.
func (k *knownStore) isKnown(key, hash string) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	t, ok := k.m[key][hash]
	return ok && time.Since(time.Unix(t, 0)) < knownTTL
}

// alkoPrefix identifie une source des Alkodiques (pas un hash de torrent).
const alkoPrefix = "alko:"

// alkoToken extrait le jeton d'un lien /playback/<config>/alko/<jeton> de StreamFusion.
func alkoToken(path string) (string, bool) {
	parts := strings.Split(strings.TrimPrefix(path, "/playback/"), "/")
	if len(parts) != 3 || parts[1] != "alko" || parts[2] == "" {
		return "", false
	}
	return parts[2], true
}

// torrentsOnly retire les sources des Alkodiques : la mémoire des torrents en cache
// (known) ne sert qu'à classer les versions, qui sont toutes des torrents.
func torrentsOnly(hashes []string) []string {
	out := hashes[:0:0]
	for _, h := range hashes {
		if !strings.HasPrefix(h, alkoPrefix) {
			out = append(out, h)
		}
	}
	return out
}
