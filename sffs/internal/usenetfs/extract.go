package usenetfs

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// Archives compressées : impossible d'y lire à un endroit précis sans tout décoder avant. Le
// fichier est donc décodé une fois, dans l'ordre, vers le disque ; la lecture commence dès que
// les premiers octets sont là et attend l'extraction quand elle saute plus loin. Les fichiers
// finis sont gardés (marqueur .done) jusqu'à ce que la place manque ou 3 jours sans lecture.

const (
	extractIdle = 72 * time.Hour
	extractWait = 10 * time.Minute // attente maximale d'une lecture devant l'extraction
)

type extractor struct {
	dir string
	max int64

	mu   sync.Mutex
	jobs map[string]*extractJob
}

type extractJob struct {
	path string
	size int64

	mu      sync.Mutex
	written int64
	done    bool
	err     error
	notify  chan struct{}
	used    time.Time
	f       *os.File
}

func newExtractor(dir string, max int64) *extractor {
	os.MkdirAll(dir, 0o700)
	return &extractor{dir: dir, max: max, jobs: map[string]*extractJob{}}
}

func jobID(key, name string) string {
	h := sha1.Sum([]byte(key + "/" + name))
	return hex.EncodeToString(h[:10])
}

func (x *extractor) open(key, name string, size int64, decode func(context.Context) (io.ReadCloser, error)) (io.ReaderAt, error) {
	id := jobID(key, name)
	x.mu.Lock()
	defer x.mu.Unlock()
	if j := x.jobs[id]; j != nil {
		j.mu.Lock()
		failed := j.err != nil
		j.used = time.Now()
		j.mu.Unlock()
		if !failed {
			return j, nil
		}
		delete(x.jobs, id)
	}
	p := filepath.Join(x.dir, id+".bin")
	if st, err := os.Stat(p); err == nil && st.Size() == size {
		if _, err := os.Stat(p + ".done"); err == nil {
			f, err := os.Open(p)
			if err == nil {
				os.Chtimes(p, time.Now(), time.Now())
				j := &extractJob{path: p, size: size, written: size, done: true, f: f, used: time.Now(), notify: make(chan struct{})}
				x.jobs[id] = j
				return j, nil
			}
		}
	}
	if err := x.makeRoom(size); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_TRUNC|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	os.Remove(p + ".done")
	j := &extractJob{path: p, size: size, f: f, used: time.Now(), notify: make(chan struct{})}
	x.jobs[id] = j
	go j.run(name, decode)
	return j, nil
}

func (j *extractJob) run(name string, decode func(context.Context) (io.ReadCloser, error)) {
	t0 := time.Now()
	ctx := context.Background()
	rc, err := decode(ctx)
	if err == nil {
		buf := make([]byte, 1<<20)
		for {
			n, rerr := rc.Read(buf)
			if n > 0 {
				j.mu.Lock()
				off := j.written
				j.mu.Unlock()
				if _, werr := j.f.WriteAt(buf[:n], off); werr != nil {
					err = werr
					break
				}
				j.mu.Lock()
				j.written += int64(n)
				close(j.notify)
				j.notify = make(chan struct{})
				j.mu.Unlock()
			}
			if rerr == io.EOF {
				break
			}
			if rerr != nil {
				err = rerr
				break
			}
		}
		rc.Close()
	}
	j.mu.Lock()
	if err == nil && j.written != j.size {
		err = fmt.Errorf("extraction : %d octets au lieu de %d", j.written, j.size)
	}
	j.done, j.err = true, err
	close(j.notify)
	j.notify = make(chan struct{})
	j.mu.Unlock()
	if err != nil {
		log.Printf("usenet : extraction de %s échouée : %v", name, err)
		return
	}
	os.WriteFile(j.path+".done", nil, 0o600)
	log.Printf("usenet : %s extrait en %s", name, time.Since(t0).Round(time.Second))
}

func (j *extractJob) ReadAt(p []byte, off int64) (int, error) {
	if off >= j.size {
		return 0, io.EOF
	}
	need := min(off+int64(len(p)), j.size)
	deadline := time.Now().Add(extractWait)
	j.mu.Lock()
	j.used = time.Now()
	for j.written < need && !j.done {
		ch := j.notify
		j.mu.Unlock()
		select {
		case <-ch:
		case <-time.After(time.Until(deadline)):
			return 0, errors.New("extraction trop lente")
		}
		j.mu.Lock()
	}
	err := j.err
	j.mu.Unlock()
	if err != nil {
		return 0, err
	}
	n, rerr := j.f.ReadAt(p[:need-off], off)
	if rerr == nil && n < len(p) {
		rerr = io.EOF
	}
	return n, rerr
}

// makeRoom : supprime les extractions finies les plus anciennes pour loger size octets.
func (x *extractor) makeRoom(size int64) error {
	if size > x.max {
		return fmt.Errorf("fichier compressé trop gros pour l'extraction (%d Gio)", size>>30)
	}
	type ent struct {
		path string
		size int64
		at   time.Time
	}
	var ents []ent
	var used int64
	matches, _ := filepath.Glob(filepath.Join(x.dir, "*.bin"))
	busy := map[string]bool{}
	for _, j := range x.jobs {
		j.mu.Lock()
		if !j.done || time.Since(j.used) < 10*time.Minute {
			busy[j.path] = true
		}
		j.mu.Unlock()
	}
	for _, m := range matches {
		st, err := os.Stat(m)
		if err != nil {
			continue
		}
		used += st.Size()
		if !busy[m] {
			ents = append(ents, ent{m, st.Size(), st.ModTime()})
		}
	}
	sort.Slice(ents, func(a, b int) bool { return ents[a].at.Before(ents[b].at) })
	for _, e := range ents {
		if used+size <= x.max {
			break
		}
		x.remove(e.path)
		used -= e.size
	}
	if used+size > x.max {
		return errors.New("plus de place pour extraire (extractions en cours)")
	}
	return nil
}

func (x *extractor) remove(p string) {
	for id, j := range x.jobs {
		if j.path == p {
			j.f.Close()
			delete(x.jobs, id)
		}
	}
	os.Remove(p)
	os.Remove(p + ".done")
}

// sweep : extractions inutilisées depuis 3 jours, ou interrompues.
func (x *extractor) sweep() {
	x.mu.Lock()
	defer x.mu.Unlock()
	matches, _ := filepath.Glob(filepath.Join(x.dir, "*.bin"))
	open := map[string]*extractJob{}
	for _, j := range x.jobs {
		open[j.path] = j
	}
	for _, m := range matches {
		if j := open[m]; j != nil {
			j.mu.Lock()
			idle := j.done && time.Since(j.used) > extractIdle
			j.mu.Unlock()
			if idle {
				x.remove(m)
			}
			continue
		}
		st, err := os.Stat(m)
		if err != nil {
			continue
		}
		if _, derr := os.Stat(m + ".done"); derr != nil || time.Since(st.ModTime()) > extractIdle {
			x.remove(m)
		}
	}
}
