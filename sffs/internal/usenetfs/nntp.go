// Package usenetfs lit des releases Usenet directement sur les serveurs NNTP, sans les
// télécharger : un NZB devient une liste de fichiers lisibles à n'importe quel endroit
// (io.ReaderAt), qu'ils soient postés tels quels, en archives RAR / 7z / ZIP (stockées,
// chiffrées ou compressées) ou en volumes découpés, noms brouillés compris (par2).
//
// Les briques de format (NZB, yEnc, archives, par2) viennent d'Ether (internal/nzb, yenc,
// archive, par2) ; ce paquet y ajoute les connexions NNTP, la lecture par article avec cache
// et lecture anticipée, l'analyse d'une release et l'extraction des archives compressées.
package usenetfs

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"sffs/internal/yenc"
)

// Provider : un serveur Usenet. Les serveurs principaux se partagent les lectures (le moins
// chargé d'abord) ; un serveur de secours (Backup) n'est interrogé que si aucun principal n'a
// l'article ou ne répond. Entre secours, l'ordre de la liste est l'ordre de préférence.
type Provider struct {
	Name     string `json:"name"`
	Host     string `json:"host"`
	Port     int    `json:"port"`
	TLS      bool   `json:"tls"`
	User     string `json:"user"`
	Pass     string `json:"pass"`
	Conns    int    `json:"conns"`
	Backup   bool   `json:"backup"`
	Disabled bool   `json:"disabled,omitempty"`

	TLSConfig *tls.Config `json:"-"` // tests
}

var (
	// ErrNoArticle : l'article n'existe sur aucun serveur.
	ErrNoArticle = errors.New("usenet : article absent")
	errAuth      = errors.New("usenet : identifiants refusés")
)

const (
	idleKeep    = 50 * time.Second
	dialTimeout = 15 * time.Second
	ioTimeout   = 45 * time.Second
)

type nconn struct {
	c    net.Conn
	r    *bufio.Reader
	w    *bufio.Writer
	used time.Time
}

func (c *nconn) close() { c.c.Close() }

// pool : connexions d'un serveur, au plus Conns à la fois.
type pool struct {
	p    Provider
	sem  chan struct{}
	mu   sync.Mutex
	idle []*nconn
	down time.Time // serveur écarté jusqu'à cette heure (identifiants refusés, panne)
	warn time.Time

	retired bool // remplacé par une nouvelle configuration : connexions fermées après usage
	lastErr string
	lastAt  time.Time
	avgMs   float64 // temps moyen d'un article (moyenne glissante)
}

func newPool(p Provider) *pool {
	if p.Conns <= 0 {
		p.Conns = 8
	}
	if p.Port == 0 {
		p.Port = 119
		if p.TLS {
			p.Port = 563
		}
	}
	return &pool{p: p, sem: make(chan struct{}, p.Conns)}
}

func (p *pool) isDown() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return time.Now().Before(p.down)
}

func (p *pool) setDown(d time.Duration, why error) {
	p.mu.Lock()
	p.down = time.Now().Add(d)
	p.lastErr, p.lastAt = why.Error(), time.Now()
	logIt := time.Since(p.warn) > 10*time.Minute
	if logIt {
		p.warn = time.Now()
	}
	p.mu.Unlock()
	if logIt {
		log.Printf("usenet : serveur %s écarté %s : %v", p.p.Name, d, why)
	}
}

