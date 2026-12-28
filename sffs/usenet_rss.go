package main

// Flux RSS de NZB : un indexeur de type « rss » est seulement lu à chaque veille, sans recherche.
// Un flux donne rarement l'identifiant TMDB : le titre est alors reconnu par le nom de la release,
// et une release au titre douteux est écartée plutôt que rangée au hasard.
// Torrents et magnets sont ignorés : vérifier leur cache demanderait des liens au débrideur.

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/text/encoding/htmlindex"
)

const kindRSS = "rss"

func (ix usenetIndexer) rss() bool { return ix.Kind == kindRSS }

// siteOf : « exemple.com » pour api.exemple.com (rapproche le flux et l'API d'un même site).
func siteOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	p := strings.Split(strings.ToLower(u.Hostname()), ".")
	if len(p) > 2 && !isIP(u.Hostname()) {
		n := 2
		if len(p[len(p)-1]) == 2 && len(p[len(p)-2]) <= 3 { // exemple.co.uk
			n = 3
		}
		p = p[len(p)-n:]
	}
	return strings.Join(p, ".")
}

var reIP = regexp.MustCompile(`^[\d.]+$|:`)

func isIP(h string) bool { return reIP.MatchString(h) }

// cutSites : sites des indexeurs coupés ; aucun flux ne doit y ramener de requête.
func cutSites(ixs []usenetIndexer) map[string]string {
	out := map[string]string{}
	for _, ix := range ixs {
		if s := siteOf(ix.URL); ix.Disabled && !ix.rss() && s != "" {
			out[s] = ix.Name
		}
	}
	return out
}

// tmdbFinder : recherche d'un titre sur TMDB (remplacée dans les tests).
type tmdbFinder struct {
	base, key string
	http      *http.Client
}

type tmdbHit struct {
	ID         int64   `json:"id"`
	Title      string  `json:"title"`
	Name       string  `json:"name"`
	Original   string  `json:"original_title"`
	OrigName   string  `json:"original_name"`
	Release    string  `json:"release_date"`
	FirstAir   string  `json:"first_air_date"`
	Popularity float64 `json:"popularity"`
}

func (h tmdbHit) year() int {
	d := firstNonEmpty(h.Release, h.FirstAir)
	n, _ := strconv.Atoi(d[:min(4, len(d))])
	return n
}

func (h tmdbHit) label() string { return firstNonEmpty(h.Title, h.Name) }

