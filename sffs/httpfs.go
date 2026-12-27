package main

// Service HTTP local (SFFS_HTTP=127.0.0.1:port) : l'arborescence, les attributs et les octets que
// donnerait le montage FUSE, sans volume. Prévu pour macOS, où macFUSE peut figer le Mac
// (SFFS_NO_MOUNT=1 : pas de montage du tout). Silo le lit à la place du dossier SFFS_MOUNT, qui
// ne sert plus que de préfixe de chemin.
//
//	GET /v1/dir?p=films/X      entrées du dossier, avec taille, date et caractéristiques (probe)
//	GET /v1/stat?p=…           une entrée
//	GET /v1/attr?p=…&a=arm     attribut user.sf.<a> (arm, armed, cached, served, probe, id)
//	GET /m/<jeton>/<b64>.ext   octets (Range) ; adresse donnée à FFmpeg, valable pour ce seul fichier
//
// Mêmes garde-fous que le montage : un fichier vidéo ne s'ouvre qu'armé. Lister, décrire ou
// scanner ne contacte jamais le débrideur. Clé : fichier http-key (0600), lu par Silo.

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"os"
	"path"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
)

type httpCallerKey struct{}

type httpEntry struct {
	Name  string          `json:"n"`
	Dir   bool            `json:"d,omitempty"`
	Size  int64           `json:"s,omitempty"`
	Mtime int64           `json:"m,omitempty"`
	Probe json.RawMessage `json:"p,omitempty"`
	// Unknown : taille connue seulement en demandant l'entrée seule (pochette pas encore téléchargée).
	Unknown bool `json:"u,omitempty"`
}

type httpFS struct {
	st   *state
	root *fs.Inode
	key  string

	mu       sync.Mutex
	prepared map[string]time.Time // fichiers dont le lien a été vérifié à la première lecture
}

// httpKey lit ou crée la clé partagée avec Silo.
func httpKey(file string) (string, error) {
	if b, err := os.ReadFile(file); err == nil && len(strings.TrimSpace(string(b))) >= 32 {
		return strings.TrimSpace(string(b)), nil
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	key := hex.EncodeToString(raw)
	return key, os.WriteFile(file, []byte(key+"\n"), 0o600)
}

func startHTTPFS(addr, keyFile string, st *state, root *fs.Inode) error {
	host, _, err := net.SplitHostPort(addr)
	if ip := net.ParseIP(host); err != nil || ip == nil || !ip.IsLoopback() {
		return errors.New("SFFS_HTTP doit être une adresse locale (127.0.0.1:port)")
	}
	key, err := httpKey(keyFile)
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	h := &httpFS{st: st, root: root, key: key, prepared: map[string]time.Time{}}
	srv := &http.Server{Handler: h.handler(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
	go func() { log.Fatalf("service HTTP local arrêté : %v", srv.Serve(ln)) }()
	log.Printf("service HTTP local sur http://%s (sans volume)", ln.Addr())
	return nil
}

func (h *httpFS) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/dir", h.auth(h.dir))
	mux.HandleFunc("GET /v1/stat", h.auth(h.stat))
	mux.HandleFunc("GET /v1/attr", h.auth(h.attr))
	mux.HandleFunc("GET /m/{token}/{name}", h.media)
	return mux
}

func (h *httpFS) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Sffs-Key")), []byte(h.key)) != 1 {
			http.Error(w, "clé refusée", http.StatusForbidden)
			return
		}
		next(w, r)
	}
}

// find suit un chemin relatif (« films/Titre/fichier.mkv ») dans l'arborescence.
func (h *httpFS) find(rel string) *fs.Inode {
	in := h.root
	for _, part := range strings.Split(strings.Trim(rel, "/"), "/") {
		if part == "" {
			continue
		}
		if in = in.GetChild(part); in == nil {
			return nil
		}
	}
	return in
}

