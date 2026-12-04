package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeDebrid sert data avec les plages HTTP ; stallAt (>0) : la réponse se tait à cet octet.
type fakeDebrid struct {
	data     []byte
	requests atomic.Int64
	stallAt  atomic.Int64
	cutAt    atomic.Int64 // >0 : la connexion est coupée à cet octet (une fois)
	mu       sync.Mutex
	ranges   []string
}

func (d *fakeDebrid) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.requests.Add(1)
	rg := strings.TrimPrefix(r.Header.Get("Range"), "bytes=")
	d.mu.Lock()
	d.ranges = append(d.ranges, rg)
	d.mu.Unlock()
	parts := strings.SplitN(rg, "-", 2)
	start, _ := strconv.ParseInt(parts[0], 10, 64)
	end := int64(len(d.data)) - 1
	if len(parts) == 2 && parts[1] != "" {
		end, _ = strconv.ParseInt(parts[1], 10, 64)
	}
	size := int64(len(d.data))
	if start >= size {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", size))
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		return
	}
	end = min(end, size-1)
	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, size))
	w.Header().Set("Content-Length", strconv.FormatInt(end-start+1, 10))
	w.WriteHeader(http.StatusPartialContent)
	fl := w.(http.Flusher)
	for pos := start; pos <= end; {
		chunk := min(end+1, pos+64<<10)
		if s := d.stallAt.Load(); s > 0 && pos <= s && s < chunk {
			w.Write(d.data[pos:s])
			fl.Flush()
			d.stallAt.Store(0)
			<-r.Context().Done() // muet jusqu'à fermeture par le client
			return
		}
		if c := d.cutAt.Load(); c > 0 && pos <= c && c < chunk {
			w.Write(d.data[pos:c])
			fl.Flush()
			d.cutAt.Store(0)
			panic(http.ErrAbortHandler)
		}
		if _, err := w.Write(d.data[pos:chunk]); err != nil {
			return
		}
		pos = chunk
	}
}

type testFile struct {
	sf   *streamFiles
	f    *remoteFile
	size atomic.Int64
	srv  *httptest.Server
	d    *fakeDebrid
}

func newTestFile(t *testing.T, n int, announced int64, tune streamTuning) *testFile {
	t.Helper()
	data := make([]byte, n)
	rand.New(rand.NewSource(1)).Read(data)
	d := &fakeDebrid{data: data}
	srv := httptest.NewServer(d)
	t.Cleanup(srv.Close)
	tf := &testFile{d: d, srv: srv}
	tf.size.Store(announced)
	tf.sf = &streamFiles{tune: tune, cache: newBlockCache(tune.cacheBytes), data: srv.Client(), files: map[string]*remoteFile{}}
	tf.f = tf.sf.get("v", "h", tf.size.Load, tf.size.Store,
		func(context.Context, bool) (string, error) { return srv.URL + "/f", nil }, true)
	t.Cleanup(tf.f.close)
	return tf
}

var testTune = streamTuning{cacheBytes: 64 << 20, ahead: 8, conns: 4}

func (tf *testFile) read(t *testing.T, off int64, n int, seq bool) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	p := make([]byte, n)
	got, err := tf.f.readAt(ctx, p, off, seq, tf)
	if err != nil && err != io.EOF {
		t.Fatalf("readAt(%d, %d) : %v", off, n, err)
	}
	return p[:got]
}

func TestStreamRandomReadsMatch(t *testing.T) {
	const size = 23*blockSize + 12345
	tf := newTestFile(t, size, size, testTune)
	r := rand.New(rand.NewSource(2))
	for i := 0; i < 200; i++ {
		off := r.Int63n(size)
		n := 1 + r.Intn(3*blockSize)
		got := tf.read(t, off, n, r.Intn(2) == 0)
		want := tf.d.data[off:min(off+int64(n), size)]
		if !bytes.Equal(got, want) {
			t.Fatalf("lecture %d (+%d) : %d octets différents des données", off, n, len(got))
		}
	}
}

