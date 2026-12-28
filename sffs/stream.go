package main

// Lecture des octets chez le débrideur, sur le modèle du moteur debrid d'Ether :
//
//   - Le fichier est découpé en blocs de 1 Mio, gardés en mémoire et partagés par toutes les
//     ouvertures du même fichier (ffprobe, puis ffmpeg, puis ffmpeg relancé à chaque saut).
//   - Une requête HTTP couvre plusieurs blocs (runBlocks) ; chaque bloc est publié dès que ses
//     octets arrivent, donc une longue requête ne retarde pas le premier octet.
//   - Une lecture suivie déclenche une lecture anticipée (readAhead, plusieurs requêtes en
//     parallèle) ; un saut annule les requêtes anticipées devenues inutiles.
//   - L'en-tête et la fin du fichier (index MKV « Cues » / MP4 « moov ») restent en mémoire
//     tant que le fichier est récent : les allers-retours de l'analyse ne coûtent rien.
//   - Une réponse qui n'envoie plus rien pendant stallTimeout est abandonnée et reprise.
//   - La taille réelle (Content-Range) corrige la taille estimée ; une lecture au-delà de la fin
//     (416) rend la fin du fichier au lieu d'une erreur.

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	blockSize   = 1 << 20
	runBlocks   = 8  // blocs par requête HTTP (8 Mio)
	headBlocks  = 4  // en-tête gardé (4 Mio)
	tailBlocks  = 16 // fin gardée (16 Mio) : index du conteneur
	fileIdleTTL = 10 * time.Minute
)

var (
	stallTimeout = 15 * time.Second

	errStalled  = errors.New("flux bloqué (aucun octet reçu)")
	errCanceled = errors.New("lecture anticipée annulée")
	errPastEnd  = errors.New("au-delà de la fin du fichier")
)

// streamTuning : réglages (SFFS_CACHE_MB, SFFS_READAHEAD_MB, SFFS_CONNS).
type streamTuning struct {
	cacheBytes int64         // plafond mémoire des blocs non épinglés, tous fichiers confondus
	ahead      int64         // blocs lus d'avance
	conns      int           // requêtes simultanées par fichier
	stall      time.Duration // vide : stallTimeout (raccourci dans les tests)
}

func (t streamTuning) stallAfter() time.Duration {
	if t.stall > 0 {
		return t.stall
	}
	return stallTimeout
}

func envInt(name string, def int) int {
	if v, err := strconv.Atoi(strings.TrimSpace(os.Getenv(name))); err == nil && v > 0 {
		return v
	}
	return def
}

func loadStreamTuning() streamTuning {
	return streamTuning{
		cacheBytes: int64(envInt("SFFS_CACHE_MB", 512)) << 20,
		ahead:      int64(envInt("SFFS_READAHEAD_MB", 32)) * (1 << 20) / blockSize,
		conns:      envInt("SFFS_CONNS", 4),
	}
}

// ---------------------------------------------------------------- blocs et cache

type block struct {
	f      *remoteFile
	idx    int64
	data   []byte
	err    error
	done   chan struct{}
	pinned bool          // en-tête ou fin : hors LRU, libéré avec le fichier
	elem   *list.Element // place dans le LRU (nil si épinglé ou pas encore publié)
}

// blockCache : LRU global des blocs publiés non épinglés.
type blockCache struct {
	mu    sync.Mutex
	lru   *list.List
	bytes int64
	max   int64
}

func newBlockCache(max int64) *blockCache { return &blockCache{lru: list.New(), max: max} }

// add est appelé sans verrou de fichier (ordre des verrous : cache, puis fichier).
func (c *blockCache) add(b *block) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if b.elem != nil {
		return
	}
	b.elem = c.lru.PushFront(b)
	c.bytes += int64(len(b.data))
	for c.bytes > c.max && c.lru.Len() > 1 {
		old := c.lru.Back().Value.(*block)
		c.removeLocked(old)
		old.f.mu.Lock()
		if old.f.blocks[old.idx] == old {
			delete(old.f.blocks, old.idx)
		}
		old.f.mu.Unlock()
	}
}