// describe décrit un nœud sans aucun accès réseau, sauf full pour une pochette (son CDN public).
func (h *httpFS) describe(ctx context.Context, name string, in *fs.Inode, full bool) (httpEntry, bool) {
	e := httpEntry{Name: name}
	if in.IsDir() {
		e.Dir = true
		return e, true
	}
	if c, ok := in.Operations().(*coverFile); ok && !full {
		st, err := os.Stat(c.path())
		if err != nil {
			e.Unknown = true
			return e, true
		}
		e.Size, e.Mtime = st.Size(), st.ModTime().Unix()
		return e, true
	}
	ga, ok := in.Operations().(fs.NodeGetattrer)
	if !ok {
		return e, false
	}
	var out fuse.AttrOut
	if ga.Getattr(ctx, nil, &out) != 0 {
		return e, false
	}
	e.Size, e.Mtime = int64(out.Size), int64(out.Mtime)
	switch f := in.Operations().(type) {
	case *fileNode:
		e.Probe = f.v.probeJSON
	case *musicFile:
		e.Probe = f.probe
	}
	return e, true
}

func (h *httpFS) dir(w http.ResponseWriter, r *http.Request) {
	in := h.find(r.URL.Query().Get("p"))
	if in == nil {
		http.NotFound(w, r)
		return
	}
	if !in.IsDir() {
		http.Error(w, "pas un dossier", http.StatusConflict)
		return
	}
	children := in.Children()
	out := make([]httpEntry, 0, len(children))
	for name, ch := range children {
		if e, ok := h.describe(r.Context(), name, ch, false); ok {
			out = append(out, e)
		}
	}
	writeJSON(w, out)
}

func (h *httpFS) stat(w http.ResponseWriter, r *http.Request) {
	rel := r.URL.Query().Get("p")
	in := h.find(rel)
	if in == nil {
		http.NotFound(w, r)
		return
	}
	e, ok := h.describe(r.Context(), path.Base("/"+rel), in, true)
	if !ok {
		http.Error(w, "illisible", http.StatusInternalServerError)
		return
	}
	writeJSON(w, e)
}

