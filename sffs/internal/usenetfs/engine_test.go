package usenetfs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"sffs/internal/nntptest"
)

// movie : contenu pseudo-aléatoire (incompressible) avec un en-tête Matroska.
func movie(n int, seed int64) []byte {
	b := make([]byte, n)
	rand.New(rand.NewSource(seed)).Read(b)
	copy(b, []byte{0x1a, 0x45, 0xdf, 0xa3})
	return b
}

func setup(t *testing.T, opts nntptest.Options) (*nntptest.Server, *Engine) {
	t.Helper()
	srv := nntptest.Start(t, opts)
	p := Provider{Name: "test", Host: srv.Host(), Port: srv.Port(), Conns: 8, User: opts.Username, Pass: opts.Password}
	e := New(Config{Providers: []Provider{p}, CacheMB: 64, ExtractDir: t.TempDir(), HealthSamples: 8})
	t.Cleanup(e.client.Close)
	return srv, e
}

func post(t *testing.T, srv *nntptest.Server, files map[string][]byte, meta map[string]string) []byte {
	t.Helper()
	p, err := srv.Post(files, 64<<10, nntptest.PostOptions{Meta: meta})
	if err != nil {
		t.Fatal(err)
	}
	return p.NZB
}

// readAll lit le fichier par le transport HTTP, en plages de tailles variées.
func checkEntry(t *testing.T, e *Engine, key, name string, want []byte) {
	t.Helper()
	tr := &http.Transport{}
	tr.RegisterProtocol(Scheme, &Transport{E: e})
	c := &http.Client{Transport: tr}
	get := func(rng string) []byte {
		req, _ := http.NewRequest(http.MethodGet, URL(key, name), nil)
		if rng != "" {
			req.Header.Set("Range", rng)
		}
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode/100 != 2 {
			t.Fatalf("%s %s : statut %d", name, rng, resp.StatusCode)
		}
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("%s %s : %v", name, rng, err)
		}
		return b
	}
	if got := get(""); !bytes.Equal(got, want) {
		t.Fatalf("%s : contenu entier différent (%d octets lus, %d attendus)", name, len(got), len(want))
	}
	n := int64(len(want))
	for _, r := range [][2]int64{{0, 0}, {1, 100}, {65530, 65545}, {n / 3, n/3 + 300000}, {n - 10, n - 1}} {
		a, b := r[0], min(r[1], n-1)
		if got := get(fmt.Sprintf("bytes=%d-%d", a, b)); !bytes.Equal(got, want[a:b+1]) {
			t.Fatalf("%s : plage %d-%d différente", name, a, b)
		}
	}
}

func names(rel *Release) []string {
	var out []string
	for _, e := range rel.Entries {
		out = append(out, e.Name+":"+e.How)
	}
	sort.Strings(out)
	return out
}

func TestDirectFile(t *testing.T) {
	srv, e := setup(t, nntptest.Options{Username: "u", Password: "p"})
	m := movie(3<<20+12345, 1)
	data := post(t, srv, map[string][]byte{"Film.2024.1080p.mkv": m, "Film.2024.1080p.nfo": []byte("nfo"),
		"sample.mkv": movie(100<<10, 2)}, nil)
	rel, err := e.Analyze(context.Background(), "k1", data, Hint{Name: "Film.2024.1080p"})
	if err != nil {
		t.Fatal(err)
	}
	if got := names(rel); len(got) != 1 || got[0] != "Film.2024.1080p.mkv:direct" {
		t.Fatalf("fichiers : %v", got)
	}
	checkEntry(t, e, "k1", "Film.2024.1080p.mkv", m)
}

func TestSeveralEpisodes(t *testing.T) {
	srv, e := setup(t, nntptest.Options{})
	files := map[string][]byte{}
	for i := 1; i <= 3; i++ {
		files[fmt.Sprintf("Show.S01E%02d.mkv", i)] = movie(21<<20+i, int64(i))
	}
	rel, err := e.Analyze(context.Background(), "k2", post(t, srv, files, nil), Hint{})
	if err != nil {
		t.Fatal(err)
	}
	if len(rel.Entries) != 3 {
		t.Fatalf("fichiers : %v", names(rel))
	}
	checkEntry(t, e, "k2", "Show.S01E02.mkv", files["Show.S01E02.mkv"])
}

func TestMissingArticles(t *testing.T) {
	srv, e := setup(t, nntptest.Options{})
	p, err := srv.Post(map[string][]byte{"Film.mkv": movie(2<<20, 3)}, 64<<10, nntptest.PostOptions{})
	if err != nil {
		t.Fatal(err)
	}
	segs := p.Files[0].Segments
	srv.SetMissing(true, segs[len(segs)-1].MessageID)
	_, err = e.Analyze(context.Background(), "k3", p.NZB, Hint{})
	var perm *PermanentError
	if !errors.As(err, &perm) {
		t.Fatalf("release incomplète acceptée : %v", err)
	}
}