func (c *blockCache) removeLocked(b *block) {
	if b.elem != nil {
		c.lru.Remove(b.elem)
		b.elem = nil
		c.bytes -= int64(len(b.data))
	}
}

func (c *blockCache) touch(b *block) {
	c.mu.Lock()
	if b.elem != nil {
		c.lru.MoveToFront(b.elem)
	}
	c.mu.Unlock()
}

func (c *blockCache) forget(bs []*block) {
	c.mu.Lock()
	for _, b := range bs {
		c.removeLocked(b)
	}
	c.mu.Unlock()
}

// ---------------------------------------------------------------- fichiers ouverts

// streamFiles garde un remoteFile par version et par source servie.
type streamFiles struct {
	tune  streamTuning
	cache *blockCache
	data  *http.Client
	mu    sync.Mutex
	files map[string]*remoteFile
}

func newStreamFiles(tune streamTuning, data *http.Client) *streamFiles {
	sf := &streamFiles{tune: tune, cache: newBlockCache(tune.cacheBytes), data: data, files: map[string]*remoteFile{}}
	go sf.janitor()
	return sf
}

// get renvoie le fichier de la version (créé au besoin) ; ref compte une ouverture.
// source identifie les octets servis (hash de la remplaçante comprise) : une autre source
// est un autre fichier, sans les blocs de la précédente.
func (sf *streamFiles) get(id, source string, size func() int64, setSize func(int64), url func(ctx context.Context, fresh bool) (string, error), ref bool) *remoteFile {
	key := id + "/" + source
	sf.mu.Lock()
	defer sf.mu.Unlock()
	f := sf.files[key]
	if f == nil {
		ctx, cancel := context.WithCancel(context.Background())
		f = &remoteFile{sf: sf, id: id, key: key, size: size, setSize: setSize, url: url,
			ctx: ctx, cancel: cancel, blocks: map[int64]*block{}, runs: map[*run]bool{},
			conns: make(chan struct{}, sf.tune.conns)}
		sf.files[key] = f
	}
	if ref {
		f.refs++
	}
	f.usedAt = time.Now()
	return f
}

func (sf *streamFiles) release(f *remoteFile) {
	sf.mu.Lock()
	f.refs--
	f.usedAt = time.Now()
	sf.mu.Unlock()
}

func (sf *streamFiles) janitor() {
	for range time.Tick(time.Minute) {
		sf.dropIdle(time.Now())
	}
}

func (sf *streamFiles) dropIdle(now time.Time) {
	var idle []*remoteFile
	sf.mu.Lock()
	for k, f := range sf.files {
		if f.refs <= 0 && now.Sub(f.usedAt) > fileIdleTTL {
			delete(sf.files, k)
			idle = append(idle, f)
		}
	}
	sf.mu.Unlock()
	for _, f := range idle {
		f.close()
	}
}

// stats : blocs en mémoire et fichiers suivis (pour l'interface).
func (sf *streamFiles) stats() (files int, cachedBytes int64) {
	sf.mu.Lock()
	files = len(sf.files)
	sf.mu.Unlock()
	sf.cache.mu.Lock()
	cachedBytes = sf.cache.bytes
	sf.cache.mu.Unlock()
	return
}

type run struct {
	first, last int64 // blocs couverts
	speculative bool
	owner       any // ouverture dont la lecture d'avance a lancé la requête (nil sinon)
	cancel      context.CancelFunc
}

type remoteFile struct {
	sf      *streamFiles
	id, key string
	size    func() int64
	setSize func(int64)
	url     func(ctx context.Context, fresh bool) (string, error)

	ctx    context.Context
	cancel context.CancelFunc
	conns  chan struct{}

	mu     sync.Mutex
	blocks map[int64]*block
	runs   map[*run]bool
	refs   int       // protégé par sf.mu
	usedAt time.Time // protégé par sf.mu
}