func (p *pool) get(ctx context.Context) (*nconn, error) {
	select {
	case p.sem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	p.mu.Lock()
	for len(p.idle) > 0 {
		c := p.idle[len(p.idle)-1]
		p.idle = p.idle[:len(p.idle)-1]
		if time.Since(c.used) < idleKeep {
			p.mu.Unlock()
			return c, nil
		}
		c.close()
	}
	p.mu.Unlock()
	c, err := p.dial(ctx)
	if err != nil {
		<-p.sem
		return nil, err
	}
	return c, nil
}

func (p *pool) put(c *nconn, reuse bool) {
	p.mu.Lock()
	if reuse && !p.retired {
		c.used = time.Now()
		p.idle = append(p.idle, c)
	} else {
		c.close()
	}
	p.mu.Unlock()
	<-p.sem
}

func (p *pool) closeIdle() {
	p.mu.Lock()
	for _, c := range p.idle {
		c.close()
	}
	p.idle = nil
	p.mu.Unlock()
}

func (p *pool) dial(ctx context.Context) (*nconn, error) {
	addr := net.JoinHostPort(p.p.Host, strconv.Itoa(p.p.Port))
	d := &net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second}
	var raw net.Conn
	var err error
	if p.p.TLS {
		cfg := p.p.TLSConfig
		if cfg == nil {
			cfg = &tls.Config{ServerName: p.p.Host, MinVersion: tls.VersionTLS12}
		}
		raw, err = (&tls.Dialer{NetDialer: d, Config: cfg}).DialContext(ctx, "tcp", addr)
	} else {
		raw, err = d.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return nil, fmt.Errorf("%s : connexion : %w", p.p.Name, err)
	}
	c := &nconn{c: raw, r: bufio.NewReaderSize(raw, 64<<10), w: bufio.NewWriterSize(raw, 4<<10)}
	raw.SetDeadline(time.Now().Add(dialTimeout))
	code, msg, err := c.status()
	if err != nil || (code != 200 && code != 201) {
		c.close()
		if err == nil {
			err = fmt.Errorf("accueil %d %s", code, msg)
		}
		return nil, fmt.Errorf("%s : %w", p.p.Name, err)
	}
	if p.p.User != "" {
		code, _, err = c.cmd("AUTHINFO USER " + p.p.User)
		if err == nil && code == 381 {
			code, _, err = c.cmd("AUTHINFO PASS " + p.p.Pass)
		}
		if err != nil || code != 281 {
			c.close()
			if err == nil {
				err = fmt.Errorf("%w (%d)", errAuth, code)
			}
			return nil, fmt.Errorf("%s : %w", p.p.Name, err)
		}
	}
	raw.SetDeadline(time.Time{})
	return c, nil
}

func (c *nconn) status() (int, string, error) {
	line, err := c.r.ReadString('\n')
	if err != nil {
		return 0, "", err
	}
	line = strings.TrimRight(line, "\r\n")
	if len(line) < 3 {
		return 0, line, fmt.Errorf("réponse NNTP invalide")
	}
	code, err := strconv.Atoi(line[:3])
	if err != nil {
		return 0, line, fmt.Errorf("réponse NNTP invalide")
	}
	return code, strings.TrimSpace(line[3:]), nil
}

func (c *nconn) cmd(s string) (int, string, error) {
	if _, err := c.w.WriteString(s + "\r\n"); err != nil {
		return 0, "", err
	}
	if err := c.w.Flush(); err != nil {
		return 0, "", err
	}
	return c.status()
}

// dotReader : corps d'article ligne par ligne, points doublés retirés, fin au "." seul.
type dotReader struct {
	r    *bufio.Reader
	buf  []byte
	done bool
}

func (d *dotReader) ReadLine() ([]byte, error) {
	if d.done {
		return nil, io.EOF
	}
	line, err := d.r.ReadSlice('\n')
	if err == bufio.ErrBufferFull {
		d.buf = append(d.buf[:0], line...)
		for err == bufio.ErrBufferFull {
			line, err = d.r.ReadSlice('\n')
			d.buf = append(d.buf, line...)
		}
		line = d.buf
	}
	if err != nil {
		return nil, err
	}
	line = line[:len(line)-1]
	if n := len(line); n > 0 && line[n-1] == '\r' {
		line = line[:n-1]
	}
	if len(line) == 1 && line[0] == '.' {
		d.done = true
		return nil, io.EOF
	}
	if len(line) > 1 && line[0] == '.' && line[1] == '.' {
		line = line[1:]
	}
	return line, nil
}

func (d *dotReader) drain() error {
	for !d.done {
		if _, err := d.ReadLine(); err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
	}
	return nil
}