func (f tmdbFinder) get(ctx context.Context, path string, q url.Values, out any) error {
	q.Set("api_key", f.key)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.base+path+"?"+q.Encode(), nil)
	if err != nil {
		return errors.New("TMDB : requête invalide")
	}
	resp, err := f.http.Do(req)
	if err != nil {
		return redactErr(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("TMDB : statut %d", resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(out)
}

// byIMDB : titre d'un identifiant IMDb.
func (f tmdbFinder) byIMDB(ctx context.Context, imdb string, series bool) (tmdbHit, error) {
	var d struct {
		Movies []tmdbHit `json:"movie_results"`
		Shows  []tmdbHit `json:"tv_results"`
	}
	if err := f.get(ctx, "/find/"+url.PathEscape(imdb), url.Values{"external_source": {"imdb_id"}, "language": {"fr-FR"}}, &d); err != nil {
		return tmdbHit{}, err
	}
	hits := d.Movies
	if series {
		hits = d.Shows
	}
	if len(hits) == 0 {
		return tmdbHit{}, nil
	}
	return hits[0], nil
}

// byTitle : seul un titre identique (français, anglais ou original) est retenu, avec la bonne année.
func (f tmdbFinder) byTitle(ctx context.Context, title string, year int, series bool) (tmdbHit, error) {
	path := "/search/movie"
	if series {
		path = "/search/tv"
	}
	found := map[int64]tmdbHit{}
	for _, lang := range []string{"fr-FR", "en-US"} {
		q := url.Values{"query": {title}, "language": {lang}}
		var d struct {
			Results []tmdbHit `json:"results"`
		}
		if err := f.get(ctx, path, q, &d); err != nil {
			return tmdbHit{}, err
		}
		for _, h := range d.Results {
			if _, ok := found[h.ID]; !ok && sameTitle(title, h) && (year == 0 || abs(h.year()-year) <= 1) {
				found[h.ID] = h
			}
		}
	}
	return pickHit(found, year), nil
}

func sameTitle(title string, h tmdbHit) bool {
	want := strings.ReplaceAll(fold(title), " ", "")
	for _, t := range []string{h.Title, h.Name, h.Original, h.OrigName} {
		if want != "" && strings.ReplaceAll(fold(t), " ", "") == want {
			return true
		}
	}
	return false
}

// pickHit : l'homonyme de l'année exacte, sinon le seul, sinon celui qui domine nettement.
func pickHit(found map[int64]tmdbHit, year int) tmdbHit {
	var exact, all []tmdbHit
	for _, h := range found {
		all = append(all, h)
		if year > 0 && h.year() == year {
			exact = append(exact, h)
		}
	}
	if len(exact) > 0 {
		all = exact
	}
	var best, second tmdbHit
	for _, h := range all {
		if h.Popularity > best.Popularity || best.ID == 0 {
			best, second = h, best
		} else if h.Popularity > second.Popularity || second.ID == 0 {
			second = h
		}
	}
	if second.ID != 0 && best.Popularity <= 5*second.Popularity {
		return tmdbHit{}
	}
	return best
}

var (
	reTokens     = regexp.MustCompile(`[ ._()\[\]{}-]+`)
	reLeadingTag = regexp.MustCompile(`^(?:\s*\[[^\]]*\]\s*)+`)
	reEpisodeTok = regexp.MustCompile(`(?i)^s\d{1,2}(?:[ex]\d{1,3}.*)?$`)
)

// releaseTitle : titre et année lus dans un nom de release. Un film sans année est inutilisable
// (homonymes) ; l'année est la dernière du nom (« Blade.Runner.2049.2017 »).
func releaseTitle(name string, series bool) (string, int) {
	name = strings.TrimSuffix(reLeadingTag.ReplaceAllString(name, ""), ".nzb")
	toks := strings.Fields(reTokens.ReplaceAllString(name, " "))
	isYear := func(t string) int {
		if n, err := strconv.Atoi(t); err == nil && len(t) == 4 && n >= 1900 && n <= time.Now().Year()+1 {
			return n
		}
		return 0
	}
	if series {
		for i, t := range toks {
			if i > 0 && reEpisodeTok.MatchString(t) {
				year := 0
				if i > 1 {
					if year = isYear(toks[i-1]); year > 0 {
						i--
					}
				}
				return strings.Join(toks[:i], " "), year
			}
		}
		return "", 0
	}
	for i := len(toks) - 1; i > 0; i-- {
		if y := isYear(toks[i]); y > 0 {
			return strings.Join(toks[:i], " "), y
		}
	}
	return "", 0
}

// feedMatch : titre reconnu (ID 0 : inconnu, redemandé après quelques jours).
type feedMatch struct {
	ID    int64     `json:"id"`
	Label string    `json:"label,omitempty"`
	At    time.Time `json:"at"`
}

func (m feedMatch) fresh() bool {
	if m.ID == 0 {
		return time.Since(m.At) < 3*24*time.Hour
	}
	return time.Since(m.At) < 90*24*time.Hour
}

func (it nzbItem) attr(names ...string) string {
	for _, n := range names {
		for _, a := range it.Attrs {
			if a.Name == n && strings.TrimSpace(a.Value) != "" {
				return strings.TrimSpace(a.Value)
			}
		}
	}
	return ""
}

func (it nzbItem) link() string { return firstNonEmpty(it.Enclosure.URL, it.Link) }

// torrent : entrée d'un flux de torrents.
func (it nzbItem) torrent() bool {
	l := strings.ToLower(it.link())
	return strings.Contains(strings.ToLower(it.Enclosure.Type), "bittorrent") || strings.HasPrefix(l, "magnet:") ||
		strings.HasSuffix(strings.SplitN(l, "?", 2)[0], ".torrent") || it.attr("infohash", "magneturl") != ""
}

func (it nzbItem) series() bool {
	switch cat := attrInt(firstNonEmpty(it.attr("category"), it.Category)); {
	case cat >= 5000 && cat < 6000:
		return true
	case cat >= 2000 && cat < 3000:
		return false
	}
	return looksLikeEpisode(it.Title) || reSeriesCat.MatchString(it.Category)
}

var reSeriesCat = regexp.MustCompile(`(?i)^\s*(s[ée]ries?|tv)\b`)

// reNotVideo : catégories en toutes lettres sans film ni série (un jeu peut porter le nom d'un film).
var reNotVideo = regexp.MustCompile(`(?i)\b(jeux?|games?|consoles?|musiques?|music|audio|mp3|flac|e-?books?|livres?|books?|bds?|comics|mangas?|magazines?|journaux|presse|logiciels?|softwares?|apps?|applications?|0day|xxx|adultes?|formations?)\b`)

func (it nzbItem) notVideo() bool {
	c := firstNonEmpty(it.attr("category"), it.Category)
	if n := attrInt(c); n >= 1000 {
		return n < 2000 || n >= 3000 && n < 5000 || n >= 6000 && n < 8000
	}
	return reNotVideo.MatchString(c)
}

var (
	reWorkRelease = regexp.MustCompile(`^(.+?) \(((?:19|20)\d{2})\) [—–] (\S.*)$`)
	reTags        = regexp.MustCompile(`<[^>]*>`)
	reAudio       = regexp.MustCompile(`(?i)(?:audio|langues?|languages?)\s*:\s*([^·|\n]+)`)
)

// tidy sépare « [NZB] Titre (Année) — release » (Elysium) et lit les langues de la description.
func (it *nzbItem) tidy() {
	it.Title = strings.TrimSpace(it.Title)
	if m := reWorkRelease.FindStringSubmatch(reLeadingTag.ReplaceAllString(it.Title, "")); m != nil {
		it.workTitle, it.workYear, it.Title = m[1], attrInt(m[2]), m[3]
	}
	it.Title = strings.TrimSuffix(it.Title, ".nzb")
	desc := strings.TrimSpace(reTags.ReplaceAllString(it.Description, ""))
	if m := reAudio.FindStringSubmatch(desc); m != nil && it.attr("language") == "" {
		it.Attrs = append(it.Attrs, nzbAttr{Name: "language", Value: strings.TrimSpace(m[1])})
	}
	it.Description = desc
}

// sameReleaseLocked : release déjà donnée par un autre indexeur actif du même site (son API et son
// flux) ; la garder deux fois montrerait deux versions identiques.
func (s *usenetSvc) sameReleaseLocked(r *usenetRef) bool {
	bare := func(n string) string {
		if e := pathExt(n); videoExt[strings.ToLower(e)] {
			n = strings.TrimSuffix(n, e)
		}
		return n
	}
	for _, o := range s.byKey[gateKey{series: r.Series, tmdb: r.TMDB}] {
		if o.Indexer == r.Indexer || !strings.EqualFold(bare(o.Name), bare(r.Name)) || siteOf(o.Link) != siteOf(r.Link) {
			continue
		}
		if _, on := s.indexer(o.Indexer); on {
			return true
		}
	}
	return false
}

const feedLookups = 60 // titres cherchés sur TMDB par passage ; la suite au passage suivant

// identify complète une entrée avec son identifiant TMDB ; false : titre inconnu ou pas encore cherché.
func (s *usenetSvc) identify(ctx context.Context, it *nzbItem, left *int) (feedMatch, error) {
	if id, _ := strconv.ParseInt(it.attr("tmdbid", "tmdb"), 10, 64); id > 0 {
		return feedMatch{ID: id}, nil
	}
	series := it.series()
	imdb := it.attr("imdbid", "imdb")
	if imdb != "" && !strings.HasPrefix(imdb, "tt") {
		imdb = "tt" + imdb
	}
	title, year := releaseTitle(it.Title, series)
	if it.workTitle != "" { // titre donné par le site, plus sûr que le nom de la release
		title, year = it.workTitle, it.workYear
	}
	key := fmt.Sprintf("%s|%s|%d", kindName(series), fold(title), year)
	if attrInt(imdb) > 0 {
		key = kindName(series) + "|" + imdb
	} else if title == "" || !series && year == 0 {
		return feedMatch{}, nil
	} else {
		imdb = ""
	}
	s.mu.Lock()
	m, ok := s.st.Matched[key]
	s.mu.Unlock()
	if !ok || !m.fresh() {
		if *left <= 0 {
			return feedMatch{}, nil
		}
		*left--
		f := s.tmdb
		if f.base == "" {
			f = tmdbFinder{base: "https://api.themoviedb.org/3", key: s.sffs.tmdbKey, http: &http.Client{Timeout: 20 * time.Second}}
		}
		if f.key == "" {
			return feedMatch{}, errors.New("reconnaissance des titres impossible sans SFFS_TMDB_KEY")
		}
		var h tmdbHit
		var err error
		if imdb != "" {
			h, err = f.byIMDB(ctx, imdb, series)
		} else {
			h, err = f.byTitle(ctx, title, year, series)
		}
		if err != nil {
			return feedMatch{}, err
		}
		m = feedMatch{ID: h.ID, Label: h.label(), At: time.Now().UTC()}
		s.mu.Lock()
		if s.st.Matched == nil {
			s.st.Matched = map[string]feedMatch{}
		}
		s.st.Matched[key] = m
		s.dirty = true
		s.mu.Unlock()
	}
	if m.ID > 0 {
		it.Attrs = append(it.Attrs, nzbAttr{Name: "tmdbid", Value: strconv.FormatInt(m.ID, 10)})
	}
	return m, nil
}

var reSizeText = regexp.MustCompile(`(?i)(\d+(?:[.,]\d+)?)\s*([KMGT])(?:i?B|o)\b`)

// feedSize : taille annoncée, sinon lue dans la description, sinon un ordre de grandeur (la vraie
// taille est apprise à la lecture).
func feedSize(it nzbItem) int64 {
	if n, _ := strconv.ParseInt(it.attr("size"), 10, 64); n > 0 {
		return n
	}
	if it.Enclosure.Length > 1<<20 { // certains flux y mettent la taille du .nzb, ou 0
		return it.Enclosure.Length
	}
	if m := reSizeText.FindStringSubmatch(it.Description); m != nil {
		f, _ := strconv.ParseFloat(strings.Replace(m[1], ",", ".", 1), 64)
		mult := map[string]float64{"K": 1 << 10, "M": 1 << 20, "G": 1 << 30, "T": 1 << 40}[strings.ToUpper(m[2])]
		if n := int64(f * mult); n > 1<<20 {
			return n
		}
	}
	n := int64(8 << 30)
	if strings.Contains(it.Title, "2160") {
		n = 20 << 30
	}
	if it.series() {
		if _, _, ep := parseEpisode(it.Title); ep {
			n /= 4
		} else {
			n *= 3
		}
	}
	return n
}

// readFeed télécharge le flux (une requête comptée dans son budget).
func (s *usenetSvc) readFeed(ctx context.Context, ix usenetIndexer) ([]nzbItem, error) {
	if !s.spend(ix.Name, "req", ix.DailyRequests) {
		return nil, errBudget
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ix.URL, nil)
	if err != nil {
		return nil, fmt.Errorf("%s : adresse invalide", ix.Name)
	}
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
	d := xml.NewDecoder(bytes.NewReader(body))
	d.CharsetReader = func(label string, in io.Reader) (io.Reader, error) {
		enc, err := htmlindex.Get(label)
		if err != nil {
			return nil, err
		}
		return enc.NewDecoder().Reader(in), nil
	}
	var f nzbFeed
	if err := d.Decode(&f); err != nil || f.XMLName.Local != "rss" {
		if f.XMLName.Local == "error" {
			return nil, fmt.Errorf("%s : erreur %s %s", ix.Name, f.Code, f.Desc)
		}
		return nil, fmt.Errorf("%s : la réponse n'est pas un flux RSS", ix.Name)
	}
	return f.Items, nil
}

// feedItems garde les NZB utilisables ; compte les torrents et les liens vers un site coupé.
func (s *usenetSvc) feedItems(items []nzbItem) (nzbs []nzbItem, torrents, cut int) {
	off := cutSites(s.indexers())
	for _, it := range items {
		if it.notVideo() {
			continue
		}
		it.tidy()
		u, err := url.Parse(it.link())
		switch {
		case it.torrent():
			torrents++
		case err != nil || u.Scheme != "http" && u.Scheme != "https":
		case off[siteOf(it.link())] != "":
			cut++
		default:
			for _, layout := range []string{time.RFC1123, time.RFC3339, "Mon, 2 Jan 2006 15:04:05 -0700", "Mon, 2 Jan 2006 15:04:05 MST"} {
				if t, err := time.Parse(layout, strings.TrimSpace(it.PubDate)); err == nil {
					it.PubDate = t.UTC().Format(time.RFC1123Z)
					break
				}
			}
			it.Enclosure.Length = feedSize(it)
			if it.workTitle != "" { // refOf y lit le titre de l'œuvre
				it.Description = fmt.Sprintf("%s (%d)", it.workTitle, it.workYear)
			}
			nzbs = append(nzbs, it)
		}
	}
	return nzbs, torrents, cut
}

// pollFeed lit un flux et range ses nouveautés.
func (s *usenetSvc) pollFeed(ix usenetIndexer) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	total, unknown, note := 0, 0, ""
	touched := map[gateKey]bool{}
	items, err := s.readFeed(ctx, ix)
	if err == nil {
		nzbs, _, _ := s.feedItems(items)
		left := feedLookups
		for _, it := range nzbs {
			if _, ok := s.indexer(ix.Name); !ok {
				break // coupé entre-temps
			}
			k := (&usenetRef{Indexer: ix.Name, GUID: firstNonEmpty(it.GUID, it.link())}).key()
			s.mu.Lock()
			_, known := s.refs[k]
			s.mu.Unlock()
			if known {
				continue
			}
			var m feedMatch
			if m, err = s.identify(ctx, &it, &left); err != nil {
				break
			}
			if m.ID == 0 {
				unknown++
				continue
			}
			n, t := s.add(ix, []nzbItem{it}, it.series())
			total += n
			for g := range t {
				touched[g] = true
			}
		}
	}
	if err != nil {
		note = err.Error()
		if !errors.Is(err, errBudget) {
			log.Printf("usenet : flux %v", err)
		}
	}
	s.mu.Lock()
	s.polls[ix.Name+"|films"] = usenetPoll{At: time.Now(), Fresh: total, Unknown: unknown, Error: note}
	s.mu.Unlock()
	if total > 0 {
		log.Printf("usenet : flux %s : %d nouvelles releases, %d titres (%d non reconnues)", ix.Name, total, len(touched), unknown)
		notify(touched)
	}
}

// testFeed : lecture du flux et reconnaissance des premiers titres, sans rien enregistrer.
func (s *usenetSvc) testFeed(ctx context.Context, ix usenetIndexer) indexerTest {
	t0 := time.Now()
	items, err := s.readFeed(ctx, ix)
	r := indexerTest{OK: err == nil, Ms: time.Since(t0).Milliseconds(), Items: len(items)}
	if err != nil {
		r.Error = err.Error()
		return r
	}
	nzbs, torrents, cut := s.feedItems(items)
	r.NZB, r.Torrents, r.Cut = len(nzbs), torrents, cut
	left := 10
	for i, it := range nzbs {
		if i == 10 {
			break
		}
		r.Tried++
		m, err := s.identify(ctx, &it, &left)
		if err != nil {
			r.OK, r.Error = false, err.Error()
			return r
		}
		to := ""
		if m.ID > 0 {
			r.TMDB++
			to = firstNonEmpty(m.Label, fmt.Sprintf("TMDB %d", m.ID))
		}
		if len(r.Examples) < 5 {
			r.Examples = append(r.Examples, [2]string{it.Title, to})
		}
	}
	return r
}