func (f *remoteFile) close() {
	f.cancel()
	f.mu.Lock()
	bs := make([]*block, 0, len(f.blocks))
	for _, b := range f.blocks {
		bs = append(bs, b)
	}
	f.blocks = map[int64]*block{}
	f.mu.Unlock()
	f.sf.cache.forget(bs)
}

func (f *remoteFile) nblocks() int64 {
	s := f.size()
	if s <= 0 {
		return 0
	}
	return (s + blockSize - 1) / blockSize
}

func (f *remoteFile) blockLen(idx int64) int64 {
	return min(int64(blockSize), f.size()-idx*blockSize)
}

func (f *remoteFile) isPinned(idx int64) bool {
	n := f.nblocks()
	return idx < headBlocks || idx >= n-tailBlocks
}

// startRunLocked réserve les blocs absents à partir de first (au plus n, contigus) et lance la
// requête qui les remplit. Renvoie false si rien n'était à demander.
func (f *remoteFile) startRunLocked(first, n int64, speculative bool, owner any) bool {
	nb := f.nblocks()
	if first < 0 || first >= nb || f.ctx.Err() != nil {
		return false
	}
	var bs []*block
	for idx := first; idx < first+n && idx < nb; idx++ {
		if f.blocks[idx] != nil {
			break
		}
		b := &block{f: f, idx: idx, done: make(chan struct{}), pinned: f.isPinned(idx)}
		f.blocks[idx] = b
		bs = append(bs, b)
	}
	if len(bs) == 0 {
		return false
	}
	ctx, cancel := context.WithCancel(f.ctx)
	r := &run{first: first, last: first + int64(len(bs)) - 1, speculative: speculative, owner: owner, cancel: cancel}
	f.runs[r] = true
	go f.fetch(ctx, r, bs)
	return true
}

// cancelSpeculativeLocked annule les lectures d'avance de owner qui ne couvrent pas idx (saut).
// Celles d'une autre ouverture du même fichier restent : elles servent son propre lecteur.
func (f *remoteFile) cancelSpeculativeLocked(idx int64, owner any) {
	for r := range f.runs {
		if r.speculative && owner != nil && r.owner == owner && (idx < r.first || idx > r.last+1) {
			r.cancel()
		}
	}
}

func (f *remoteFile) speculativeRunsLocked(owner any) int {
	n := 0
	for r := range f.runs {
		if r.speculative && r.owner == owner {
			n++
		}
	}
	return n
}

// publish remplit un bloc ; en erreur, il quitte la table pour qu'un lecteur le redemande.
func (f *remoteFile) publish(b *block, data []byte, err error) {
	f.mu.Lock()
	b.data, b.err = data, err
	if err != nil && f.blocks[b.idx] == b {
		delete(f.blocks, b.idx)
	}
	f.mu.Unlock()
	close(b.done)
	if err == nil && !b.pinned {
		f.sf.cache.add(b)
	}
}