func TestLostArticleDuringPlayback(t *testing.T) {
	srv, e := setup(t, nntptest.Options{})
	m := movie(2<<20, 4)
	p, err := srv.Post(map[string][]byte{"Film.mkv": m}, 64<<10, nntptest.PostOptions{})
	if err != nil {
		t.Fatal(err)
	}
	e.cfg.HealthSamples = -1
	if _, err := e.Analyze(context.Background(), "k4", p.NZB, Hint{}); err != nil {
		t.Fatal(err)
	}
	seg := p.Files[0].Segments[5]
	srv.SetMissing(true, seg.MessageID)
	want := append([]byte(nil), m...)
	for i := seg.Begin - 1; i < seg.End; i++ {
		want[i] = 0
	}
	checkEntry(t, e, "k4", "Film.mkv", want)
}

// --- releases fabriquées avec les vrais outils (rar, 7z, par2), ignorées s'ils manquent.

func tool(t *testing.T, name string) {
	if _, err := exec.LookPath(name); err != nil {
		t.Skipf("%s absent", name)
	}
}

func run(t *testing.T, dir, name string, args ...string) {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s %v : %v\n%s", name, args, err, out)
	}
}

// build crée movie.mkv dans un dossier, lance la commande, et rend les fichiers produits
// (movie.mkv exclu).
func build(t *testing.T, m []byte, name string, args ...string) map[string][]byte {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "Movie.2024.1080p.mkv"), m, 0o600); err != nil {
		t.Fatal(err)
	}
	run(t, dir, name, args...)
	out := map[string][]byte{}
	ents, _ := os.ReadDir(dir)
	for _, en := range ents {
		if en.Name() == "Movie.2024.1080p.mkv" {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, en.Name()))
		if err != nil {
			t.Fatal(err)
		}
		out[en.Name()] = b
	}
	return out
}

func TestRARVolumesStored(t *testing.T) {
	tool(t, "rar")
	srv, e := setup(t, nntptest.Options{})
	m := movie(5<<20+777, 5)
	files := build(t, m, "rar", "a", "-m0", "-v1m", "-idq", "rel.rar", "Movie.2024.1080p.mkv")
	if len(files) < 5 {
		t.Fatalf("volumes : %d", len(files))
	}
	rel, err := e.Analyze(context.Background(), "r1", post(t, srv, files, nil), Hint{})
	if err != nil {
		t.Fatal(err)
	}
	if got := names(rel); len(got) != 1 || got[0] != "Movie.2024.1080p.mkv:rar" {
		t.Fatalf("fichiers : %v", got)
	}
	checkEntry(t, e, "r1", "Movie.2024.1080p.mkv", m)
}

func TestRAREncryptedHeadersPasswordInMeta(t *testing.T) {
	tool(t, "rar")
	srv, e := setup(t, nntptest.Options{})
	m := movie(3<<20+5, 6)
	files := build(t, m, "rar", "a", "-m0", "-v1m", "-hpS3cret", "-idq", "rel.rar", "Movie.2024.1080p.mkv")
	data := post(t, srv, files, map[string]string{"password": "S3cret"})
	rel, err := e.Analyze(context.Background(), "r2", data, Hint{})
	if err != nil {
		t.Fatal(err)
	}
	if !rel.Password || len(rel.Entries) != 1 {
		t.Fatalf("fichiers : %v", names(rel))
	}
	checkEntry(t, e, "r2", "Movie.2024.1080p.mkv", m)
}

func TestRAREncryptedDataPasswordInName(t *testing.T) {
	tool(t, "rar")
	srv, e := setup(t, nntptest.Options{})
	m := movie(2<<20+9, 7)
	files := build(t, m, "rar", "a", "-m0", "-ma5", "-pmotdepasse", "-idq", "rel.rar", "Movie.2024.1080p.mkv")
	data := post(t, srv, files, nil)
	// Sans mot de passe : refus définitif.
	if _, err := e.Analyze(context.Background(), "r3a", data, Hint{Name: "Movie.2024"}); err == nil {
		t.Fatal("archive chiffrée acceptée sans mot de passe")
	}
	rel, err := e.Analyze(context.Background(), "r3", data, Hint{Name: "Movie.2024 {{motdepasse}}"})
	if err != nil {
		t.Fatal(err)
	}
	checkEntry(t, e, "r3", rel.Entries[0].Name, m)
}

func TestRARCompressedIsExtracted(t *testing.T) {
	tool(t, "rar")
	srv, e := setup(t, nntptest.Options{})
	// Compressible : moitié aléatoire, moitié répétée.
	m := movie(3<<20, 8)
	for i := len(m) / 2; i < len(m); i++ {
		m[i] = byte(i % 7)
	}
	files := build(t, m, "rar", "a", "-m3", "-v1m", "-idq", "rel.rar", "Movie.2024.1080p.mkv")
	rel, err := e.Analyze(context.Background(), "r4", post(t, srv, files, nil), Hint{})
	if err != nil {
		t.Fatal(err)
	}
	if got := names(rel); len(got) != 1 || got[0] != "Movie.2024.1080p.mkv:extract" {
		t.Fatalf("fichiers : %v", got)
	}
	checkEntry(t, e, "r4", "Movie.2024.1080p.mkv", m)
}

