package main

// Indexeurs Newznab gérés depuis l'interface : liste appliquée à chaud puis écrite dans usenet.json.
// La clé d'API n'est jamais renvoyée à la page.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
)

type indexerView struct {
	usenetIndexerView
	Kind          string `json:"kind"`
	URL           string `json:"url"`
	HasKey        bool   `json:"has_key"`
	MovieCats     string `json:"movie_cats"`
	TVCats        string `json:"tv_cats"`
	Page          int    `json:"page"`
	DailyRequests int    `json:"daily_requests"`
	DailyGrabs    int    `json:"daily_grabs"`
	BackfillPages int    `json:"backfill_pages"`
	MovieID       string `json:"movie_id"`
	TVID          string `json:"tv_id"`
}

type indexersView struct {
	Enabled     bool          `json:"enabled"`
	PollMinutes int           `json:"poll_minutes"`
	Indexers    []indexerView `json:"indexers"`
}

func (s *usenetSvc) indexersView() indexersView {
	if s == nil {
		return indexersView{}
	}
	stat := map[string]usenetIndexerView{}
	for _, v := range s.view().Indexers {
		stat[v.Name] = v
	}
	out := indexersView{Enabled: true, PollMinutes: s.cfg.PollMinutes}
	for _, ix := range s.indexers() {
		out.Indexers = append(out.Indexers, indexerView{usenetIndexerView: stat[ix.Name], Kind: ix.Kind, URL: ix.shownURL(), HasKey: ix.APIKey != "" || ix.rss(),
			MovieCats: ix.MovieCats, TVCats: ix.TVCats, Page: ix.Page, DailyRequests: ix.DailyRequests, DailyGrabs: ix.DailyGrabs,
			BackfillPages: ix.BackfillPages, MovieID: ix.MovieID, TVID: ix.TVID})
	}
	return out
}

// shownURL : adresse sans ses paramètres, qui peuvent porter une clé (usenet.json écrit à la main).
// D'un flux RSS, qui porte souvent sa clé jusque dans le chemin, seul le site est montré.
func (ix usenetIndexer) shownURL() string {
	raw := ix.URL
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	if ix.rss() {
		return u.Scheme + "://" + u.Host + "/…"
	}
	if u.User == nil && u.RawQuery == "" {
		return raw
	}
	u.User, u.RawQuery = nil, ""
	return u.String()
}

var reCats = regexp.MustCompile(`^\d{1,6}(,\d{1,6})*$`)