// fetch lit les blocs bs d'une seule requête de plage.
func (f *remoteFile) fetch(ctx context.Context, r *run, bs []*block) {
	next := 0
	defer func() {
		r.cancel()
		f.mu.Lock()
		delete(f.runs, r)
		f.mu.Unlock()
		for _, b := range bs[next:] {
			if ctx.Err() != nil {
				f.publish(b, nil, errCanceled)
			} else {
				f.publish(b, nil, errStalled)
			}
		}
	}()
	select {
	case f.conns <- struct{}{}:
		defer func() { <-f.conns }()
	case <-ctx.Done():
		return
	}
	start := bs[0].idx * blockSize
	end := bs[len(bs)-1].idx*blockSize + f.blockLen(bs[len(bs)-1].idx) - 1
	body, err := f.open(ctx, start, end)
	if err != nil {
		if errors.Is(err, errPastEnd) || errors.Is(err, errCanceled) {
			for _, b := range bs {
				f.publish(b, nil, err)
			}
			next = len(bs)
			return
		}
		if ctx.Err() == nil {
			log.Printf("flux %s octets %d-%d : %v", f.id, start, end, err)
		}
		for _, b := range bs {
			f.publish(b, nil, err)
		}
		next = len(bs)
		return
	}
	defer body.Close()
	// Garde anti-blocage : une réponse muette pendant stallTimeout est fermée.
	stall := time.AfterFunc(f.sf.tune.stallAfter(), func() { body.Close() })
	defer stall.Stop()
	for next < len(bs) {
		b := bs[next]
		n := f.blockLen(b.idx)
		if n <= 0 { // la taille réelle est plus petite que l'estimation
			f.publish(b, nil, errPastEnd)
			next++
			continue
		}
		buf := make([]byte, n)
		got, err := readFullStall(body, buf, stall, f.sf.tune.stallAfter())
		if err != nil {
			// Flux coupé ou muet (fermé par la garde) : les blocs restants sont rendus en
			// errStalled par le defer, et redemandés par qui les attend.
			if ctx.Err() == nil {
				log.Printf("flux %s bloc %d (%d octets reçus) : %v", f.id, b.idx, got, redactErr(err))
			}
			return
		}
		f.publish(b, buf, nil)
		next++
	}
}

// readFullStall lit len(buf) octets en réarmant la garde anti-blocage à chaque arrivée.
func readFullStall(r io.Reader, buf []byte, stall *time.Timer, after time.Duration) (int, error) {
	got := 0
	for got < len(buf) {
		n, err := r.Read(buf[got:])
		if n > 0 {
			got += n
			stall.Reset(after)
		}
		if err != nil {
			if got == len(buf) {
				return got, nil
			}
			if errors.Is(err, io.EOF) {
				err = io.ErrUnexpectedEOF
			}
			return got, err
		}
	}
	return got, nil
}