func Test7zEncrypted(t *testing.T) {
	tool(t, "7z")
	srv, e := setup(t, nntptest.Options{})
	m := movie(2<<20+3, 9)
	files := build(t, m, "7z", "a", "-mx0", "-mhe=on", "-pSecret", "-v700k", "rel.7z", "Movie.2024.1080p.mkv")
	rel, err := e.Analyze(context.Background(), "z1", post(t, srv, files, nil), Hint{Passwords: []string{"Secret"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := names(rel); len(got) != 1 || got[0] != "Movie.2024.1080p.mkv:7z" {
		t.Fatalf("fichiers : %v", got)
	}
	checkEntry(t, e, "z1", "Movie.2024.1080p.mkv", m)
}

func TestObfuscatedWithPar2(t *testing.T) {
	tool(t, "rar")
	tool(t, "par2")
	srv, e := setup(t, nntptest.Options{})
	m := movie(4<<20+1, 10)
	files := build(t, m, "rar", "a", "-m0", "-v1m", "-idq", "rel.rar", "Movie.2024.1080p.mkv")
	dir := t.TempDir()
	var vols []string
	for n, b := range files {
		os.WriteFile(filepath.Join(dir, n), b, 0o600)
		vols = append(vols, n)
	}
	sort.Strings(vols)
	run(t, dir, "par2", append([]string{"create", "-q", "-r5", "rel.par2"}, vols...)...)
	// Noms brouillés : volumes et par2 sous des noms aléatoires, dans le désordre.
	post := map[string][]byte{}
	rnd := rand.New(rand.NewSource(11))
	ents, _ := os.ReadDir(dir)
	for _, en := range ents {
		b, _ := os.ReadFile(filepath.Join(dir, en.Name()))
		name := fmt.Sprintf("%032x", rnd.Uint64())
		if strings.HasSuffix(en.Name(), ".par2") {
			name += ".par2"
			if strings.Contains(en.Name(), ".vol") {
				name = fmt.Sprintf("%032x.vol%d+%d.par2", rnd.Uint64(), 0, 1)
			}
		}
		post[name] = b
	}
	p, err := srv.Post(post, 64<<10, nntptest.PostOptions{})
	if err != nil {
		t.Fatal(err)
	}
	rel, err := e.Analyze(context.Background(), "o1", p.NZB, Hint{Name: "Movie.2024.1080p"})
	if err != nil {
		t.Fatal(err)
	}
	if got := names(rel); len(got) != 1 || got[0] != "Movie.2024.1080p.mkv:rar" {
		t.Fatalf("fichiers : %v", got)
	}
	checkEntry(t, e, "o1", "Movie.2024.1080p.mkv", m)
}

func TestObfuscatedRARWithoutPar2(t *testing.T) {
	tool(t, "rar")
	srv, e := setup(t, nntptest.Options{})
	m := movie(4<<20+2, 12)
	files := build(t, m, "rar", "a", "-m0", "-v1m", "-idq", "rel.rar", "Movie.2024.1080p.mkv")
	post := map[string][]byte{}
	rnd := rand.New(rand.NewSource(13))
	for _, b := range files {
		post[fmt.Sprintf("%032x", rnd.Uint64())] = b
	}
	p, err := srv.Post(post, 64<<10, nntptest.PostOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// yEnc garde les noms brouillés : l'ordre vient des en-têtes RAR.
	_, err = e.Analyze(context.Background(), "o2", p.NZB, Hint{})
	if err != nil {
		t.Fatal(err)
	}
	checkEntry(t, e, "o2", "Movie.2024.1080p.mkv", m)
}

func TestObfuscatedPlainVideo(t *testing.T) {
	srv, e := setup(t, nntptest.Options{})
	m := movie(3<<20, 14)
	p, err := srv.Post(map[string][]byte{"a8f3e9d0c1b2a3f4e5d6c7b8a9f0e1d2": m}, 64<<10, nntptest.PostOptions{})
	if err != nil {
		t.Fatal(err)
	}
	rel, err := e.Analyze(context.Background(), "o3", p.NZB, Hint{Name: "Film.2023.1080p.WEB"})
	if err != nil {
		t.Fatal(err)
	}
	if got := names(rel); len(got) != 1 || got[0] != "Film.2023.1080p.WEB.mkv:direct" {
		t.Fatalf("fichiers : %v", got)
	}
	checkEntry(t, e, "o3", "Film.2023.1080p.WEB.mkv", m)
}

func TestReanalysisAfterRestart(t *testing.T) {
	srv, e := setup(t, nntptest.Options{})
	m := movie(2<<20, 15)
	data := post(t, srv, map[string][]byte{"Film.mkv": m}, nil)
	tr := &http.Transport{}
	calls := 0
	tr.RegisterProtocol(Scheme, &Transport{E: e, Source: func(ctx context.Context, key string) ([]byte, Hint, error) {
		calls++
		return data, Hint{}, nil
	}})
	resp, err := (&http.Client{Transport: tr, Timeout: 30 * time.Second}).Get(URL("k9", "Film.mkv"))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if calls != 1 || !bytes.Equal(b, m) {
		t.Fatalf("relecture : %d appels, %d octets", calls, len(b))
	}
}
