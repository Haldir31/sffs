package main

// Musique Deezer : sous musique/, les albums Deezer choisis, présentés comme une bibliothèque
// musicale ordinaire (Artiste/Album (année)/NN - Titre.mp3 + cover.jpg).
//
//	SFFS_DEEZER_ARL / SFFS_DEEZER_ARL_FILE  session du compte Deezer (Premium : MP3 320)
//	SFFS_MUSIC=0                            désactive la musique même avec une ARL
//	SFFS_MUSIC_DIR                          nom du dossier (défaut musique)
//	SFFS_MUSIC_FILE                         sélection (défaut <données>/deezer-music.json)
//	SFFS_MUSIC_RELOAD                       relecture des discographies (défaut 24h)
//	SFFS_MUSIC_QUALITY=flac                 pistes en FLAC quand Deezer en a un (compte HiFi), sinon MP3
//
// La sélection (JSON) : {"followed_artists": true, "record_types": ["album","ep","single"],
// "artists": ["27"], "albums": ["302127"]}. Par défaut : la discographie des artistes suivis
// par le compte. Le socket d'API (POST /api/music/add) y ajoute un album ou un artiste.
//
// Comme pour les films, rien n'est lu chez Deezer avant une lecture : les tags, la durée et la
// taille exacte du MP3 sont dans user.sf.probe (lus par le scanner de Silo), et les octets ne
// sont servis (CDN Deezer, déchiffrés au fil de l'eau) qu'après user.sf.arm. Le flux est repris
// du lecteur OpenDeezer d'Ether-Remix (GPL-3), déjà porté dans Silo pour les bandes originales.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	dz "github.com/Cycl0o0/OpenDeezer/v3/sdk/deezer"
	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
)

// musicPrefix préfixe les dossiers musique signalés à Silo (siloNotifier).
var musicPrefix = envOr("SFFS_MUSIC_DIR", "musique") + "/"

// ---------------------------------------------------------------- configuration

type musicConf struct {
	arl      string
	dir      string
	selFile  string
	cacheDir string
	every    time.Duration
	flac     bool
}

func loadMusicConf(dataDir string) (musicConf, bool) {
	if os.Getenv("SFFS_MUSIC") == "0" {
		return musicConf{}, false
	}
	arl := strings.TrimSpace(os.Getenv("SFFS_DEEZER_ARL"))
	if arl == "" {
		if p := os.Getenv("SFFS_DEEZER_ARL_FILE"); p != "" {
			if b, err := os.ReadFile(p); err == nil {
				arl = strings.TrimSpace(string(b))
			}
		}
	}
	if arl == "" {
		return musicConf{}, false
	}
	c := musicConf{
		arl:      arl,
		dir:      strings.TrimSuffix(musicPrefix, "/"),
		selFile:  envOr("SFFS_MUSIC_FILE", filepath.Join(dataDir, "deezer-music.json")),
		cacheDir: filepath.Join(dataDir, "deezer-music"),
		every:    24 * time.Hour,
		flac:     strings.EqualFold(os.Getenv("SFFS_MUSIC_QUALITY"), "flac"),
	}
	if v := os.Getenv("SFFS_MUSIC_RELOAD"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			c.every = d
		}
	}
	return c, true
}

// ---------------------------------------------------------------- sélection

type musicSelection struct {
	FollowedArtists *bool    `json:"followed_artists,omitempty"`
	RecordTypes     []string `json:"record_types,omitempty"`
	Artists         []string `json:"artists,omitempty"`
	Albums          []string `json:"albums,omitempty"`
}

var musicSelMu sync.Mutex

func readMusicSelection(path string) musicSelection {
	musicSelMu.Lock()
	defer musicSelMu.Unlock()
	var sel musicSelection
	if b, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(b, &sel); err != nil {
			log.Printf("musique : sélection %s illisible : %v", path, err)
		}
	}
	return sel
}

func (s musicSelection) followed() bool { return s.FollowedArtists == nil || *s.FollowedArtists }

func (s musicSelection) types() map[string]bool {
	t := s.RecordTypes
	if len(t) == 0 {
		t = []string{"album", "ep", "single"}
	}
	out := map[string]bool{}
	for _, v := range t {
		out[strings.ToLower(strings.TrimSpace(v))] = true
	}
	return out
}

// addToMusicSelection ajoute un album ou un artiste ; false s'il y était déjà.
func addToMusicSelection(path, kind, id string) (bool, error) {
	musicSelMu.Lock()
	defer musicSelMu.Unlock()
	var sel musicSelection
	if b, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(b, &sel); err != nil {
			return false, fmt.Errorf("sélection illisible : %w", err)
		}
	}
	list := &sel.Albums
	if kind == "artist" {
		list = &sel.Artists
	}
	for _, v := range *list {
		if v == id {
			return false, nil
		}
	}
	*list = append(*list, id)
	b, _ := json.MarshalIndent(sel, "", "  ")
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return false, err
	}
	return true, os.Rename(tmp, path)
}

// ---------------------------------------------------------------- API Deezer

// dzAPI regroupe l'API interne (gw-light, session ARL : tailles des fichiers, artistes suivis)
// et l'API publique (discographies, fiches d'album).
type dzAPI struct {
	arl string
	hc  *http.Client

	mu    sync.Mutex
	token string
	uid   string

	paceMu sync.Mutex
	next   time.Time
}

func newDzAPI(arl string) *dzAPI {
	jar, _ := cookiejar.New(nil)
	u, _ := url.Parse("https://www.deezer.com")
	jar.SetCookies(u, []*http.Cookie{{Name: "arl", Value: arl, Path: "/", Domain: ".deezer.com"}})
	return &dzAPI{arl: arl, hc: &http.Client{Jar: jar, Timeout: 30 * time.Second}}
}

// scrub retire l'ARL d'un message d'erreur.
func (d *dzAPI) scrub(err error) error {
	if err == nil || d.arl == "" || !strings.Contains(err.Error(), d.arl) {
		return err
	}
	return errors.New(strings.ReplaceAll(err.Error(), d.arl, "[ARL]"))
}

