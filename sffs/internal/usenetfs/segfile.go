package usenetfs

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"sync"
	"sync/atomic"
	"time"

	"sffs/internal/nzb"
	"sffs/internal/yenc"
)

// segCache : articles décodés gardés en mémoire (LRU, plafond en octets), partagés par toutes
// les lectures ; une seule récupération à la fois par article.
type segCache struct {
	mu      sync.Mutex
	lru     *list.List
	items   map[string]*list.Element
	pending map[string]*segCall
	bytes   int64
	max     int64
}

type segEntry struct {
	id   string
	part *yenc.Part
}

type segCall struct {
	done chan struct{}
	part *yenc.Part
	err  error
}

func newSegCache(max int64) *segCache {
	return &segCache{lru: list.New(), items: map[string]*list.Element{}, pending: map[string]*segCall{}, max: max}
}

func (c *segCache) get(ctx context.Context, id string, fetch func(context.Context) (*yenc.Part, error)) (*yenc.Part, error) {
	c.mu.Lock()
	if e, ok := c.items[id]; ok {
		c.lru.MoveToFront(e)
		p := e.Value.(*segEntry).part
		c.mu.Unlock()
		return p, nil
	}
	if call, ok := c.pending[id]; ok {
		c.mu.Unlock()
		select {
		case <-call.done:
			return call.part, call.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	call := &segCall{done: make(chan struct{})}
	c.pending[id] = call
	c.mu.Unlock()
	// La récupération continue même si ce lecteur abandonne (d'autres l'attendent peut-être).
	fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	call.part, call.err = fetch(fctx)
	cancel()
	c.mu.Lock()
	delete(c.pending, id)
	if call.err == nil {
		c.items[id] = c.lru.PushFront(&segEntry{id: id, part: call.part})
		c.bytes += int64(len(call.part.Data))
		for c.bytes > c.max && c.lru.Len() > 1 {
			old := c.lru.Back()
			e := old.Value.(*segEntry)
			c.lru.Remove(old)
			delete(c.items, e.id)
			c.bytes -= int64(len(e.part.Data))
		}
	}
	c.mu.Unlock()
	close(call.done)
	return call.part, call.err
}

// segFile : un fichier du NZB, lisible à n'importe quel endroit. La taille exacte et la taille
// des articles viennent de l'en-tête yEnc du premier article ; les articles sont supposés de
// même taille (dernier excepté), ce qui est vérifié à chaque lecture et corrigé sinon.
type segFile struct {
	e    *Engine
	f    *nzb.File
	name string // nom yEnc (souvent le vrai nom d'un fichier au nom brouillé)
	size int64
	part int64
	head []byte // premier article (en-têtes d'archive, signature, empreinte par2)

	mu       sync.Mutex
	begins   map[int]int64 // début (0-based) connu de chaque article
	last     int           // dernier article lu (lecture anticipée)
	ahead    int           // dernier article demandé d'avance
	zeroFill atomic.Bool   // article introuvable : zéros au lieu d'une erreur (lecture vidéo)
	missing  atomic.Int64
}

func (e *Engine) openSegFile(ctx context.Context, f *nzb.File) (*segFile, error) {
	if len(f.Segments) == 0 {
		return nil, fmt.Errorf("%s : aucun article", f.Name)
	}
	p, err := e.segment(ctx, f, 0)
	if err != nil {
		return nil, fmt.Errorf("%s : premier article : %w", f.Name, err)
	}
	h := p.Header
	s := &segFile{e: e, f: f, name: h.Name, head: p.Data, begins: map[int]int64{0: 0}, last: -10, ahead: -1}
	s.size = h.Size
	s.part = h.PartSize()
	if !h.Multipart || len(f.Segments) == 1 {
		s.part = int64(len(p.Data))
		if s.size <= 0 {
			s.size = int64(len(p.Data))
		}
	}
	if s.part <= 0 || s.size <= 0 {
		return nil, fmt.Errorf("%s : en-tête yEnc sans taille", f.Name)
	}
	return s, nil
}

func (e *Engine) segment(ctx context.Context, f *nzb.File, i int) (*yenc.Part, error) {
	seg := f.Segments[i]
	return e.cache.get(ctx, seg.MessageID, func(ctx context.Context) (*yenc.Part, error) {
		ids := append([]string{seg.MessageID}, seg.Alternates...)
		return e.client.Body(ctx, ids...)
	})
}

func (s *segFile) Size() int64 { return s.size }

// locate : article qui contient off, et son début.
func (s *segFile) locate(ctx context.Context, off int64) (int, *yenc.Part, int64, error) {
	n := len(s.f.Segments)
	i := int(off / s.part)
	if i >= n {
		i = n - 1
	}
	for tries := 0; tries < 64; tries++ {
		p, err := s.e.segment(ctx, s.f, i)
		if err != nil {
			return i, nil, 0, err
		}
		begin := p.Header.Begin - 1
		if !p.Header.Multipart {
			begin = 0
		}
		s.mu.Lock()
		s.begins[i] = begin
		s.mu.Unlock()
		end := begin + int64(len(p.Data))
		switch {
		case off >= begin && off < end:
			return i, p, begin, nil
		case off < begin && i > 0:
			step := int((begin - off) / s.part)
			i -= max(1, step)
		case off >= end && i < n-1:
			step := int((off - end) / s.part)
			i += max(1, step)
		default:
			return i, nil, 0, fmt.Errorf("%s : octet %d hors des articles", s.f.Name, off)
		}
		i = min(max(i, 0), n-1)
	}
	return 0, nil, 0, fmt.Errorf("%s : articles de tailles irrégulières", s.f.Name)
}

// expectedBegin : début présumé d'un article (pour les zéros d'un article manquant).
func (s *segFile) expectedBegin(i int) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if b, ok := s.begins[i]; ok {
		return b
	}
	return int64(i) * s.part
}

func (s *segFile) ReadAt(p []byte, off int64) (int, error) {
	return s.readAt(context.Background(), p, off)
}

func (s *segFile) readAt(ctx context.Context, p []byte, off int64) (int, error) {
	if off >= s.size {
		return 0, io.EOF
	}
	n := 0
	for n < len(p) && off < s.size {
		i, part, begin, err := s.locate(ctx, off)
		var data []byte
		if err != nil {
			if !errors.Is(err, ErrNoArticle) || !s.zeroFill.Load() {
				return n, err
			}
			// Article perdu partout : des zéros (une image abîmée plutôt qu'une lecture coupée).
			if s.missing.Add(1) <= 3 {
				log.Printf("usenet : %s : article %d introuvable, remplacé par des zéros", s.f.Name, i+1)
			}
			begin = s.expectedBegin(i)
			end := min(begin+s.part, s.size)
			if off < begin || off >= end {
				return n, err
			}
			data = make([]byte, end-begin)
		} else {
			data = part.Data
		}
		c := copy(p[n:], data[off-begin:])
		n += c
		off += int64(c)
		s.readAhead(i)
	}
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

// readAhead : une lecture suivie demande les articles suivants d'avance.
func (s *segFile) readAhead(i int) {
	depth := s.e.cfg.ReadAhead
	if depth <= 0 {
		return
	}
	s.mu.Lock()
	seq := i == s.last || i == s.last+1
	s.last = i
	from := max(i+1, s.ahead+1)
	to := min(i+depth, len(s.f.Segments)-1)
	if !seq || from > to {
		s.mu.Unlock()
		return
	}
	s.ahead = to
	s.mu.Unlock()
	for j := from; j <= to; j++ {
		j := j
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			_, _ = s.e.segment(ctx, s.f, j)
		}()
	}
}