func (h *httpFS) attr(w http.ResponseWriter, r *http.Request) {
	rel, name := r.URL.Query().Get("p"), r.URL.Query().Get("a")
	in := h.find(rel)
	if in == nil {
		http.NotFound(w, r)
		return
	}
	node, ok := in.Operations().(fs.NodeGetxattrer)
	if !ok {
		http.Error(w, "sans attribut", http.StatusNoContent)
		return
	}
	// cached et served peuvent chercher une remplaçante (réseau) : jamais sans lecture autorisée.
	if f, video := in.Operations().(*fileNode); video && (name == "cached" || name == "served") && !h.st.isArmed(f.v.id) {
		http.Error(w, "non armé", http.StatusForbidden)
		return
	}
	ctx := context.WithValue(r.Context(), httpCallerKey{}, "silo")
	buf := make([]byte, 64<<10)
	n, errno := node.Getxattr(ctx, "user.sf."+name, buf)
	if errno != 0 {
		http.Error(w, "sans valeur", http.StatusNoContent)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	_, _ = w.Write(buf[:n])
}

func mediaToken(key, rel string) string {
	m := hmac.New(sha256.New, []byte(key))
	m.Write([]byte(rel))
	return hex.EncodeToString(m.Sum(nil))[:32]
}

// prepare vérifie le lien à la toute première lecture d'un fichier : c'est là, et pas à
// l'armement, qu'un lien est demandé au débrideur. L'en-tête et la fin lus à cette occasion
// restent en mémoire pour la lecture ; un fichier des Alkodiques mort reçoit sa remplaçante.
func (h *httpFS) prepare(f *fileNode) {
	key := f.v.id + "/" + f.st.res.servedHash(f.v)
	h.mu.Lock()
	t, ok := h.prepared[key]
	if ok && time.Since(t) < f.st.cfg.armTTL {
		h.mu.Unlock()
		return
	}
	for k, at := range h.prepared {
		if time.Since(at) >= f.st.cfg.armTTL {
			delete(h.prepared, k)
		}
	}
	h.prepared[key] = time.Now()
	h.mu.Unlock()
	f.learnSize(context.Background(), true)
}

func (h *httpFS) media(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if i := strings.IndexByte(name, '.'); i >= 0 {
		name = name[:i]
	}
	raw, err := base64.RawURLEncoding.DecodeString(name)
	rel := string(raw)
	if err != nil || subtle.ConstantTimeCompare([]byte(mediaToken(h.key, rel)), []byte(r.PathValue("token"))) != 1 {
		http.Error(w, "adresse refusée", http.StatusForbidden)
		return
	}
	in := h.find(rel)
	if in == nil || in.IsDir() {
		http.NotFound(w, r)
		return
	}
	if f, ok := in.Operations().(*fileNode); ok && r.Method == http.MethodGet && h.st.isArmed(f.v.id) {
		h.prepare(f)
	}
	e, ok := h.describe(r.Context(), path.Base(rel), in, true)
	if !ok {
		http.Error(w, "illisible", http.StatusInternalServerError)
		return
	}
	if path.Ext(rel) == ".flac" { // absent de la table de macOS
		w.Header().Set("Content-Type", "audio/flac")
	} else if ct := mime.TypeByExtension(path.Ext(rel)); ct != "" {
		w.Header().Set("Content-Type", ct)
	} else {
		w.Header().Set("Content-Type", "application/octet-stream")
	}
	caller := "silo"
	if ua := r.UserAgent(); strings.HasPrefix(ua, "Lavf/") {
		caller = "ffmpeg"
	}
	ctx := context.WithValue(r.Context(), httpCallerKey{}, caller)
	rd := &httpReader{ctx: ctx, in: in, size: e.Size}
	defer rd.close()
	if r.Method == http.MethodGet { // refus (non armé) rendu avant tout octet
		if errno := rd.open(); errno != 0 {
			code := http.StatusBadGateway
			if errno == syscall.EACCES {
				code = http.StatusForbidden
			}
			http.Error(w, "ouverture refusée", code)
			return
		}
	}
	http.ServeContent(w, r, "", time.Unix(e.Mtime, 0), rd)
}

// httpReader lit un nœud par les mêmes Open/Read/Release que FUSE.
type httpReader struct {
	ctx  context.Context
	in   *fs.Inode
	size int64
	off  int64
	fh   fs.FileHandle
}

func (r *httpReader) open() syscall.Errno {
	op, ok := r.in.Operations().(fs.NodeOpener)
	if !ok {
		return syscall.EACCES
	}
	fh, _, errno := op.Open(r.ctx, syscall.O_RDONLY)
	r.fh = fh
	return errno
}

func (r *httpReader) Seek(off int64, whence int) (int64, error) {
	switch whence {
	case io.SeekCurrent:
		off += r.off
	case io.SeekEnd:
		off += r.size
	}
	if off < 0 {
		return 0, errors.New("position négative")
	}
	r.off = off
	return off, nil
}

func (r *httpReader) Read(p []byte) (int, error) {
	if r.off >= r.size {
		return 0, io.EOF
	}
	if r.fh == nil {
		return 0, errors.New("fichier non ouvert")
	}
	if left := r.size - r.off; int64(len(p)) > left {
		p = p[:left]
	}
	res, errno := r.fh.(fs.FileReader).Read(r.ctx, p, r.off)
	if errno != 0 {
		return 0, errno
	}
	b, st := res.Bytes(p)
	res.Done()
	if !st.Ok() {
		return 0, syscall.EIO
	}
	if len(b) == 0 {
		return 0, io.ErrUnexpectedEOF
	}
	n := copy(p, b)
	r.off += int64(n)
	return n, nil
}

func (r *httpReader) close() {
	if rel, ok := r.fh.(fs.FileReleaser); ok && r.fh != nil {
		rel.Release(context.Background())
	}
}
