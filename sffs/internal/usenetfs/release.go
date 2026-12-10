package usenetfs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"path"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"sffs/internal/archive"
	"sffs/internal/nzb"
	"sffs/internal/par2"
)

// Config : réglages du moteur.
type Config struct {
	Providers     []Provider
	CacheMB       int      // articles décodés gardés en mémoire
	ReadAhead     int      // articles demandés d'avance par une lecture suivie
	Window        int      // lectures parallèles par requête de plage
	Passwords     []string // mots de passe essayés en plus de ceux du NZB et du nom
	ExtractDir    string   // archives compressées : extraction sur disque (vide = refusées)
	ExtractMaxGB  int      // place totale des extractions
	HealthSamples int      // articles vérifiés (STAT) avant de déclarer une release lisible
	UsageFile     string   // consommation par serveur et par jour (vide : en mémoire)
}

// Engine : connexions, cache et releases analysées.
type Engine struct {
	cfg    Config
	client *Client
	cache  *segCache
	ext    *extractor

	mu   sync.Mutex
	rels map[string]*Release
}

func New(cfg Config) *Engine {
	if cfg.CacheMB <= 0 {
		cfg.CacheMB = 512
	}
	if cfg.ReadAhead == 0 {
		cfg.ReadAhead = 12
	}
	if cfg.Window <= 0 {
		cfg.Window = 12
	}
	if cfg.HealthSamples == 0 {
		cfg.HealthSamples = 24
	}
	if cfg.ExtractMaxGB <= 0 {
		cfg.ExtractMaxGB = 200
	}
	e := &Engine{cfg: cfg, client: NewClient(cfg.Providers), cache: newSegCache(int64(cfg.CacheMB) << 20), rels: map[string]*Release{}}
	if cfg.UsageFile != "" {
		e.client.SetUsageFile(cfg.UsageFile)
	}
	if cfg.ExtractDir != "" {
		e.ext = newExtractor(cfg.ExtractDir, int64(cfg.ExtractMaxGB)<<30)
	}
	go e.janitor()
	return e
}

// Client : accès direct aux serveurs (état, consommation, nouvelle liste).
func (e *Engine) Client() *Client { return e.client }

// SetPasswords : mots de passe d'archives essayés en plus (nouvelles analyses).
func (e *Engine) SetPasswords(pw []string) {
	e.mu.Lock()
	e.cfg.Passwords = append([]string(nil), pw...)
	e.mu.Unlock()
}

// PermanentError : la release ne sera jamais lisible (pas de vidéo, mot de passe inconnu,
// articles disparus) ; une autre version doit être choisie.
type PermanentError struct{ Msg string }

func (p *PermanentError) Error() string { return p.Msg }

func permanent(format string, a ...any) error { return &PermanentError{Msg: fmt.Sprintf(format, a...)} }

// Hint : ce que l'appelant sait de la release.
type Hint struct {
	Name      string   // nom de la release (indexeur)
	Passwords []string // mots de passe annoncés par l'indexeur
}

// Entry : un fichier vidéo lisible de la release.
type Entry struct {
	Name string
	Size int64
	How  string // direct, split, rar, 7z, zip, extract (archive compressée)

	r     io.ReaderAt
	files []*segFile
	open  func() (io.ReaderAt, error) // extraction, démarrée à la première lecture
}

// Release : une release analysée.
type Release struct {
	Key      string
	Entries  []*Entry
	Missing  int // articles absents parmi ceux vérifiés
	Checked  int
	Password bool

	mu   sync.Mutex
	used time.Time
}

func (r *Release) touch() {
	r.mu.Lock()
	r.used = time.Now()
	r.mu.Unlock()
}

// Find : fichier par nom.
func (r *Release) Find(name string) *Entry {
	for _, e := range r.Entries {
		if e.Name == name {
			return e
		}
	}
	return nil
}

// Reader : accès au contenu d'un fichier (l'extraction d'une archive compressée démarre ici).
func (en *Entry) Reader() (io.ReaderAt, error) {
	if en.r != nil {
		return en.r, nil
	}
	if en.open == nil {
		return nil, errors.New("fichier illisible")
	}
	return en.open()
}