func TestStreamSharedBlocksAvoidRefetch(t *testing.T) {
	const size = 6 * blockSize
	tf := newTestFile(t, size, size, testTune)
	tf.read(t, 0, 4096, false)
	before := tf.d.requests.Load()
	// Une deuxième ouverture du même fichier (ffmpeg après ffprobe) relit l'en-tête : en mémoire.
	f2 := tf.sf.get("v", "h", tf.size.Load, tf.size.Store, nil, true)
	if f2 != tf.f {
		t.Fatal("les ouvertures du même fichier doivent partager leurs blocs")
	}
	tf.read(t, 100, 8192, false)
	if got := tf.d.requests.Load(); got != before {
		t.Fatalf("relecture de l'en-tête : %d requêtes de plus", got-before)
	}
}

func TestStreamPrefetchHeadAndTail(t *testing.T) {
	const size = 40 * blockSize
	tf := newTestFile(t, size, size, testTune)
	if err := tf.f.prefetch(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	// La fin (index du conteneur) arrive en tâche de fond : on attend sa lecture.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		tf.f.mu.Lock()
		b := tf.f.blocks[39]
		tf.f.mu.Unlock()
		if b != nil {
			<-b.done
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	before := tf.d.requests.Load()
	if !bytes.Equal(tf.read(t, size-5000, 5000, false), tf.d.data[size-5000:]) {
		t.Fatal("fin du fichier fausse")
	}
	if !bytes.Equal(tf.read(t, 0, 5000, false), tf.d.data[:5000]) {
		t.Fatal("en-tête faux")
	}
	if got := tf.d.requests.Load(); got != before {
		t.Fatalf("en-tête et fin préchargés : %d requêtes de plus", got-before)
	}
}

func TestStreamReadAheadServesSequentialReads(t *testing.T) {
	const size = 30 * blockSize
	tf := newTestFile(t, size, size, testTune)
	var all []byte
	for off := int64(0); off < size; off += 128 << 10 {
		all = append(all, tf.read(t, off, 128<<10, off > 0)...)
	}
	if !bytes.Equal(all, tf.d.data) {
		t.Fatal("lecture suivie fausse")
	}
	// 30 Mio en requêtes de runBlocks : guère plus de 30/8 requêtes (pas une par lecture).
	if got := tf.d.requests.Load(); got > 8 {
		t.Fatalf("%d requêtes pour une lecture suivie de 30 Mio", got)
	}
}

func TestStreamOverestimatedSizeEndsAtRealSize(t *testing.T) {
	const real = 5*blockSize + 777
	tf := newTestFile(t, real, 9*blockSize, testTune)
	// Silo lit à une position de la taille estimée, au-delà de la vraie fin : fin de fichier.
	if got := tf.read(t, 8*blockSize, 4096, false); len(got) != 0 {
		t.Fatalf("lecture au-delà de la vraie fin : %d octets", len(got))
	}
	if tf.size.Load() != real {
		t.Fatalf("taille %d, attendu la taille réelle %d", tf.size.Load(), real)
	}
	if !bytes.Equal(tf.read(t, real-1000, 4096, false), tf.d.data[real-1000:]) {
		t.Fatal("fin réelle fausse")
	}
}

func TestStreamUnderestimatedSizeLearnedFromContentRange(t *testing.T) {
	const real = 7 * blockSize
	tf := newTestFile(t, real, 3*blockSize, testTune)
	tf.read(t, 0, 4096, false)
	if tf.size.Load() != real {
		t.Fatalf("taille %d, attendu %d (Content-Range)", tf.size.Load(), real)
	}
}

func TestStreamStalledResponseIsRetried(t *testing.T) {
	old := stallTimeout
	stallTimeout = 300 * time.Millisecond
	defer func() { stallTimeout = old }()
	const size = 4 * blockSize
	tf := newTestFile(t, size, size, testTune)
	tf.d.stallAt.Store(blockSize + 10)
	t0 := time.Now()
	if !bytes.Equal(tf.read(t, 0, size, false), tf.d.data) {
		t.Fatal("lecture fausse après reprise")
	}
	if d := time.Since(t0); d > 5*time.Second {
		t.Fatalf("reprise trop lente : %s", d)
	}
}

func TestStreamCutConnectionIsRetried(t *testing.T) {
	const size = 4 * blockSize
	tf := newTestFile(t, size, size, testTune)
	tf.d.cutAt.Store(2*blockSize + 99)
	if !bytes.Equal(tf.read(t, 0, size, false), tf.d.data) {
		t.Fatal("lecture fausse après coupure")
	}
}

func TestStreamCacheEvictsUnpinnedBlocks(t *testing.T) {
	const size = 60 * blockSize
	tune := streamTuning{cacheBytes: 8 << 20, ahead: 4, conns: 2}
	tf := newTestFile(t, size, size, tune)
	for off := int64(0); off < size; off += blockSize {
		tf.read(t, off, blockSize, off > 0)
	}
	if b := tf.sf.cache.bytes; b > 8<<20 {
		t.Fatalf("cache %d octets, plafond 8 Mio", b)
	}
}

func TestStreamIdleFilesDropped(t *testing.T) {
	const size = 2 * blockSize
	tf := newTestFile(t, size, size, testTune)
	tf.read(t, 0, 10, false)
	tf.sf.release(tf.f)
	tf.sf.dropIdle(time.Now().Add(fileIdleTTL + time.Minute))
	if len(tf.sf.files) != 0 {
		t.Fatal("un fichier sans ouverture depuis fileIdleTTL doit être libéré")
	}
}

func TestStreamTwoReadersKeepEachOthersReadAhead(t *testing.T) {
	const size = 64 * blockSize
	tf := newTestFile(t, size, size, testTune)
	ctx := context.Background()
	a, b := new(int), new(int)
	p := make([]byte, 64<<10)
	tf.f.readAt(ctx, p, 0, false, a)
	tf.f.readAt(ctx, p, 64<<10, true, a) // a lit d'avance
	tf.f.mu.Lock()
	aRuns := tf.f.speculativeRunsLocked(a)
	tf.f.mu.Unlock()
	if aRuns == 0 {
		t.Skip("lecture d'avance déjà terminée")
	}
	before := tf.d.requests.Load()
	tf.f.readAt(ctx, p, 40*blockSize, false, b) // b saute ailleurs
	got := make([]byte, 2*blockSize)
	n, _ := tf.f.readAt(ctx, got, 2*blockSize, true, a)
	if !bytes.Equal(got[:n], tf.d.data[2*blockSize:2*blockSize+int64(n)]) {
		t.Fatal("lecture de a fausse après le saut de b")
	}
	// Le saut de b coûte sa propre requête ; la lecture de a reste servie par son avance.
	if extra := tf.d.requests.Load() - before; extra > 2 {
		t.Fatalf("%d requêtes après le saut de b : l'avance de a a été annulée", extra)
	}
}

func TestContentRangeTotal(t *testing.T) {
	for in, want := range map[string]int64{"bytes 0-0/1234": 1234, "bytes */99": 99, "": 0, "bytes 0-1/x": 0} {
		if got := contentRangeTotal(in); got != want {
			t.Errorf("%q : %d, attendu %d", in, got, want)
		}
	}
}

func TestRedactErrDropsURL(t *testing.T) {
	_, err := http.Get("http://127.0.0.1:1/playback/SECRETCONFIG/eyJtYWduZXQ")
	if err == nil {
		t.Skip("port 1 ouvert ?")
	}
	if s := redactErr(err).Error(); strings.Contains(s, "SECRET") || !strings.Contains(s, "127.0.0.1:1") {
		t.Fatalf("erreur non expurgée : %s", s)
	}
}

func TestRefusalSummarizedHourly(t *testing.T) {
	r := &refusalLog{}
	t0 := time.Unix(1_000_000, 0)
	if first, sum := r.note("a", "ffprobe", t0); !first || sum != "" {
		t.Fatal("la première ouverture refusée doit être écrite")
	}
	for i, id := range []string{"a", "b", "b", "c"} {
		if first, sum := r.note(id, "ffprobe", t0.Add(time.Duration(i+1)*time.Minute)); first || sum != "" {
			t.Fatal("les suivantes sont tues pendant l'heure")
		}
	}
	r.note("c", "silo", t0.Add(10*time.Minute))
	first, sum := r.note("d", "ffprobe", t0.Add(61*time.Minute))
	want := "refus open : 6 ouvertures non armées sur 3 fichiers en 1h1m0s (ffprobe 5, silo 1)"
	if !first || sum != want {
		t.Fatalf("résumé %q, première %v", sum, first)
	}
}
