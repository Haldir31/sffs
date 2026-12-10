package usenetfs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
)

// Les fichiers sont servis comme des adresses nzb://usenet/<clé>/<nom> : le transport HTTP de
// l'appelant (http.Transport.RegisterProtocol) les lit avec des requêtes Range ordinaires, sans
// port ni serveur web.

// Scheme : protocole à enregistrer sur le transport.
const Scheme = "nzb"

// URL : adresse d'un fichier d'une release.
func URL(key, name string) string {
	return Scheme + "://usenet/" + url.PathEscape(key) + "/" + url.PathEscape(name)
}

// Source : NZB d'une release qui n'est plus en mémoire (après un redémarrage).
type Source func(ctx context.Context, key string) ([]byte, Hint, error)

// Transport : http.RoundTripper du protocole nzb.
type Transport struct {
	E      *Engine
	Source Source
	// OnPermanent : la release ne sera jamais lisible (à écarter par l'appelant).
	OnPermanent func(key string, err error)

	mu   sync.Mutex
	busy map[string]chan struct{}
}

func (t *Transport) release(ctx context.Context, key string) (*Release, error) {
	for {
		if r := t.E.Cached(key); r != nil {
			return r, nil
		}
		t.mu.Lock()
		if t.busy == nil {
			t.busy = map[string]chan struct{}{}
		}
		ch, running := t.busy[key]
		if !running {
			ch = make(chan struct{})
			t.busy[key] = ch
			t.mu.Unlock()
			break
		}
		t.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	defer func() {
		t.mu.Lock()
		close(t.busy[key])
		delete(t.busy, key)
		t.mu.Unlock()
	}()
	if t.Source == nil {
		return nil, errors.New("release inconnue")
	}
	data, hint, err := t.Source(ctx, key)
	if err != nil {
		return nil, err
	}
	return t.E.Analyze(ctx, key, data, hint)
}

func (t *Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	parts := strings.SplitN(strings.TrimPrefix(req.URL.EscapedPath(), "/"), "/", 2)
	if len(parts) != 2 {
		return status(req, http.StatusNotFound), nil
	}
	key, _ := url.PathUnescape(parts[0])
	name, _ := url.PathUnescape(parts[1])
	rel, err := t.release(req.Context(), key)
	if err != nil {
		var p *PermanentError
		if errors.As(err, &p) {
			if t.OnPermanent != nil {
				t.OnPermanent(key, err)
			}
			return status(req, http.StatusGone), nil
		}
		return nil, err
	}
	en := rel.Find(name)
	if en == nil {
		return status(req, http.StatusNotFound), nil
	}
	r, err := en.Reader()
	if err != nil {
		return nil, err
	}
	start, end, ok := parseRange(req.Header.Get("Range"), en.Size)
	if !ok {
		resp := status(req, http.StatusRequestedRangeNotSatisfiable)
		resp.Header.Set("Content-Range", fmt.Sprintf("bytes */%d", en.Size))
		return resp, nil
	}
	resp := status(req, http.StatusPartialContent)
	if req.Header.Get("Range") == "" {
		resp.StatusCode, resp.Status = http.StatusOK, "200 OK"
	}
	resp.ContentLength = end - start + 1
	resp.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, en.Size))
	resp.Header.Set("Content-Length", strconv.FormatInt(resp.ContentLength, 10))
	resp.Body = t.E.rangeBody(req.Context(), r, start, end)
	return resp, nil
}

func status(req *http.Request, code int) *http.Response {
	return &http.Response{StatusCode: code, Status: fmt.Sprintf("%d %s", code, http.StatusText(code)),
		Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1, Header: http.Header{}, Body: http.NoBody, Request: req}
}

func parseRange(h string, size int64) (int64, int64, bool) {
	if h == "" {
		return 0, size - 1, size > 0
	}
	spec, ok := strings.CutPrefix(h, "bytes=")
	if !ok || strings.Contains(spec, ",") {
		return 0, 0, false
	}
	a, b, _ := strings.Cut(spec, "-")
	var start, end int64
	var err error
	if a == "" {
		n, err := strconv.ParseInt(b, 10, 64)
		if err != nil || n <= 0 {
			return 0, 0, false
		}
		start, end = max(0, size-n), size-1
	} else {
		if start, err = strconv.ParseInt(a, 10, 64); err != nil {
			return 0, 0, false
		}
		end = size - 1
		if b != "" {
			if end, err = strconv.ParseInt(b, 10, 64); err != nil {
				return 0, 0, false
			}
			end = min(end, size-1)
		}
	}
	if start < 0 || start >= size || end < start {
		return 0, 0, false
	}
	return start, end, true
}

// rangeBody : la plage est lue par morceaux de 1 Mio, Window morceaux en parallèle, rendus
// dans l'ordre.
func (e *Engine) rangeBody(ctx context.Context, r io.ReaderAt, start, end int64) io.ReadCloser {
	const chunk = 1 << 20
	ctx, cancel := context.WithCancel(ctx)
	pr, pw := io.Pipe()
	type piece struct {
		buf  []byte
		n    int
		err  error
		done chan struct{}
	}
	queue := make(chan *piece, e.cfg.Window)
	go func() {
		defer close(queue)
		for off := start; off <= end; off += chunk {
			p := &piece{buf: make([]byte, min(chunk, end-off+1)), done: make(chan struct{})}
			select {
			case queue <- p:
			case <-ctx.Done():
				return
			}
			go func(off int64) {
				p.n, p.err = r.ReadAt(p.buf, off)
				if p.err == io.EOF && p.n == len(p.buf) {
					p.err = nil
				}
				close(p.done)
			}(off)
		}
	}()
	go func() {
		defer cancel()
		for p := range queue {
			select {
			case <-p.done:
			case <-ctx.Done():
				pw.CloseWithError(ctx.Err())
				return
			}
			if p.n > 0 {
				if _, err := pw.Write(p.buf[:p.n]); err != nil {
					return
				}
			}
			if p.err != nil {
				pw.CloseWithError(p.err)
				return
			}
		}
		pw.Close()
	}()
	return &body{pr: pr, cancel: cancel}
}

type body struct {
	pr     *io.PipeReader
	cancel context.CancelFunc
}

func (b *body) Read(p []byte) (int, error) { return b.pr.Read(p) }
func (b *body) Close() error {
	b.cancel()
	return b.pr.Close()
}