// Cached : release déjà analysée (nil sinon).
func (e *Engine) Cached(key string) *Release {
	e.mu.Lock()
	defer e.mu.Unlock()
	r := e.rels[key]
	if r != nil {
		r.touch()
	}
	return r
}

func (e *Engine) janitor() {
	for range time.Tick(5 * time.Minute) {
		e.mu.Lock()
		for k, r := range e.rels {
			r.mu.Lock()
			idle := time.Since(r.used) > 30*time.Minute
			r.mu.Unlock()
			if idle {
				delete(e.rels, k)
			}
		}
		e.mu.Unlock()
		if e.ext != nil {
			e.ext.sweep()
		}
	}
}

var rePwdInName = regexp.MustCompile(`\{\{([^{}]+)\}\}`)

func passwords(doc *nzb.NZB, h Hint, extra []string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	add(doc.Password())
	for _, m := range rePwdInName.FindAllStringSubmatch(h.Name, -1) {
		add(m[1])
	}
	for _, p := range h.Passwords {
		add(p)
	}
	for _, p := range extra {
		add(p)
	}
	return out
}

// Analyze lit les en-têtes d'une release (premier article de chaque fichier, index par2,
// en-têtes d'archives) et rend ses fichiers vidéo lisibles. Rien d'autre n'est téléchargé.
func (e *Engine) Analyze(ctx context.Context, key string, data []byte, h Hint) (*Release, error) {
	doc, err := nzb.Parse(data)
	if err != nil {
		return nil, permanent("NZB illisible : %v", err)
	}
	if len(doc.Files) == 0 {
		return nil, permanent("NZB vide")
	}
	e.mu.Lock()
	extra := e.cfg.Passwords
	e.mu.Unlock()
	pwds := passwords(doc, h, extra)

	// Index par2 : vrais noms et tailles des fichiers aux noms brouillés.
	var set *par2.Set
	if idx := nzb.Par2Index(doc.Files); idx != nil && len(idx.Segments) <= 64 {
		if buf, err := e.readWhole(ctx, idx); err == nil {
			set, _ = par2.Parse(buf)
		}
	}

	var cands []*nzb.File
	for _, f := range doc.Files {
		k := f.Info.Kind
		if f.Obfuscated || k == nzb.KindUnknown || k == nzb.KindVideo || k.IsArchive() {
			cands = append(cands, f)
		}
	}
	if len(cands) == 0 {
		return nil, permanent("aucun fichier vidéo ni archive dans le NZB")
	}
	segs, firstErr := e.openAll(ctx, cands)
	if len(segs) == 0 {
		if errors.Is(firstErr, ErrNoArticle) {
			return nil, permanent("articles disparus des serveurs")
		}
		return nil, fmt.Errorf("aucun fichier lisible : %w", firstErr)
	}

	// Noms : par2 (empreinte des 16 premiers Kio), sinon nom yEnc, sinon signature.
	var unknown []*nzb.File
	for _, f := range cands {
		s := segs[f]
		if s == nil {
			continue
		}
		if f.Obfuscated || f.Info.Kind == nzb.KindUnknown {
			name := ""
			if set != nil {
				if pf, _ := set.Identify(s.head, s.size); pf != nil {
					name = pf.BaseName()
				}
			}
			if name == "" && s.name != "" && !nzb.IsObfuscated(path.Base(s.name)) {
				name = path.Base(s.name)
			}
			if name != "" {
				f.Name, f.Info, f.Obfuscated = name, nzb.Classify(name), false
			}
		}
		if f.Info.Kind == nzb.KindUnknown || f.Obfuscated {
			unknown = append(unknown, f)
		}
	}

	rel := &Release{Key: key, used: time.Now()}
	var why []string
	var named []*nzb.File
	for _, f := range cands {
		if segs[f] != nil && !contains(unknown, f) {
			named = append(named, f)
		}
	}
	for _, f := range named {
		if f.Info.Kind == nzb.KindVideo {
			s := segs[f]
			rel.Entries = append(rel.Entries, &Entry{Name: path.Base(f.Name), Size: s.size, How: "direct", r: s, files: []*segFile{s}})
		}
	}
	for _, st := range nzb.GroupSets(named) {
		vols, files, ok := volumes(st.Volumes, segs)
		if !ok {
			why = append(why, "volume manquant dans "+st.Name)
			continue
		}
		ents, err := e.archiveEntries(ctx, key, st.Kind, st.Name, vols, files, pwds, rel)
		if err != nil {
			why = append(why, err.Error())
		}
		rel.Entries = append(rel.Entries, ents...)
	}
	// Fichiers sans nom : signature (vidéo, ou volumes RAR remis dans l'ordre de leurs en-têtes).
	var rarVols []*segFile
	for _, f := range unknown {
		s := segs[f]
		switch {
		case isVideoHead(s.head):
			rel.Entries = append(rel.Entries, &Entry{Name: guessName(h.Name, f, s.head), Size: s.size, How: "direct", r: s, files: []*segFile{s}})
		case archive.Detect(s.head) == archive.FormatRAR4 || archive.Detect(s.head) == archive.FormatRAR5:
			rarVols = append(rarVols, s)
		case archive.Detect(s.head) != archive.FormatUnknown:
			kind := map[archive.Format]nzb.Kind{archive.Format7z: nzb.KindSevenZip, archive.FormatZIP: nzb.KindZIP}[archive.Detect(s.head)]
			ents, err := e.archiveEntries(ctx, key, kind, f.Name, []archive.Volume{{R: s, Size: s.size}}, []*segFile{s}, pwds, rel)
			if err != nil {
				why = append(why, err.Error())
			}
			rel.Entries = append(rel.Entries, ents...)
		}
	}
	if len(rarVols) > 0 {
		ents, err := e.unnamedRAR(ctx, key, rarVols, pwds, rel)
		if err != nil {
			why = append(why, err.Error())
		}
		rel.Entries = append(rel.Entries, ents...)
	}

	rel.Entries = dropSamples(rel.Entries)
	if len(rel.Entries) == 0 {
		msg := "aucune vidéo lisible"
		if len(why) > 0 {
			msg += " (" + strings.Join(dedupe(why), " ; ") + ")"
		}
		return nil, permanent("%s", msg)
	}
	if err := e.health(ctx, rel); err != nil {
		return nil, err
	}
	for _, en := range rel.Entries {
		for _, s := range en.files {
			s.zeroFill.Store(true)
		}
	}
	e.mu.Lock()
	e.rels[key] = rel
	e.mu.Unlock()
	return rel, nil
}