// checkIndexers valide la liste de la page. Le nom identifie un indexeur (ses références et ses
// budgets le portent) : il ne change pas. Clé vide : celle déjà connue, si l'hôte est le même.
func (s *usenetSvc) checkIndexers(in []usenetIndexer) ([]usenetIndexer, error) {
	old := map[string]usenetIndexer{}
	for _, ix := range s.indexers() {
		old[ix.Name] = ix
	}
	seen := map[string]bool{}
	out := make([]usenetIndexer, 0, len(in))
	for _, ix := range in {
		ix.Name, ix.URL, ix.APIKey = strings.TrimSpace(ix.Name), strings.TrimSpace(ix.URL), strings.TrimSpace(ix.APIKey)
		ix.MovieCats, ix.TVCats = strings.ReplaceAll(ix.MovieCats, " ", ""), strings.ReplaceAll(ix.TVCats, " ", "")
		low := strings.ToLower(ix.Name)
		switch {
		case ix.Name == "":
			return nil, errors.New("indexeur sans nom")
		case len(ix.Name) > 40 || strings.Contains(ix.Name, "|") || low == "tous": // séparateur et nom réservés des budgets
			return nil, fmt.Errorf("nom d'indexeur refusé : %q", ix.Name)
		case seen[low]:
			return nil, fmt.Errorf("deux indexeurs s'appellent %q", ix.Name)
		}
		seen[low] = true
		prev, known := old[ix.Name]
		if known && prev.Kind != ix.Kind {
			return nil, fmt.Errorf("%s : le type ne change pas, ajouter un autre indexeur", ix.Name)
		}
		if known && ix.URL == prev.shownURL() {
			ix.URL = prev.URL
		}
		u, err := url.Parse(ix.URL)
		if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" {
			return nil, fmt.Errorf("%s : adresse invalide (https://…/api attendu)", ix.Name)
		}
		if ix.DailyRequests < 1 || ix.DailyRequests > 100000 || ix.DailyGrabs < 1 || ix.DailyGrabs > 100000 {
			return nil, fmt.Errorf("%s : limites par jour de 1 à 100000", ix.Name)
		}
		if ix.rss() {
			if strings.Contains(ix.URL, "…") {
				return nil, fmt.Errorf("%s : coller l'adresse complète du flux", ix.Name)
			}
			out = append(out, usenetIndexer{Name: ix.Name, Kind: kindRSS, URL: ix.URL, Page: 100, MovieID: "tmdbid", TVID: "tmdbid",
				DailyRequests: ix.DailyRequests, DailyGrabs: ix.DailyGrabs, Disabled: ix.Disabled})
			continue
		} else if ix.Kind != "" {
			return nil, fmt.Errorf("%s : type d'indexeur inconnu", ix.Name)
		}
		if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			if !known || ix.URL != prev.URL {
				return nil, fmt.Errorf("%s : l'adresse s'arrête à /api, la clé va dans son propre champ", ix.Name)
			}
		}
		if u.Path == "" || u.Path == "/" {
			u.Path = "/api"
			ix.URL = u.String()
		}
		if ix.APIKey == "" && known {
			if pu, err := url.Parse(prev.URL); err != nil || !strings.EqualFold(pu.Host, u.Host) || pu.Scheme != u.Scheme {
				return nil, fmt.Errorf("%s : l'adresse change, saisir de nouveau la clé d'API", ix.Name)
			}
			ix.APIKey = prev.APIKey
		}
		for _, c := range []string{ix.MovieCats, ix.TVCats} {
			if c != "" && !reCats.MatchString(c) {
				return nil, fmt.Errorf("%s : catégories invalides (ex. 2000,2040)", ix.Name)
			}
		}
		for _, id := range []string{ix.MovieID, ix.TVID} {
			if id != "tmdbid" && id != "imdbid" {
				return nil, fmt.Errorf("%s : identifiant de recherche inconnu", ix.Name)
			}
		}
		switch {
		case ix.APIKey == "":
			return nil, fmt.Errorf("%s : clé d'API manquante", ix.Name)
		case ix.MovieCats == "" && ix.TVCats == "":
			return nil, fmt.Errorf("%s : au moins une catégorie, films ou séries", ix.Name)
		case ix.Page < 1 || ix.Page > 5000:
			return nil, fmt.Errorf("%s : de 1 à 5000 résultats par page", ix.Name)
		case ix.BackfillPages < 0 || ix.BackfillPages > 1000:
			return nil, fmt.Errorf("%s : rattrapage de 0 à 1000 pages par jour", ix.Name)
		}
		out = append(out, ix)
	}
	return out, nil
}

// checkFeeds : le flux d'un site dont l'indexeur est coupé doit l'être aussi.
func checkFeeds(ixs []usenetIndexer) error {
	off := cutSites(ixs)
	for _, ix := range ixs {
		if name := off[siteOf(ix.URL)]; ix.rss() && !ix.Disabled && name != "" {
			return fmt.Errorf("%s est coupé : le flux %s du même site doit l'être aussi", name, ix.Name)
		}
	}
	return nil
}

// catalogReload : relecture complète demandée hors du rythme habituel (reloadLoop).
var catalogReload = make(chan struct{}, 1)

func signalOnce(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}

// saveIndexers : nouvelle liste. Un indexeur coupé garde ses références, masquées ; supprimé, il
// ne laisse que les releases déjà lues.
func (s *usenetSvc) saveIndexers(in []usenetIndexer) error {
	if s == nil {
		return errors.New("Usenet désactivé")
	}
	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()
	ixs, err := s.checkIndexers(in)
	if err != nil {
		return err
	}
	if err := checkFeeds(ixs); err != nil {
		return err
	}
	old := s.indexers()
	if err := s.editConfig(func(doc map[string]json.RawMessage) (err error) {
		doc["indexers"], err = json.Marshal(ixs)
		return err
	}); err != nil {
		return err
	}
	s.ixMu.Lock()
	s.cfg.Indexers = ixs
	s.ixMu.Unlock()

	now := map[string]usenetIndexer{}
	var names []string
	for _, ix := range ixs {
		now[ix.Name] = ix
		if ix.Disabled {
			names = append(names, ix.Name+" (coupé)")
		} else {
			names = append(names, ix.Name)
		}
	}
	reload, poll := false, false
	gone, rekey := map[string]bool{}, map[string][2]string{}
	was := map[string]bool{}
	for _, o := range old {
		n, ok := now[o.Name]
		was[o.Name] = !o.Disabled
		if !ok {
			gone[o.Name] = true
			reload = reload || !o.Disabled
			continue
		}
		if o.APIKey != "" && o.APIKey != n.APIKey {
			rekey[o.Name] = [2]string{o.APIKey, n.APIKey}
		}
		reload = reload || o.Disabled != n.Disabled
	}
	for _, ix := range ixs {
		poll = poll || !ix.Disabled && !was[ix.Name]
	}
	if len(gone)+len(rekey) > 0 {
		s.rewriteRefs(gone, rekey)
		s.save()
	}
	if reload {
		signalOnce(catalogReload)
	}
	if poll && s.pollNow != nil {
		signalOnce(s.pollNow)
	}
	log.Printf("usenet : indexeurs modifiés depuis l'interface : %s", firstNonEmpty(strings.Join(names, ", "), "aucun"))
	return nil
}