// body récupère et décode un article. ErrNoArticle si le serveur ne l'a pas.
func (p *pool) body(ctx context.Context, id string) (*yenc.Part, error) {
	c, err := p.get(ctx)
	if err != nil {
		return nil, err
	}
	dl := time.Now().Add(ioTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(dl) {
		dl = d
	}
	c.c.SetDeadline(dl)
	stop := context.AfterFunc(ctx, func() { c.c.SetDeadline(time.Now()) })
	defer stop()
	code, msg, err := c.cmd("BODY <" + id + ">")
	if err != nil {
		p.put(c, false)
		return nil, fmt.Errorf("%s : %w", p.p.Name, err)
	}
	switch code {
	case 222:
	case 430, 423:
		p.put(c, true)
		return nil, ErrNoArticle
	default:
		p.put(c, false)
		return nil, fmt.Errorf("%s : BODY %d %s", p.p.Name, code, msg)
	}
	dr := &dotReader{r: c.r}
	part, derr := yenc.DecodeLines(dr, nil)
	if err := dr.drain(); err != nil {
		p.put(c, false)
		return nil, fmt.Errorf("%s : %w", p.p.Name, err)
	}
	c.c.SetDeadline(time.Time{})
	p.put(c, true)
	return part, derr
}

func (p *pool) stat(ctx context.Context, id string) (bool, error) {
	c, err := p.get(ctx)
	if err != nil {
		return false, err
	}
	c.c.SetDeadline(time.Now().Add(ioTimeout))
	code, msg, err := c.cmd("STAT <" + id + ">")
	if err != nil {
		p.put(c, false)
		return false, err
	}
	c.c.SetDeadline(time.Time{})
	switch code {
	case 223:
		p.put(c, true)
		return true, nil
	case 430, 423:
		p.put(c, true)
		return false, nil
	}
	p.put(c, false)
	return false, fmt.Errorf("%s : STAT %d %s", p.p.Name, code, msg)
}

// Client : tous les serveurs, remplaçables à chaud (SetProviders).
type Client struct {
	mu    sync.RWMutex
	pools []*pool
	usage *usageBook
}

func NewClient(ps []Provider) *Client {
	c := &Client{usage: newUsageBook("")}
	c.SetProviders(ps)
	return c
}

func samePool(a, b Provider) bool {
	return a.Name == b.Name && a.Host == b.Host && a.Port == b.Port && a.TLS == b.TLS && a.User == b.User &&
		a.Pass == b.Pass && a.Conns == b.Conns
}

// SetProviders applique une nouvelle liste : les serveurs inchangés gardent leurs connexions,
// les autres sont fermés dès que leurs lectures en cours sont finies.
func (c *Client) SetProviders(ps []Provider) {
	c.mu.Lock()
	old := c.pools
	var pools []*pool
	for _, p := range ps {
		if p.Disabled {
			continue
		}
		var kept *pool
		for _, o := range old {
			if samePool(o.p, newPool(p).p) {
				kept = o
				break
			}
		}
		if kept == nil {
			kept = newPool(p)
		}
		kept.mu.Lock()
		kept.p.Backup = p.Backup
		kept.mu.Unlock()
		pools = append(pools, kept)
	}
	c.pools = pools
	c.mu.Unlock()
	for _, o := range old {
		if !slices.Contains(pools, o) {
			o.mu.Lock()
			o.retired = true
			o.mu.Unlock()
			o.closeIdle()
		}
	}
}

// order : principaux du moins chargé au plus chargé, puis secours dans l'ordre de la liste.
func (c *Client) order() []*pool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	var prim, back []*pool
	for _, p := range c.pools {
		p.mu.Lock()
		b := p.p.Backup
		p.mu.Unlock()
		if b {
			back = append(back, p)
		} else {
			prim = append(prim, p)
		}
	}
	load := func(p *pool) float64 { return float64(len(p.sem)) / float64(cap(p.sem)) }
	sort.SliceStable(prim, func(i, j int) bool { return load(prim[i]) < load(prim[j]) })
	return append(prim, back...)
}

// Close ferme les connexions inactives.
func (c *Client) Close() {
	c.mu.RLock()
	defer c.mu.RUnlock()
	for _, p := range c.pools {
		p.closeIdle()
	}
}

// fail : écarte un serveur selon l'erreur (identifiants : 10 min ; connexion : 30 s).
func (p *pool) fail(err error) {
	p.mu.Lock()
	p.lastErr, p.lastAt = err.Error(), time.Now()
	p.mu.Unlock()
	switch {
	case errors.Is(err, errAuth):
		p.setDown(10*time.Minute, err)
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
	default:
		var ne net.Error
		if errors.As(err, &ne) || strings.Contains(err.Error(), "connexion") || strings.Contains(err.Error(), "accueil") {
			p.setDown(30*time.Second, err)
		}
	}
}

func (p *pool) took(d time.Duration) {
	p.mu.Lock()
	ms := float64(d.Microseconds()) / 1000
	if p.avgMs == 0 {
		p.avgMs = ms
	} else {
		p.avgMs = 0.9*p.avgMs + 0.1*ms
	}
	p.mu.Unlock()
}