func contains(fs []*nzb.File, f *nzb.File) bool {
	for _, x := range fs {
		if x == f {
			return true
		}
	}
	return false
}

func dedupe(ss []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range ss {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func volumes(fs []*nzb.File, segs map[*nzb.File]*segFile) ([]archive.Volume, []*segFile, bool) {
	var vols []archive.Volume
	var files []*segFile
	for _, f := range fs {
		s := segs[f]
		if s == nil {
			return nil, nil, false
		}
		vols = append(vols, archive.Volume{R: s, Size: s.size})
		files = append(files, s)
	}
	return vols, files, len(vols) > 0
}

// openAll : premier article de chaque fichier, 16 à la fois.
func (e *Engine) openAll(ctx context.Context, fs []*nzb.File) (map[*nzb.File]*segFile, error) {
	out := map[*nzb.File]*segFile{}
	var mu sync.Mutex
	var firstErr error
	sem := make(chan struct{}, 16)
	var wg sync.WaitGroup
	for _, f := range fs {
		wg.Add(1)
		sem <- struct{}{}
		go func(f *nzb.File) {
			defer wg.Done()
			defer func() { <-sem }()
			s, err := e.openSegFile(ctx, f)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
				return
			}
			out[f] = s
		}(f)
	}
	wg.Wait()
	return out, firstErr
}

func (e *Engine) readWhole(ctx context.Context, f *nzb.File) ([]byte, error) {
	var buf bytes.Buffer
	for i := range f.Segments {
		p, err := e.segment(ctx, f, i)
		if err != nil {
			return nil, err
		}
		buf.Write(p.Data)
	}
	return buf.Bytes(), nil
}

var videoMagic = [][]byte{{0x1a, 0x45, 0xdf, 0xa3}}

func isVideoHead(h []byte) bool {
	switch {
	case len(h) >= 4 && bytes.Equal(h[:4], videoMagic[0]): // Matroska / WebM
		return true
	case len(h) >= 12 && string(h[4:8]) == "ftyp": // MP4 / MOV
		return true
	case len(h) >= 12 && string(h[:4]) == "RIFF" && string(h[8:12]) == "AVI ":
		return true
	case len(h) > 376 && h[0] == 0x47 && h[188] == 0x47 && h[376] == 0x47: // MPEG-TS
		return true
	}
	return false
}

func videoExtOf(head []byte) string {
	switch {
	case len(head) >= 4 && bytes.Equal(head[:4], videoMagic[0]):
		return ".mkv"
	case len(head) >= 12 && string(head[4:8]) == "ftyp":
		return ".mp4"
	case len(head) >= 4 && string(head[:4]) == "RIFF":
		return ".avi"
	}
	return ".ts"
}

// guessName : nom d'une vidéo au nom brouillé (nom de la release + extension de son format).
func guessName(release string, f *nzb.File, head []byte) string {
	base := strings.TrimSpace(rePwdInName.ReplaceAllString(release, ""))
	if base == "" {
		base = fmt.Sprintf("video-%d", f.Index+1)
	}
	if nzb.IsVideoExt(strings.TrimPrefix(path.Ext(base), ".")) {
		return base
	}
	return base + videoExtOf(head)
}

func isVideoName(name string) bool {
	return nzb.IsVideoExt(strings.TrimPrefix(strings.ToLower(path.Ext(name)), "."))
}

// dropSamples : écarte échantillons et bonus quand un autre fichier existe.
func dropSamples(es []*Entry) []*Entry {
	keep := func(ok func(*Entry) bool, in []*Entry) []*Entry {
		var out []*Entry
		for _, e := range in {
			if ok(e) {
				out = append(out, e)
			}
		}
		if len(out) == 0 {
			return in
		}
		return out
	}
	main := keep(func(e *Entry) bool { info := nzb.Classify(e.Name); return !info.Sample && !info.Extra }, es)
	main = keep(func(e *Entry) bool { return e.Size >= 20<<20 }, main)
	// Deux fichiers du même nom (release postée deux fois) : le plus gros.
	sort.SliceStable(main, func(i, j int) bool { return main[i].Size > main[j].Size })
	seen := map[string]bool{}
	var out []*Entry
	for _, e := range main {
		if !seen[e.Name] {
			seen[e.Name] = true
			out = append(out, e)
		}
	}
	return out
}

// archiveEntries : vidéos d'une archive (RAR, 7z, ZIP) ou d'un fichier découpé.
func (e *Engine) archiveEntries(ctx context.Context, key string, kind nzb.Kind, setName string, vols []archive.Volume, files []*segFile, pwds []string, rel *Release) ([]*Entry, error) {
	switch kind {
	case nzb.KindRAR:
		members, pw, err := rarMembers(ctx, vols, pwds)
		if err != nil {
			return nil, err
		}
		if pw != "" {
			rel.Password = true
		}
		return e.memberEntries(key, "rar", members, vols, files, pw), nil
	case nzb.KindSevenZip:
		mr := archive.NewMultiReader(vols)
		v := []archive.Volume{{R: mr, Size: mr.Size()}}
		var lastErr error
		for _, pw := range append([]string{""}, pwds...) {
			members, err := archive.List7zWithPassword(ctx, mr, mr.Size(), pw)
			if err == nil {
				if pw != "" {
					rel.Password = true
				}
				return e.memberEntries(key, "7z", members, v, files, pw), nil
			}
			lastErr = err
			if !errors.Is(err, archive.ErrEncrypted) {
				break
			}
		}
		return nil, describe(setName, lastErr)
	case nzb.KindZIP:
		members, err := archive.ListZIP(vols)
		if err != nil {
			return nil, describe(setName, err)
		}
		return e.memberEntries(key, "zip", members, vols, files, ""), nil
	case nzb.KindSplit:
		mr := archive.NewMultiReader(vols)
		var head [archive.SignatureLen]byte
		if _, err := mr.ReadAt(head[:], 0); err != nil {
			return nil, describe(setName, err)
		}
		inner := []archive.Volume{{R: mr, Size: mr.Size()}}
		switch archive.Detect(head[:]) {
		case archive.FormatRAR4, archive.FormatRAR5:
			return e.archiveEntries(ctx, key, nzb.KindRAR, setName, inner, files, pwds, rel)
		case archive.Format7z:
			return e.archiveEntries(ctx, key, nzb.KindSevenZip, setName, inner, files, pwds, rel)
		case archive.FormatZIP:
			return e.archiveEntries(ctx, key, nzb.KindZIP, setName, inner, files, pwds, rel)
		}
		name := setName
		if !isVideoName(name) {
			if !isVideoHead(head[:]) {
				return nil, nil
			}
			name += ".mkv"
		}
		return []*Entry{{Name: path.Base(name), Size: mr.Size(), How: "split", r: mr, files: files}}, nil
	}
	return nil, nil
}

func describe(set string, err error) error {
	switch {
	case errors.Is(err, archive.ErrPasswordRequired), errors.Is(err, archive.ErrBadPassword), errors.Is(err, archive.ErrEncrypted):
		return fmt.Errorf("%s : mot de passe inconnu", set)
	case errors.Is(err, ErrNoArticle):
		return fmt.Errorf("%s : articles disparus", set)
	}
	return fmt.Errorf("%s : %v", set, err)
}

// rarMembers : en-têtes de tous les volumes, avec le premier mot de passe qui convient.
func rarMembers(ctx context.Context, vols []archive.Volume, pwds []string) ([]archive.Member, string, error) {
	var lastErr error
	cache := &archive.RARPasswordCache{}
	for _, pw := range append([]string{""}, pwds...) {
		parsed, err := parseRARVolumes(ctx, vols, pw, cache)
		if err != nil {
			lastErr = err
			if errors.Is(err, archive.ErrEncrypted) {
				continue
			}
			return nil, "", describe("rar", err)
		}
		members, err := archive.ComposeRAR(parsed)
		if err != nil {
			return nil, "", describe("rar", err)
		}
		// Fichiers chiffrés (en-têtes en clair) : il faut un mot de passe.
		locked := false
		for _, m := range members {
			if m.Encrypted && m.Encryption == nil && isVideoName(m.Name) {
				locked = true
			}
		}
		if locked && pw == "" && len(pwds) > 0 {
			lastErr = archive.ErrPasswordRequired
			continue
		}
		return members, pw, nil
	}
	return nil, "", describe("rar", lastErr)
}

func parseRARVolumes(ctx context.Context, vols []archive.Volume, pw string, cache *archive.RARPasswordCache) ([]*archive.RARVolume, error) {
	out := make([]*archive.RARVolume, len(vols))
	errs := make([]error, len(vols))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 16)
	for i, v := range vols {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, v archive.Volume) {
			defer wg.Done()
			defer func() { <-sem }()
			out[i], errs[i] = archive.ReadRARVolume(v.R, v.Size, &archive.RAROptions{Password: pw, Context: ctx, PasswordCache: cache})
		}(i, v)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// unnamedRAR : volumes RAR aux noms brouillés, remis dans l'ordre de leurs en-têtes.
func (e *Engine) unnamedRAR(ctx context.Context, key string, segs []*segFile, pwds []string, rel *Release) ([]*Entry, error) {
	vols := make([]archive.Volume, len(segs))
	for i, s := range segs {
		vols[i] = archive.Volume{R: s, Size: s.size}
	}
	var lastErr error
	cache := &archive.RARPasswordCache{}
	for _, pw := range append([]string{""}, pwds...) {
		parsed, err := parseRARVolumes(ctx, vols, pw, cache)
		if err != nil {
			lastErr = err
			if errors.Is(err, archive.ErrEncrypted) {
				continue
			}
			return nil, describe("rar", err)
		}
		idx := make([]int, len(parsed))
		for i := range idx {
			idx[i] = i
		}
		sort.SliceStable(idx, func(a, b int) bool {
			va, vb := parsed[idx[a]], parsed[idx[b]]
			if va.First != vb.First {
				return va.First
			}
			return va.Number < vb.Number
		})
		ordered := make([]*archive.RARVolume, len(idx))
		ov := make([]archive.Volume, len(idx))
		of := make([]*segFile, len(idx))
		for i, j := range idx {
			ordered[i], ov[i], of[i] = parsed[j], vols[j], segs[j]
		}
		members, err := archive.ComposeRAR(ordered)
		if err != nil {
			return nil, describe("rar", err)
		}
		if pw != "" {
			rel.Password = true
		}
		return e.memberEntries(key, "rar", members, ov, of, pw), nil
	}
	return nil, describe("rar", lastErr)
}

// memberEntries : vidéos d'une archive. Stockées (chiffrées ou non) : lues sur place ;
// compressées : extraites sur disque à la demande.
func (e *Engine) memberEntries(key, how string, members []archive.Member, vols []archive.Volume, files []*segFile, pw string) []*Entry {
	var out []*Entry
	for i := range members {
		m := members[i]
		if m.Dir || !isVideoName(m.Name) {
			continue
		}
		name := path.Base(m.Name)
		serr := m.Streamable()
		if serr == nil {
			r, err := archive.NewMemberReader(m, vols)
			if err != nil {
				log.Printf("usenet : %s : %s : %v", key, name, err)
				continue
			}
			out = append(out, &Entry{Name: name, Size: m.Size, How: how, r: r, files: files})
			continue
		}
		if errors.Is(serr, archive.ErrEncrypted) && pw == "" {
			log.Printf("usenet : %s : %s chiffré, mot de passe inconnu", key, name)
			continue
		}
		if e.ext == nil || m.Size <= 0 {
			log.Printf("usenet : %s : %s compressé (%s), extraction désactivée", key, name, m.Method)
			continue
		}
		en := &Entry{Name: name, Size: m.Size, How: "extract", files: files}
		want := m.Name
		vs := append([]archive.Volume(nil), vols...)
		en.open = func() (io.ReaderAt, error) {
			return e.ext.open(key, name, m.Size, func(ctx context.Context) (io.ReadCloser, error) {
				match := func(_ int, x archive.Member) bool { return x.Name == want }
				var rc io.ReadCloser
				var err error
				switch how {
				case "rar":
					rc, _, err = archive.OpenRARMemberPassword(ctx, vs, pw, match, 0, 0)
				case "7z":
					rc, _, err = archive.Open7zMember(ctx, vs, match, 0, 0)
				case "zip":
					rc, _, err = archive.OpenZIPMember(vs, match)
				default:
					err = fmt.Errorf("format %s", how)
				}
				return rc, err
			})
		}
		out = append(out, en)
	}
	return out
}

// health : quelques articles de chaque fichier retenu, demandés sans être téléchargés (STAT).
func (e *Engine) health(ctx context.Context, rel *Release) error {
	if e.cfg.HealthSamples < 0 {
		return nil
	}
	type probe struct {
		f *segFile
		i int
	}
	var all []*segFile
	seen := map[*segFile]bool{}
	for _, en := range rel.Entries {
		for _, s := range en.files {
			if !seen[s] {
				seen[s] = true
				all = append(all, s)
			}
		}
	}
	var total int
	for _, s := range all {
		total += len(s.f.Segments)
	}
	var probes []probe
	want := e.cfg.HealthSamples
	for _, s := range all {
		n := len(s.f.Segments)
		k := max(1, want*n/max(total, 1))
		if n > 1 {
			probes = append(probes, probe{s, n - 1}) // dernier article : souvent le premier à disparaître
		}
		for j := 1; j <= k && n > 2; j++ {
			probes = append(probes, probe{s, j * (n - 1) / (k + 1)})
		}
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 12)
	missing, errs := 0, 0
	for _, p := range probes {
		wg.Add(1)
		sem <- struct{}{}
		go func(p probe) {
			defer wg.Done()
			defer func() { <-sem }()
			seg := p.f.f.Segments[p.i]
			ok, err := e.client.Stat(ctx, append([]string{seg.MessageID}, seg.Alternates...)...)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err != nil:
				errs++
			case !ok:
				missing++
			}
		}(p)
	}
	wg.Wait()
	rel.Checked, rel.Missing = len(probes), missing
	if missing > 0 {
		return permanent("articles disparus (%d sur %d vérifiés)", missing, len(probes))
	}
	if errs == len(probes) && errs > 0 {
		return errors.New("serveurs Usenet injoignables")
	}
	return nil
}