// rewriteRefs retire les références des indexeurs supprimés (sauf releases déjà lues) et met la
// nouvelle clé dans les liens de NZB qui portent l'ancienne. Les références sont lues hors verrou :
// une référence changée est une copie.
func (s *usenetSvc) rewriteRefs(gone map[string]bool, rekey map[string][2]string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for gk, rs := range s.byKey {
		hit := false
		for _, r := range rs {
			if _, k := rekey[r.Indexer]; k || gone[r.Indexer] {
				hit = true
				break
			}
		}
		if !hit {
			continue
		}
		kept := make([]*usenetRef, 0, len(rs))
		for _, r := range rs {
			k := r.key()
			if gone[r.Indexer] && s.st.Jobs[k] == nil {
				delete(s.refs, k)
				continue
			}
			if ks, ok := rekey[r.Indexer]; ok {
				c := *r
				c.Link = strings.ReplaceAll(r.Link, url.QueryEscape(ks[0]), url.QueryEscape(ks[1]))
				r = &c
				s.refs[k] = r
			}
			kept = append(kept, r)
		}
		if len(kept) == 0 {
			delete(s.byKey, gk)
		} else {
			s.byKey[gk] = kept
		}
	}
	for name := range gone { // ajouté de nouveau, il repart du début ; ses budgets du jour restent comptés
		for _, kind := range []string{"films", "séries"} {
			delete(s.st.Cursor, name+"|"+kind)
			delete(s.st.Head, name+"|"+kind)
			delete(s.polls, name+"|"+kind)
		}
	}
	s.dirty = true
}

type indexerTest struct {
	OK    bool   `json:"ok"`
	Ms    int64  `json:"ms"`
	Error string `json:"error,omitempty"`
	Items int    `json:"items"`
	TMDB  int    `json:"tmdb"` // résultats portant un identifiant TMDB, les seuls utilisables
	// Flux RSS : entrées NZB, torrents ignorés, liens vers un site coupé, titres essayés et reconnus.
	NZB      int         `json:"nzb"`
	Torrents int         `json:"torrents"`
	Cut      int         `json:"cut"`
	Tried    int         `json:"tried"`
	Examples [][2]string `json:"examples,omitempty"`
}

// testIndexer : une vraie recherche avec les réglages du formulaire, comptée dans le budget du jour.
func (s *usenetSvc) testIndexer(ctx context.Context, in usenetIndexer) indexerTest {
	if s == nil {
		return indexerTest{Error: "Usenet désactivé"}
	}
	ixs, err := s.checkIndexers([]usenetIndexer{in})
	if err != nil {
		return indexerTest{Error: err.Error()}
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	ix, t0 := ixs[0], time.Now()
	if ix.rss() {
		if name := cutSites(s.indexers())[siteOf(ix.URL)]; name != "" {
			return indexerTest{Error: name + " est coupé : son site n'est pas interrogé"}
		}
		return s.testFeed(ctx, ix)
	}
	items, err := s.ask(ctx, ix, url.Values{"t": {"search"}, "cat": {firstNonEmpty(ix.MovieCats, ix.TVCats)}, "limit": {"20"}})
	r := indexerTest{OK: err == nil, Ms: time.Since(t0).Milliseconds(), Items: len(items)}
	if err != nil {
		r.Error = err.Error()
	}
	for _, it := range items {
		for _, a := range it.Attrs {
			if (a.Name == "tmdbid" || a.Name == "tmdb") && attrInt(a.Value) > 0 {
				r.TMDB++
				break
			}
		}
	}
	return r
}

// editConfig modifie usenet.json sans toucher aux autres réglages (cfgMu tenu par l'appelant).
func (s *usenetSvc) editConfig(edit func(map[string]json.RawMessage) error) error {
	raw, err := os.ReadFile(s.cfgPath)
	if err != nil {
		return err
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		return fmt.Errorf("usenet.json illisible : %w", err)
	}
	if err := edit(doc); err != nil {
		return err
	}
	out, err := json.MarshalIndent(doc, "", " ")
	if err != nil {
		return err
	}
	tmp := s.cfgPath + ".tmp"
	if err := os.WriteFile(tmp, out, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.cfgPath)
}