// Body : l'article sur le premier serveur qui l'a (principaux d'abord, puis secours ; articles
// de remplacement compris). Un article corrompu (CRC) est redemandé ailleurs ; à défaut, la
// version corrompue sert.
func (c *Client) Body(ctx context.Context, ids ...string) (*yenc.Part, error) {
	var lastErr error = ErrNoArticle
	var damaged *yenc.Part
	for _, p := range c.order() {
		if p.isDown() {
			continue
		}
		for _, id := range ids {
			var part *yenc.Part
			var err error
			t0 := time.Now()
			for attempt := 0; attempt < 2; attempt++ {
				part, err = p.body(ctx, id)
				if err == nil || errors.Is(err, ErrNoArticle) || ctx.Err() != nil || isDecodeErr(err) {
					break
				}
			}
			switch {
			case err == nil:
				p.took(time.Since(t0))
				c.usage.add(p.p.Name, func(u *Usage) {
					u.Bytes += int64(len(part.Data))
					u.Articles++
				})
				return part, nil
			case errors.Is(err, ErrNoArticle):
				c.usage.add(p.p.Name, func(u *Usage) { u.Missing++ })
				continue
			case isDecodeErr(err):
				c.usage.add(p.p.Name, func(u *Usage) { u.Errors++ })
				if part != nil && damaged == nil {
					damaged = part
				}
				lastErr = err
				continue
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			c.usage.add(p.p.Name, func(u *Usage) { u.Errors++ })
			p.fail(err)
			lastErr = err
			break
		}
	}
	if damaged != nil {
		return damaged, nil
	}
	if errors.Is(lastErr, ErrNoArticle) {
		return nil, ErrNoArticle
	}
	return nil, lastErr
}

func isDecodeErr(err error) bool {
	return errors.Is(err, yenc.ErrCRCMismatch) || errors.Is(err, yenc.ErrSizeMismatch) ||
		errors.Is(err, yenc.ErrNoHeader) || errors.Is(err, yenc.ErrTruncated) || errors.Is(err, yenc.ErrMalformed)
}

// Stat : l'article existe-t-il sur au moins un serveur ?
func (c *Client) Stat(ctx context.Context, ids ...string) (bool, error) {
	var lastErr error
	asked := false
	for _, p := range c.order() {
		if p.isDown() {
			continue
		}
		for _, id := range ids {
			ok, err := p.stat(ctx, id)
			if err != nil {
				if ctx.Err() != nil {
					return false, ctx.Err()
				}
				p.fail(err)
				lastErr = err
				break
			}
			asked = true
			if ok {
				return true, nil
			}
		}
	}
	if !asked && lastErr != nil {
		return false, lastErr
	}
	return false, nil
}

// Check : connexion et identifiants de chaque serveur (pour l'interface).
func (c *Client) Check(ctx context.Context) map[string]error {
	out := map[string]error{}
	c.mu.RLock()
	pools := append([]*pool(nil), c.pools...)
	c.mu.RUnlock()
	for _, p := range pools {
		cn, err := p.get(ctx)
		if err == nil {
			p.put(cn, true)
		} else {
			p.fail(err)
		}
		out[p.p.Name] = err
	}
	return out
}

// TestProvider : connexion et identifiants d'un serveur, hors configuration (formulaire).
func TestProvider(ctx context.Context, p Provider) (time.Duration, error) {
	pl := newPool(p)
	t0 := time.Now()
	c, err := pl.dial(ctx)
	if err != nil {
		return 0, err
	}
	d := time.Since(t0)
	c.cmd("QUIT")
	c.close()
	return d, nil
}

// ProviderState : état courant d'un serveur (interface).
type ProviderState struct {
	Name      string    `json:"name"`
	Backup    bool      `json:"backup"`
	InUse     int       `json:"in_use"`
	Max       int       `json:"max"`
	Idle      int       `json:"idle"`
	Down      bool      `json:"down"`
	DownUntil time.Time `json:"down_until,omitzero"`
	LastError string    `json:"last_error,omitempty"`
	LastAt    time.Time `json:"last_error_at,omitzero"`
	AvgMs     float64   `json:"avg_ms"`
}

func (c *Client) States() []ProviderState {
	c.mu.RLock()
	defer c.mu.RUnlock()
	var out []ProviderState
	for _, p := range c.pools {
		p.mu.Lock()
		st := ProviderState{Name: p.p.Name, Backup: p.p.Backup, InUse: len(p.sem), Max: cap(p.sem), Idle: len(p.idle),
			LastError: p.lastErr, LastAt: p.lastAt, AvgMs: p.avgMs}
		if time.Now().Before(p.down) {
			st.Down, st.DownUntil = true, p.down
		}
		p.mu.Unlock()
		out = append(out, st)
	}
	return out
}