// pace espace les appels (API publique : 50 requêtes / 5 s).
func (d *dzAPI) pace(ctx context.Context) error {
	d.paceMu.Lock()
	wait := time.Until(d.next)
	if wait < 0 {
		wait = 0
	}
	d.next = time.Now().Add(wait + 130*time.Millisecond)
	d.paceMu.Unlock()
	if wait == 0 {
		return nil
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (d *dzAPI) gwRaw(ctx context.Context, method, token string, body any) (json.RawMessage, error) {
	if err := d.pace(ctx); err != nil {
		return nil, err
	}
	q := url.Values{"method": {method}, "input": {"3"}, "api_version": {"1.0"}, "api_token": {token}}
	b, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://www.deezer.com/ajax/gw-light.php?"+q.Encode(), bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := d.hc.Do(req)
	if err != nil {
		return nil, d.scrub(err)
	}
	defer res.Body.Close()
	var out struct {
		Error   json.RawMessage `json:"error"`
		Results json.RawMessage `json:"results"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 64<<20)).Decode(&out); err != nil {
		return nil, fmt.Errorf("deezer %s : réponse illisible (%d)", method, res.StatusCode)
	}
	if e := strings.TrimSpace(string(out.Error)); e != "" && e != "[]" && e != "{}" && e != "null" {
		return nil, fmt.Errorf("deezer %s : %s", method, e)
	}
	return out.Results, nil
}

func (d *dzAPI) session(ctx context.Context) (string, string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.token != "" {
		return d.token, d.uid, nil
	}
	raw, err := d.gwRaw(ctx, "deezer.getUserData", "null", struct{}{})
	if err != nil {
		return "", "", err
	}
	var ud struct {
		CheckForm string `json:"checkForm"`
		User      struct {
			ID json.Number `json:"USER_ID"`
		} `json:"USER"`
	}
	if err := json.Unmarshal(raw, &ud); err != nil || ud.CheckForm == "" {
		return "", "", errors.New("deezer : session refusée")
	}
	if ud.User.ID == "" || ud.User.ID == "0" {
		return "", "", errors.New("deezer : session (ARL) refusée ou expirée")
	}
	d.token, d.uid = ud.CheckForm, ud.User.ID.String()
	return d.token, d.uid, nil
}

// gw appelle l'API interne ; un jeton périmé est renouvelé une fois.
func (d *dzAPI) gw(ctx context.Context, method string, body, out any) error {
	for attempt := 0; ; attempt++ {
		token, _, err := d.session(ctx)
		if err != nil {
			return err
		}
		raw, err := d.gwRaw(ctx, method, token, body)
		if err != nil && attempt == 0 && strings.Contains(err.Error(), "VALID_TOKEN_REQUIRED") {
			d.mu.Lock()
			d.token = ""
			d.mu.Unlock()
			continue
		}
		if err != nil {
			return err
		}
		return json.Unmarshal(raw, out)
	}
}

// public lit l'API publique ; une limite atteinte (code 4) est réessayée.
func (d *dzAPI) public(ctx context.Context, path string, out any) error {
	for attempt := 0; ; attempt++ {
		if err := d.pace(ctx); err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.deezer.com"+path, nil)
		if err != nil {
			return err
		}
		res, err := d.hc.Do(req)
		if err != nil {
			return err
		}
		b, err := io.ReadAll(io.LimitReader(res.Body, 32<<20))
		res.Body.Close()
		if err != nil {
			return err
		}
		var e struct {
			Error *struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(b, &e)
		if e.Error != nil {
			if e.Error.Code == 4 && attempt < 3 {
				time.Sleep(time.Duration(attempt+1) * 2 * time.Second)
				continue
			}
			return fmt.Errorf("deezer %s : %s (%d)", path, e.Error.Message, e.Error.Code)
		}
		return json.Unmarshal(b, out)
	}
}

// ---------------------------------------------------------------- catalogue

type dzTrack struct {
	ID       string  `json:"id"`
	Title    string  `json:"title"`
	Artist   string  `json:"artist"`
	Track    int     `json:"track"`
	Disc     int     `json:"disc"`
	Duration int     `json:"duration"`
	Size     int64   `json:"size"`
	Format   string  `json:"format"`         // MP3_320 ou MP3_128
	Flac     int64   `json:"flac,omitempty"` // taille du FLAC, 0 si Deezer n'en a pas
	ISRC     string  `json:"isrc,omitempty"`
	Explicit bool    `json:"explicit,omitempty"`
	Gain     float64 `json:"gain,omitempty"`
}

type dzAlbum struct {
	ID         string    `json:"id"`
	Title      string    `json:"title"`
	Artist     string    `json:"artist"`
	ArtistID   string    `json:"artist_id"`
	Date       string    `json:"date"`
	RecordType string    `json:"record_type"`
	Genre      string    `json:"genre,omitempty"`
	Label      string    `json:"label,omitempty"`
	Cover      string    `json:"cover,omitempty"` // md5 de l'image Deezer
	UPC        string    `json:"upc,omitempty"`
	Tracks     []dzTrack `json:"tracks"`
	Fetched    time.Time `json:"fetched"`
	V          int       `json:"v,omitempty"` // dzAlbumV à la lecture : une fiche plus ancienne est relue
}

// dzAlbumV : version des fiches gardées sur disque (1 : taille des FLAC).
const dzAlbumV = 1

// stale : fiche à relire chez Deezer.
func (a *dzAlbum) stale() bool { return a.V < dzAlbumV || time.Since(a.Fetched) > albumTTL }

// served renvoie la piste telle qu'elle est présentée : en FLAC si demandé et disponible.
func (t dzTrack) served(flac bool) *dzTrack {
	if flac && t.Flac > 0 {
		t.Size, t.Format = t.Flac, "FLAC"
	}
	return &t
}

func (t *dzTrack) ext() string {
	if t.Format == "FLAC" {
		return ".flac"
	}
	return ".mp3"
}

type dzDisco struct {
	Name    string    `json:"name"`
	Albums  []string  `json:"albums"`
	Fetched time.Time `json:"fetched"`
}

type musicCache struct {
	Albums map[string]*dzAlbum `json:"albums"`
	Discos map[string]*dzDisco `json:"discos"`
}

const (
	albumTTL = 30 * 24 * time.Hour // une fiche d'album change rarement
	discoTTL = 20 * time.Hour      // une discographie s'allonge : relue à chaque passage quotidien
)

func (m *musicLib) loadCache() *musicCache {
	c := &musicCache{Albums: map[string]*dzAlbum{}, Discos: map[string]*dzDisco{}}
	if b, err := os.ReadFile(filepath.Join(m.conf.cacheDir, "catalog.json")); err == nil {
		_ = json.Unmarshal(b, c)
	}
	if c.Albums == nil {
		c.Albums = map[string]*dzAlbum{}
	}
	if c.Discos == nil {
		c.Discos = map[string]*dzDisco{}
	}
	return c
}

func (m *musicLib) saveCache(c *musicCache) {
	b, err := json.Marshal(c)
	if err != nil {
		return
	}
	p := filepath.Join(m.conf.cacheDir, "catalog.json")
	if err := os.WriteFile(p+".tmp", b, 0o600); err == nil {
		_ = os.Rename(p+".tmp", p)
	}
}

func (d *dzAPI) followedArtists(ctx context.Context) ([]string, error) {
	_, uid, err := d.session(ctx)
	if err != nil {
		return nil, err
	}
	var page struct {
		Tab struct {
			Artists struct {
				Data []struct {
					ID json.Number `json:"ART_ID"`
				} `json:"data"`
			} `json:"artists"`
		} `json:"TAB"`
	}
	if err := d.gw(ctx, "deezer.pageProfile", map[string]any{"user_id": uid, "tab": "artists", "nb": 2000}, &page); err != nil {
		return nil, err
	}
	var ids []string
	for _, a := range page.Tab.Artists.Data {
		ids = append(ids, a.ID.String())
	}
	return ids, nil
}

func (d *dzAPI) discography(ctx context.Context, artistID string, types map[string]bool) (*dzDisco, error) {
	var art struct {
		Name string `json:"name"`
	}
	if err := d.public(ctx, "/artist/"+url.PathEscape(artistID), &art); err != nil {
		return nil, err
	}
	out := &dzDisco{Name: art.Name, Fetched: time.Now()}
	next := "/artist/" + url.PathEscape(artistID) + "/albums?limit=100"
	for next != "" {
		var page struct {
			Data []struct {
				ID         json.Number `json:"id"`
				RecordType string      `json:"record_type"`
			} `json:"data"`
			Next string `json:"next"`
		}
		if err := d.public(ctx, next, &page); err != nil {
			return nil, err
		}
		for _, a := range page.Data {
			if types[strings.ToLower(a.RecordType)] {
				out.Albums = append(out.Albums, a.ID.String())
			}
		}
		next = strings.TrimPrefix(page.Next, "https://api.deezer.com")
		if len(out.Albums) > 2000 {
			break
		}
	}
	return out, nil
}

func (d *dzAPI) album(ctx context.Context, id string) (*dzAlbum, error) {
	var pub struct {
		Title       string `json:"title"`
		ReleaseDate string `json:"release_date"`
		RecordType  string `json:"record_type"`
		Label       string `json:"label"`
		MD5         string `json:"md5_image"`
		UPC         string `json:"upc"`
		Artist      struct {
			ID   json.Number `json:"id"`
			Name string      `json:"name"`
		} `json:"artist"`
		Genres struct {
			Data []struct {
				Name string `json:"name"`
			} `json:"data"`
		} `json:"genres"`
	}
	if err := d.public(ctx, "/album/"+url.PathEscape(id), &pub); err != nil {
		return nil, err
	}
	var songs struct {
		Data []struct {
			ID       json.Number `json:"SNG_ID"`
			Title    string      `json:"SNG_TITLE"`
			Version  string      `json:"VERSION"`
			Artist   string      `json:"ART_NAME"`
			Track    json.Number `json:"TRACK_NUMBER"`
			Disc     json.Number `json:"DISK_NUMBER"`
			Duration json.Number `json:"DURATION"`
			Size320  json.Number `json:"FILESIZE_MP3_320"`
			Size128  json.Number `json:"FILESIZE_MP3_128"`
			Flac     json.Number `json:"FILESIZE_FLAC"`
			ISRC     string      `json:"ISRC"`
			Gain     json.Number `json:"GAIN"`
			Explicit json.Number `json:"EXPLICIT_LYRICS"`
			Artists  []struct {
				Name string `json:"ART_NAME"`
			} `json:"ARTISTS"`
		} `json:"data"`
	}
	if err := d.gw(ctx, "song.getListByAlbum", map[string]any{"alb_id": id, "nb": -1}, &songs); err != nil {
		return nil, err
	}
	a := &dzAlbum{ID: id, Title: strings.TrimSpace(pub.Title), Artist: strings.TrimSpace(pub.Artist.Name), ArtistID: pub.Artist.ID.String(),
		Date: pub.ReleaseDate, RecordType: pub.RecordType, Label: pub.Label, Cover: pub.MD5, UPC: pub.UPC, Fetched: time.Now(), V: dzAlbumV}
	if len(pub.Genres.Data) > 0 {
		a.Genre = pub.Genres.Data[0].Name
	}
	for _, s := range songs.Data {
		t := dzTrack{ID: s.ID.String(), Title: strings.TrimSpace(s.Title), Artist: strings.TrimSpace(s.Artist), ISRC: s.ISRC}
		if v := strings.TrimSpace(s.Version); v != "" && !strings.Contains(strings.ToLower(t.Title), strings.ToLower(v)) {
			t.Title += " " + v
		}
		if len(s.Artists) > 1 {
			names := make([]string, 0, len(s.Artists))
			for _, x := range s.Artists {
				names = append(names, x.Name)
			}
			t.Artist = strings.Join(names, ", ")
		}
		n, _ := s.Track.Int64()
		t.Track = int(n)
		n, _ = s.Disc.Int64()
		t.Disc = max(1, int(n))
		n, _ = s.Duration.Int64()
		t.Duration = int(n)
		t.Gain, _ = s.Gain.Float64()
		n, _ = s.Explicit.Int64()
		t.Explicit = n == 1
		t.Flac, _ = s.Flac.Int64()
		if sz, _ := s.Size320.Int64(); sz > 0 {
			t.Size, t.Format = sz, "MP3_320"
		} else if sz, _ := s.Size128.Int64(); sz > 0 {
			t.Size, t.Format = sz, "MP3_128"
		} else {
			continue // pas de fichier lisible pour ce compte
		}
		a.Tracks = append(a.Tracks, t)
	}
	return a, nil
}

// ---------------------------------------------------------------- bibliothèque

type musicLib struct {
	conf   musicConf
	api    *dzAPI
	stream *dzStreamer
	st     *state
	silo   *siloNotifier

	mu      sync.Mutex // une seule construction à la fois
	dir     *fs.Inode
	reload  chan struct{}
	albums  int
	tracks  int
	lastErr string
	loaded  time.Time
}

var music *musicLib

// startMusic prépare musique/ sous la racine ; la construction se fait en arrière-plan.
func startMusic(ctx context.Context, root *fs.Inode, st *state, silo *siloNotifier, dataDir string) {
	conf, ok := loadMusicConf(dataDir)
	if !ok {
		return
	}
	_ = os.MkdirAll(filepath.Join(conf.cacheDir, "covers"), 0o700)
	quality := dz.QualityHigh
	if conf.flac {
		quality = dz.QualityLossless
	}
	m := &musicLib{conf: conf, api: newDzAPI(conf.arl), stream: newDzStreamer(conf.arl, quality), st: st, silo: silo, reload: make(chan struct{}, 1)}
	m.dir = root.NewPersistentInode(ctx, &fs.Inode{}, fs.StableAttr{Mode: syscall.S_IFDIR})
	root.AddChild(conf.dir, m.dir, true)
	music = m
	go m.loop()
}

func (m *musicLib) loop() {
	first := true
	t := time.NewTicker(m.conf.every)
	defer t.Stop()
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Hour)
		t0 := time.Now()
		albums, stale, err := m.catalog(ctx, first)
		if err != nil {
			log.Printf("musique : catalogue Deezer non lu : %v", m.api.scrub(err))
			m.mu.Lock()
			m.lastErr = m.api.scrub(err).Error()
			m.mu.Unlock()
		}
		if len(albums) > 0 || err == nil {
			added, removed, changed := m.apply(ctx, albums, !first)
			log.Printf("musique : %d albums, %d pistes (%d ajoutées, %d retirées) en %s", m.albums, m.tracks, added, removed, time.Since(t0).Round(time.Second))
			if !first && len(changed) > 0 {
				m.silo.add(changed)
				go m.silo.flush(context.Background())
			}
			first = false
			go m.ensureLibrary()
		}
		cancel()
		if stale {
			m.requestReload()
		}
		select {
		case <-t.C:
		case <-m.reload:
		}
	}
}

// ensureLibrary crée la bibliothèque musicale de Silo sur musique/ (une seule fois : le fichier
// repère évite de recréer une bibliothèque supprimée volontairement).
func (m *musicLib) ensureLibrary() {
	done := filepath.Join(m.conf.cacheDir, "silo-library-created")
	if _, err := os.Stat(done); err == nil || m.silo == nil || !m.silo.enabled() || m.tracks == 0 {
		return
	}
	want := []libraryWanted{{m.silo.wc.siloMusic, "music", envOr("SFFS_SILO_MUSIC_NAME", "Musique")}}
	if err := m.silo.ensureLibraries(want, envOr("SFFS_SILO_LIBRARIES_LANG", "fr")); err != nil {
		log.Printf("musique : bibliothèque Silo non créée (%v), nouvel essai au prochain passage", err)
		return
	}
	_ = os.WriteFile(done, []byte(time.Now().Format(time.RFC3339)+"\n"), 0o644)
}

// requestReload relance la construction (ajout par l'API).
func (m *musicLib) requestReload() {
	select {
	case m.reload <- struct{}{}:
	default:
	}
}

// catalog lit la sélection et renvoie les albums retenus (cache disque, Deezer pour le reste).
// known : au démarrage, les fiches du disque servent telles quelles, même périmées, pour présenter
// la bibliothèque tout de suite ; stale dit alors qu'un second passage doit les relire.
func (m *musicLib) catalog(ctx context.Context, known bool) (list []*dzAlbum, stale bool, err error) {
	sel := readMusicSelection(m.conf.selFile)
	cache := m.loadCache()
	defer m.saveCache(cache)
	types := sel.types()
	artists := append([]string(nil), sel.Artists...)
	var firstErr error
	if sel.followed() {
		ids, err := m.api.followedArtists(ctx)
		if err != nil {
			firstErr = err
		}
		artists = append(artists, ids...)
	}
	seen := map[string]bool{}
	var albumIDs []string
	addAlbum := func(id string) {
		if id != "" && !seen[id] {
			seen[id] = true
			albumIDs = append(albumIDs, id)
		}
	}
	doneArtist := map[string]bool{}
	for _, a := range artists {
		if a == "" || doneArtist[a] {
			continue
		}
		doneArtist[a] = true
		d := cache.Discos[a]
		if d == nil || time.Since(d.Fetched) > discoTTL {
			nd, err := m.api.discography(ctx, a, types)
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
				if d == nil {
					continue
				}
			} else {
				d = nd
				cache.Discos[a] = d
			}
		}
		for _, id := range d.Albums {
			addAlbum(id)
		}
	}
	for _, id := range sel.Albums {
		addAlbum(id)
	}
	out := make([]*dzAlbum, 0, len(albumIDs))
	for _, id := range albumIDs {
		if err := ctx.Err(); err != nil {
			return out, stale, err
		}
		a := cache.Albums[id]
		if known && a != nil && a.stale() {
			stale = true
		} else if a == nil || a.stale() {
			na, err := m.api.album(ctx, id)
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
				if a == nil {
					continue
				}
			} else {
				a = na
				cache.Albums[id] = a
			}
		}
		if len(a.Tracks) > 0 {
			out = append(out, a)
		}
	}
	return out, stale, firstErr
}

// ---------------------------------------------------------------- arborescence

func musicName(s string, limit int) string {
	s = cleanName(strings.ReplaceAll(s, "/", "-"))
	if s == "" {
		s = "Sans titre"
	}
	for len(s) > limit {
		r := []rune(s)
		s = strings.TrimSpace(string(r[:len(r)-1]))
	}
	return s
}

func albumYear(a *dzAlbum) string {
	if len(a.Date) >= 4 && a.Date[:4] != "0000" {
		return a.Date[:4]
	}
	return ""
}

type musicEntry struct {
	t *dzTrack
	a *dzAlbum
}

// apply aligne musique/ sur les albums ; changed : dossiers d'album modifiés, pour Silo.
func (m *musicLib) apply(ctx context.Context, albums []*dzAlbum, notify bool) (added, removed int, changed []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	type albumDir struct {
		a     *dzAlbum
		name  string
		files map[string]musicEntry
		cover bool
	}
	tree := map[string]map[string]*albumDir{} // artiste -> dossier d'album
	tracks := 0
	sort.SliceStable(albums, func(i, j int) bool { return albums[i].ID < albums[j].ID })
	for _, a := range albums {
		artist := musicName(a.Artist, 120)
		dirs := tree[artist]
		if dirs == nil {
			dirs = map[string]*albumDir{}
			tree[artist] = dirs
		}
		name := musicName(a.Title, 150)
		if y := albumYear(a); y != "" {
			name += " (" + y + ")"
		}
		if dirs[name] != nil {
			name += " [" + a.ID + "]"
		}
		ad := &albumDir{a: a, name: name, files: map[string]musicEntry{}, cover: a.Cover != ""}
		discs := 1
		for _, t := range a.Tracks {
			discs = max(discs, t.Disc)
		}
		for i := range a.Tracks {
			t := a.Tracks[i].served(m.conf.flac)
			ext := t.ext()
			fn := fmt.Sprintf("%02d - %s%s", t.Track, musicName(t.Title, 150), ext)
			if discs > 1 {
				fn = fmt.Sprintf("%d-%02d - %s%s", t.Disc, t.Track, musicName(t.Title, 150), ext)
			}
			if _, dup := ad.files[fn]; dup {
				fn = strings.TrimSuffix(fn, ext) + " [" + t.ID + "]" + ext
			}
			ad.files[fn] = musicEntry{t: t, a: a}
			tracks++
		}
		dirs[name] = ad
	}

	wantArtists := map[string]bool{}
	for artist, dirs := range tree {
		wantArtists[artist] = true
		artistDir, createdArtist := m.ensureDir(ctx, m.dir, artist, notify)
		wantAlbums := map[string]bool{}
		for name, ad := range dirs {
			wantAlbums[name] = true
			albumDir, createdAlbum := m.ensureDir(ctx, artistDir, name, notify && !createdArtist)
			n := notify && !createdAlbum && !createdArtist
			want := map[string]bool{}
			dirChanged := createdAlbum
			for fn, e := range ad.files {
				want[fn] = true
				if ch := albumDir.GetChild(fn); ch != nil {
					if mf, ok := ch.Operations().(*musicFile); ok && mf.t.ID == e.t.ID && mf.t.Size == e.t.Size {
						continue
					}
					forgetTree(ch)
					albumDir.RmChild(fn)
				}
				mf := newMusicFile(m, e.t, e.a)
				albumDir.AddChild(fn, albumDir.NewPersistentInode(ctx, mf, fs.StableAttr{Mode: syscall.S_IFREG}), true)
				if n {
					albumDir.NotifyEntry(fn)
				}
				added++
				dirChanged = true
			}
			if ad.cover {
				want["cover.jpg"] = true
				if albumDir.GetChild("cover.jpg") == nil {
					cf := &coverFile{m: m, md5: ad.a.Cover}
					albumDir.AddChild("cover.jpg", albumDir.NewPersistentInode(ctx, cf, fs.StableAttr{Mode: syscall.S_IFREG}), true)
					if n {
						albumDir.NotifyEntry("cover.jpg")
					}
				}
			}
			r := m.prune(albumDir, want, n)
			removed += r
			if dirChanged || r > 0 {
				changed = append(changed, musicPrefix+artist+"/"+name)
			}
		}
		for name := range artistDir.Children() {
			if !wantAlbums[name] {
				changed = append(changed, musicPrefix+artist+"/"+name)
			}
		}
		removed += m.prune(artistDir, wantAlbums, notify && !createdArtist)
	}
	for name := range m.dir.Children() {
		if !wantArtists[name] {
			changed = append(changed, musicPrefix+name)
		}
	}
	removed += m.prune(m.dir, wantArtists, notify)
	m.albums, m.tracks, m.loaded = len(albums), tracks, time.Now()
	sort.Strings(changed)
	return added, removed, changed
}

func (m *musicLib) ensureDir(ctx context.Context, parent *fs.Inode, name string, notify bool) (*fs.Inode, bool) {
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

func (m *musicLib) prune(dir *fs.Inode, want map[string]bool, notify bool) int {
	removed := 0
	for name, ch := range dir.Children() {
		if want[name] {
			continue
		}
		if ch.IsDir() || ch.Operations() != nil {
			if _, ok := ch.Operations().(*coverFile); !ok {
				removed += forgetTree(ch)
			} else {
				ch.ForgetPersistent()
			}
		}
		dir.RmChild(name)
		if notify {
			dir.NotifyEntry(name)
		}
	}
	return removed
}

// ---------------------------------------------------------------- pistes

type musicFile struct {
	fs.Inode
	m     *musicLib
	t     *dzTrack
	probe []byte
	mtime time.Time
}

func newMusicFile(m *musicLib, t *dzTrack, a *dzAlbum) *musicFile {
	tags := map[string]string{
		"title":        t.Title,
		"artist":       firstNonBlank(t.Artist, a.Artist),
		"album_artist": a.Artist,
		"album":        a.Title,
		"track":        strconv.Itoa(t.Track),
		"disc":         strconv.Itoa(t.Disc),
	}
	if a.Date != "" && !strings.HasPrefix(a.Date, "0000") {
		tags["date"] = a.Date
	}
	if a.Genre != "" {
		tags["genre"] = a.Genre
	}
	if t.ISRC != "" {
		tags["isrc"] = t.ISRC
	}
	if a.Label != "" {
		tags["publisher"] = a.Label
	}
	if a.UPC != "" {
		tags["barcode"] = a.UPC
	}
	switch strings.ToLower(a.RecordType) {
	case "single":
		tags["releasetype"] = "single"
	case "ep":
		tags["releasetype"] = "ep"
	case "compile":
		tags["releasetype"] = "compilation"
		tags["compilation"] = "1"
	default:
		tags["releasetype"] = "album"
	}
	tags["deezer_track_id"], tags["deezer_album_id"] = t.ID, a.ID
	rate := 320
	if t.Format == "MP3_128" {
		rate = 128
	}
	duration := float64(t.Duration)
	if t.Size > 0 && t.Duration > 0 {
		// Durée tirée de la taille d'un MP3 CBR : plus précise que la seconde entière de Deezer.
		duration = float64(t.Size*8) / float64(rate*1000)
		if d := duration - float64(t.Duration); d > 2 || d < -2 {
			duration = float64(t.Duration)
		}
	}
	codec := "mp3"
	if t.Format == "FLAC" {
		codec, duration = "flac", float64(t.Duration)
		if t.Duration > 0 {
			rate = int(t.Size * 8 / int64(t.Duration) / 1000)
		}
	}
	probe, _ := json.Marshal(map[string]any{
		"container": codec, "codec_audio": codec, "channels": 2, "quality": strings.ReplaceAll(t.Format, "_", " "),
		"release": a.Artist + " - " + t.Title, "info_hash": "dz:" + t.ID, "indexer": "Deezer",
		"duration": duration, "bitrate": rate, "sample_rate": 44100, "tags": tags,
	})
	mt, err := time.Parse("2006-01-02", a.Date)
	if err != nil || mt.Year() < 1900 {
		mt = a.Fetched
	}
	return &musicFile{m: m, t: t, probe: probe, mtime: mt}
}

func firstNonBlank(v ...string) string {
	for _, s := range v {
		if strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}

var (
	_ = (fs.NodeGetattrer)((*musicFile)(nil))
	_ = (fs.NodeOpener)((*musicFile)(nil))
	_ = (fs.NodeGetxattrer)((*musicFile)(nil))
	_ = (fs.NodeListxattrer)((*musicFile)(nil))
)

func (f *musicFile) id() string { return "dz:" + f.t.ID }

func (f *musicFile) Getattr(ctx context.Context, fh fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	out.Mode = syscall.S_IFREG | 0o444
	out.Size = uint64(f.t.Size)
	out.Blocks = (out.Size + 511) / 512
	out.Blksize = 1 << 20
	t := uint64(f.mtime.Unix())
	out.Mtime, out.Ctime, out.Atime = t, t, t
	out.SetTimeout(time.Hour)
	return 0
}

func (f *musicFile) Getxattr(ctx context.Context, attr string, dest []byte) (uint32, syscall.Errno) {
	var val []byte
	switch attr {
	case "user.sf.id", "user.sf.served":
		val = []byte(f.id())
	case "user.sf.probe":
		val = f.probe
	case "user.sf.cached":
		val = []byte("1")
	case "user.sf.armed":
		val = []byte("0")
		if f.m.st.isArmed(f.id()) {
			val = []byte("1")
		}
	case "user.sf.arm":
		if !f.m.st.isArmed(f.id()) {
			log.Printf("arm %s %q (par %s)", f.id(), f.t.Title, callerComm(ctx))
		}
		f.m.st.arm(f.id())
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

func (f *musicFile) Listxattr(ctx context.Context, dest []byte) (uint32, syscall.Errno) {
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

func (f *musicFile) Open(ctx context.Context, flags uint32) (fs.FileHandle, uint32, syscall.Errno) {
	if flags&(syscall.O_WRONLY|syscall.O_RDWR|syscall.O_TRUNC|syscall.O_APPEND) != 0 {
		return nil, 0, syscall.EROFS
	}
	comm := callerComm(ctx)
	if !f.m.st.isArmed(f.id()) {
		first, summary := refusals.note(f.id(), comm, time.Now())
		if summary != "" {
			log.Print(summary)
		}
		if first {
			log.Printf("refus open %s %q par %s : non armé", f.id(), f.t.Title, comm)
		}
		return nil, 0, syscall.EACCES
	}
	if !f.m.st.cfg.allowComm.MatchString(comm) {
		log.Printf("refus open %s par %s : processus non autorisé", f.id(), comm)
		return nil, 0, syscall.EACCES
	}
	hctx, cancel := context.WithCancel(context.Background())
	return &musicHandle{f: f, ctx: hctx, cancel: cancel}, fuse.FOPEN_DIRECT_IO, 0
}

type musicHandle struct {
	f      *musicFile
	ctx    context.Context
	cancel context.CancelFunc
	mu     sync.Mutex
	r      *dzReader
	err    error
}

var (
	_ = (fs.FileReader)((*musicHandle)(nil))
	_ = (fs.FileReleaser)((*musicHandle)(nil))
)

func (h *musicHandle) Release(ctx context.Context) syscall.Errno {
	h.cancel()
	h.mu.Lock()
	if h.r != nil {
		h.r.closeBody()
	}
	h.mu.Unlock()
	return 0
}

// Read sert la piste déchiffrée ; au-delà de la fin réelle (format servi différent de celui
// annoncé), des zéros complètent la taille annoncée, que le décodeur MP3 ignore.
func (h *musicHandle) Read(ctx context.Context, dest []byte, off int64) (fuse.ReadResult, syscall.Errno) {
	size := h.f.t.Size
	if off >= size {
		return fuse.ReadResultData(nil), 0
	}
	dest = dest[:min(int64(len(dest)), size-off)]
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.r == nil && h.err == nil {
		h.r, h.err = h.f.m.stream.open(h.ctx, h.f.t)
		if h.err != nil {
			log.Printf("musique : lecture %s %q impossible : %v", h.f.id(), h.f.t.Title, h.err)
		}
	}
	if h.err != nil {
		return nil, syscall.EIO
	}
	n, err := h.r.readAt(dest, off)
	if n < len(dest) && (err == nil || errors.Is(err, io.EOF)) && off+int64(n) >= h.r.size {
		clear(dest[n:])
		n = len(dest)
	}
	if n == 0 && err != nil {
		if h.ctx.Err() == nil {
			log.Printf("musique : lecture %s offset %d : %v", h.f.id(), off, err)
		}
		return nil, syscall.EIO
	}
	return fuse.ReadResultData(dest[:n]), 0
}

// ---------------------------------------------------------------- pochettes

type coverFile struct {
	fs.Inode
	m   *musicLib
	md5 string
}

var (
	_ = (fs.NodeGetattrer)((*coverFile)(nil))
	_ = (fs.NodeOpener)((*coverFile)(nil))
)

func (c *coverFile) path() string { return filepath.Join(c.m.conf.cacheDir, "covers", c.md5+".jpg") }

// fetch télécharge la pochette (1000 px) au premier besoin.
func (c *coverFile) fetch(ctx context.Context) (os.FileInfo, error) {
	p := c.path()
	if st, err := os.Stat(p); err == nil && st.Size() > 0 {
		return st, nil
	}
	cctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	u := "https://e-cdns-images.dzcdn.net/images/cover/" + url.PathEscape(c.md5) + "/1000x1000-000000-80-0-0.jpg"
	req, err := http.NewRequestWithContext(cctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("pochette %s : %d", c.md5, res.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(p+".tmp", b, 0o600); err != nil {
		return nil, err
	}
	if err := os.Rename(p+".tmp", p); err != nil {
		return nil, err
	}
	return os.Stat(p)
}

func (c *coverFile) Getattr(ctx context.Context, fh fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	out.Mode = syscall.S_IFREG | 0o444
	st, err := c.fetch(ctx)
	if err != nil {
		out.Size = 0
	} else {
		out.Size = uint64(st.Size())
		t := uint64(st.ModTime().Unix())
		out.Mtime, out.Ctime, out.Atime = t, t, t
	}
	out.SetTimeout(time.Hour)
	return 0
}

func (c *coverFile) Open(ctx context.Context, flags uint32) (fs.FileHandle, uint32, syscall.Errno) {
	if flags&(syscall.O_WRONLY|syscall.O_RDWR|syscall.O_TRUNC|syscall.O_APPEND) != 0 {
		return nil, 0, syscall.EROFS
	}
	if _, err := c.fetch(ctx); err != nil {
		return nil, 0, syscall.EIO
	}
	fd, err := syscall.Open(c.path(), syscall.O_RDONLY, 0)
	if err != nil {
		return nil, 0, fs.ToErrno(err)
	}
	return fs.NewLoopbackFile(fd), 0, 0
}

// ---------------------------------------------------------------- flux Deezer

const dzStripe = 3 * 2048

type dzStreamer struct {
	arl string
	hc  *http.Client

	mu      sync.Mutex
	sess    *dz.Client
	logged  bool
	failed  error
	retryAt time.Time
}

func newDzStreamer(arl string, quality int) *dzStreamer {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ResponseHeaderTimeout = 30 * time.Second
	c := dz.New(arl)
	c.SetQuality(quality) // celle de la taille annoncée dans l'arborescence
	return &dzStreamer{arl: arl, hc: &http.Client{Transport: tr}, sess: c}
}

func (s *dzStreamer) scrub(err error) error {
	if err == nil || !strings.Contains(err.Error(), s.arl) {
		return err
	}
	return errors.New(strings.ReplaceAll(err.Error(), s.arl, "[ARL]"))
}

func dzCall[T any](ctx context.Context, f func() (T, error)) (T, error) {
	type res struct {
		v   T
		err error
	}
	ch := make(chan res, 1)
	go func() { v, err := f(); ch <- res{v, err} }()
	select {
	case r := <-ch:
		return r.v, r.err
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
}

func (s *dzStreamer) login(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.logged {
		return nil
	}
	if s.failed != nil && time.Now().Before(s.retryAt) {
		return s.failed
	}
	if _, err := dzCall(ctx, func() (struct{}, error) { return struct{}{}, s.sess.Login() }); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		s.failed, s.retryAt = fmt.Errorf("session Deezer : %w", s.scrub(err)), time.Now().Add(time.Minute)
		return s.failed
	}
	s.logged, s.failed = true, nil
	a := s.sess.Account()
	log.Printf("musique : session Deezer ouverte (%s, MP3 320 : %v, FLAC : %v)", a.Offer, a.CanHQ, a.CanHiFi)
	return nil
}

func (s *dzStreamer) open(ctx context.Context, t *dzTrack) (*dzReader, error) {
	if err := s.login(ctx); err != nil {
		return nil, err
	}
	plan, err := dzCall(ctx, func() (*dz.StreamPlan, error) { return s.sess.PrepareStream(t.ID) })
	if err != nil {
		if errors.Is(err, dz.ErrARLExpired) {
			s.mu.Lock()
			s.logged = false
			s.mu.Unlock()
		}
		return nil, fmt.Errorf("titre indisponible : %w", s.scrub(err))
	}
	if plan == nil || plan.CDNURL == "" || plan.Preview || !plan.Encrypted {
		return nil, errors.New("Deezer ne fournit qu'un aperçu de ce titre")
	}
	if !strings.EqualFold(plan.Format, t.Format) {
		log.Printf("musique : %s servi en %s au lieu de %s", t.ID, plan.Format, t.Format)
	}
	r := &dzReader{s: s, ctx: ctx, id: t.ID, plan: plan, size: t.Size, bodyPos: -1}
	if err := r.open(0); err != nil {
		return nil, err
	}
	return r, nil
}

func dzCDNAllowed(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" {
		return false
	}
	h := strings.ToLower(u.Hostname())
	return h == "dzcdn.net" || strings.HasSuffix(h, ".dzcdn.net") || strings.HasSuffix(h, ".deezer.com")
}

// dzReader lit le flux déchiffré à une position donnée (reprise HTTP Range alignée sur les
// bandes de chiffrement).
type dzReader struct {
	s    *dzStreamer
	ctx  context.Context
	id   string
	plan *dz.StreamPlan
	size int64 // taille réelle une fois connue (Content-Range), sinon celle annoncée

	body    io.ReadCloser
	cancel  context.CancelFunc
	dec     *dz.StripeDecryptor
	bodyPos int64 // position (déchiffrée) du prochain octet que body livre, -1 sans flux
	skip    int64
	pending []byte
	eof     bool
	refresh int
}

func (r *dzReader) closeBody() {
	if r.cancel != nil {
		r.cancel()
	}
	if r.body != nil {
		r.body.Close()
	}
	r.body, r.cancel, r.dec, r.pending, r.skip, r.eof, r.bodyPos = nil, nil, nil, nil, 0, false, -1
}

func (r *dzReader) open(off int64) error {
	r.closeBody()
	aligned := off - off%dzStripe
	for {
		if err := r.ctx.Err(); err != nil {
			return err
		}
		if !dzCDNAllowed(r.plan.CDNURL) {
			return errors.New("CDN Deezer refusé")
		}
		ctx, cancel := context.WithCancel(r.ctx)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.plan.CDNURL, nil)
		if err != nil {
			cancel()
			return err
		}
		req.Header.Set("User-Agent", "Mozilla/5.0 OpenDeezer/0.1")
		if aligned > 0 {
			req.Header.Set("Range", "bytes="+strconv.FormatInt(aligned, 10)+"-")
		}
		res, err := r.s.hc.Do(req)
		if err != nil {
			cancel()
			if r.ctx.Err() != nil {
				return r.ctx.Err()
			}
			return fmt.Errorf("CDN Deezer injoignable : %s", req.URL.Hostname())
		}
		if (res.StatusCode == http.StatusForbidden || res.StatusCode == http.StatusGone) && r.plan.Refresh != nil && r.refresh < 2 {
			res.Body.Close()
			cancel()
			r.refresh++
			np, err := dzCall(r.ctx, r.plan.Refresh)
			if err != nil || np == nil || np.Preview || !np.Encrypted || np.CDNURL == "" {
				return errors.New("lien Deezer expiré")
			}
			r.plan = np
			continue
		}
		if res.StatusCode != http.StatusOK && res.StatusCode != http.StatusPartialContent {
			res.Body.Close()
			cancel()
			return fmt.Errorf("CDN Deezer : %d", res.StatusCode)
		}
		if cr := res.Header.Get("Content-Range"); cr != "" {
			if i := strings.LastIndex(cr, "/"); i >= 0 {
				if n, err := strconv.ParseInt(strings.TrimSpace(cr[i+1:]), 10, 64); err == nil && n > 0 {
					r.size = n
				}
			}
		} else if res.StatusCode == http.StatusOK && res.ContentLength > 0 {
			r.size = res.ContentLength
		}
		if aligned > 0 && res.StatusCode == http.StatusOK {
			if _, err := io.CopyN(io.Discard, res.Body, aligned); err != nil {
				res.Body.Close()
				cancel()
				return errors.New("flux Deezer interrompu")
			}
		}
		dec, err := dz.NewStripeDecryptor(r.id)
		if err != nil {
			res.Body.Close()
			cancel()
			return err
		}
		r.body, r.cancel, r.dec = res.Body, cancel, dec
		r.skip, r.bodyPos = off-aligned, off
		return nil
	}
}

// readAt remplit p depuis la position off ; une lecture qui suit la précédente reprend le même
// flux HTTP.
func (r *dzReader) readAt(p []byte, off int64) (int, error) {
	if off >= r.size {
		return 0, io.EOF
	}
	if r.body == nil || r.bodyPos != off {
		if err := r.open(off); err != nil {
			return 0, err
		}
	}
	n := 0
	failures := 0
	for n < len(p) {
		if len(r.pending) > 0 {
			c := copy(p[n:], r.pending)
			r.pending = r.pending[c:]
			n += c
			r.bodyPos += int64(c)
			continue
		}
		if r.eof {
			return n, io.EOF
		}
		buf := make([]byte, 64<<10)
		k, err := r.body.Read(buf)
		var out []byte
		if k > 0 {
			out = r.dec.Feed(buf[:k], nil)
		}
		if err == io.EOF {
			out = r.dec.Finish(out)
			r.eof = true
		}
		if len(out) > 0 && r.skip > 0 {
			d := min(r.skip, int64(len(out)))
			out, r.skip = out[d:], r.skip-d
		}
		r.pending = out
		if err != nil && err != io.EOF {
			if r.ctx.Err() != nil {
				return n, r.ctx.Err()
			}
			failures++
			if failures > 3 {
				return n, errors.New("flux Deezer interrompu")
			}
			pos := off + int64(n)
			pending := r.pending
			if len(pending) > 0 {
				c := copy(p[n:], pending)
				n += c
				pos += int64(c)
			}
			time.Sleep(time.Duration(failures) * 200 * time.Millisecond)
			if err := r.open(pos); err != nil {
				return n, err
			}
		}
	}
	return n, nil
}

// ---------------------------------------------------------------- API (socket)

// musicAdd ajoute un album ou un artiste Deezer à la sélection : {"album":"302127"} ou
// {"artist":"27"}. La bibliothèque est reconstruite en arrière-plan ; Silo est prévenu des
// dossiers ajoutés.
func musicAdd(w http.ResponseWriter, r *http.Request) {
	if music == nil {
		http.Error(w, "musique Deezer non configurée", http.StatusServiceUnavailable)
		return
	}
	var in struct {
		Album  string `json:"album"`
		Artist string `json:"artist"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in); err != nil {
		http.Error(w, "requête invalide", http.StatusBadRequest)
		return
	}
	kind, id := "album", strings.TrimSpace(in.Album)
	if id == "" {
		kind, id = "artist", strings.TrimSpace(in.Artist)
	}
	if _, err := strconv.ParseUint(id, 10, 64); err != nil {
		http.Error(w, "identifiant Deezer invalide", http.StatusBadRequest)
		return
	}
	added, err := addToMusicSelection(music.conf.selFile, kind, id)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if added {
		log.Printf("musique : %s %s ajouté à la sélection", kind, id)
		music.requestReload()
	}
	writeJSON(w, map[string]any{"ok": true, "added": added, "kind": kind, "id": id})
}

// musicStatus : état de la bibliothèque et contenu de la sélection.
func musicStatus(w http.ResponseWriter, r *http.Request) {
	if music == nil {
		writeJSON(w, map[string]any{"enabled": false})
		return
	}
	sel := readMusicSelection(music.conf.selFile)
	music.mu.Lock()
	out := map[string]any{"enabled": true, "albums": music.albums, "tracks": music.tracks, "error": music.lastErr,
		"loaded": music.loaded, "selected_albums": sel.Albums, "selected_artists": sel.Artists, "followed_artists": sel.followed()}
	music.mu.Unlock()
	writeJSON(w, out)
}