// open lance GET Range start-end. Un lien refusé est renégocié une fois ; un 416 apprend la
// taille réelle ; Content-Range corrige une taille estimée.
func (f *remoteFile) open(ctx context.Context, start, end int64) (io.ReadCloser, error) {
	var last error
	for attempt := 0; attempt < 2; attempt++ {
		u, err := f.url(ctx, attempt > 0)
		if err != nil {
			return nil, err
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
		req.Header.Set("User-Agent", "Mozilla/5.0")
		resp, err := f.sf.data.Do(req)
		if err != nil {
			last = redactErr(err)
			continue
		}
		switch {
		case resp.StatusCode == http.StatusPartialContent:
			if total := contentRangeTotal(resp.Header.Get("Content-Range")); total > 0 && total != f.size() {
				f.learn(total)
			}
			return resp.Body, nil
		case resp.StatusCode == http.StatusOK && start == 0:
			if resp.ContentLength > 0 && resp.ContentLength != f.size() {
				f.learn(resp.ContentLength)
			}
			return resp.Body, nil
		case resp.StatusCode == http.StatusRequestedRangeNotSatisfiable:
			resp.Body.Close()
			// Taille surestimée : la vraie taille corrige le fichier ; les blocs encore dedans
			// sont redemandés par le lecteur avec la nouvelle taille (pas de nouveau lien).
			total := contentRangeTotal(resp.Header.Get("Content-Range"))
			if total > 0 && total != f.size() {
				f.learn(total)
			}
			if total > 0 && start < total {
				return nil, errCanceled
			}
			return nil, errPastEnd
		}
		io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
		resp.Body.Close()
		last = fmt.Errorf("statut %d", resp.StatusCode)
	}
	return nil, last
}

func (f *remoteFile) learn(total int64) {
	log.Printf("taille %s : %d annoncés -> %d réels", f.id, f.size(), total)
	f.setSize(total)
}

// contentRangeTotal lit la taille totale de « bytes a-b/total » ou « bytes */total ».
func contentRangeTotal(cr string) int64 {
	i := strings.LastIndexByte(cr, '/')
	if i < 0 {
		return 0
	}
	n, err := strconv.ParseInt(strings.TrimSpace(cr[i+1:]), 10, 64)
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

// block attend le bloc idx (en lançant sa requête au besoin).
func (f *remoteFile) block(ctx context.Context, idx int64, owner any) ([]byte, error) {
	for attempt := 0; attempt < 5; attempt++ {
		f.mu.Lock()
		if idx >= f.nblocks() {
			f.mu.Unlock()
			return nil, io.EOF
		}
		b := f.blocks[idx]
		if b == nil {
			f.cancelSpeculativeLocked(idx, owner)
			f.startRunLocked(idx, runBlocks, false, nil)
			b = f.blocks[idx]
		}
		f.mu.Unlock()
		if b == nil {
			return nil, io.EOF
		}
		select {
		case <-b.done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		switch {
		case b.err == nil:
			f.sf.cache.touch(b)
			return b.data, nil
		case errors.Is(b.err, errPastEnd):
			return nil, io.EOF
		case errors.Is(b.err, errCanceled), errors.Is(b.err, errStalled):
			continue // requête annulée par un saut ou flux coupé : on redemande
		default:
			if attempt > 1 {
				return nil, b.err
			}
		}
	}
	return nil, errStalled
}

// readAhead garde au moins ahead blocs d'avance derrière last, en requêtes de runBlocks.
func (f *remoteFile) readAhead(last int64, owner any) {
	ahead := f.sf.tune.ahead
	maxRuns := max(1, f.sf.tune.conns-1) // une connexion reste libre pour un saut
	f.mu.Lock()
	defer f.mu.Unlock()
	for idx := last + 1; idx <= last+ahead && idx < f.nblocks(); {
		if f.blocks[idx] != nil {
			idx++
			continue
		}
		if f.speculativeRunsLocked(owner) >= maxRuns {
			return
		}
		// Toujours une requête entière : compléter la fenêtre bloc par bloc multiplierait les
		// requêtes (les CDN limitent le nombre de requêtes, pas les octets).
		f.startRunLocked(idx, runBlocks, true, owner)
		idx += runBlocks
	}
}

// prefetch demande l'en-tête (en attendant le premier bloc : la taille réelle est alors
// connue) puis la fin du fichier.
func (f *remoteFile) prefetch(ctx context.Context, tail bool) error {
	f.mu.Lock()
	f.startRunLocked(0, headBlocks, false, nil)
	f.mu.Unlock()
	if _, err := f.block(ctx, 0, nil); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if tail {
		f.mu.Lock()
		if n := f.nblocks(); n > headBlocks {
			f.startRunLocked(max(headBlocks, n-tailBlocks), tailBlocks, false, nil)
		}
		f.mu.Unlock()
	}
	return nil
}

// readAt remplit p à partir de off pour l'ouverture owner ; sequential déclenche sa lecture
// d'avance.
func (f *remoteFile) readAt(ctx context.Context, p []byte, off int64, sequential bool, owner any) (int, error) {
	size := f.size()
	if off >= size {
		return 0, io.EOF
	}
	end := min(off+int64(len(p)), size)
	first, last := off/blockSize, (end-1)/blockSize
	if sequential {
		defer f.readAhead(last, owner)
	}
	n := 0
	for idx := first; idx <= last; idx++ {
		data, err := f.block(ctx, idx, owner)
		if err != nil {
			if errors.Is(err, io.EOF) || n > 0 {
				return n, io.EOF
			}
			return n, err
		}
		from := int64(0)
		if idx == first {
			from = off - idx*blockSize
		}
		if from >= int64(len(data)) {
			return n, io.EOF
		}
		n += copy(p[n:], data[from:])
	}
	if int64(n) < int64(len(p)) {
		return n, io.EOF
	}
	return n, nil
}
