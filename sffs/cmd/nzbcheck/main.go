// nzbcheck : essai de lecture directe d'un ou plusieurs NZB sur les serveurs Usenet, sans
// rien télécharger d'autre que les en-têtes et l'échantillon lu.
//
//	nzbcheck -providers serveurs.json [-read 64] [-pass mdp] fichier.nzb...
//
// serveurs.json : liste au format "providers" de usenet.json (fichier 0600).
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"sffs/internal/usenetfs"
)

func main() {
	prov := flag.String("providers", "", "fichier JSON des serveurs")
	readMB := flag.Int("read", 64, "Mio lus au milieu de chaque fichier (0 : rien)")
	pass := flag.String("pass", "", "mot de passe d'archive")
	flag.Parse()
	b, err := os.ReadFile(*prov)
	if err != nil {
		log.Fatal(err)
	}
	var ps []usenetfs.Provider
	if err := json.Unmarshal(b, &ps); err != nil {
		log.Fatal(err)
	}
	e := usenetfs.New(usenetfs.Config{Providers: ps, ExtractDir: os.TempDir() + "/nzbcheck"})
	ctx := context.Background()
	for name, err := range e.Client().Check(ctx) {
		fmt.Printf("serveur %s : %v\n", name, errText(err))
	}
	for i, f := range flag.Args() {
		data, err := os.ReadFile(f)
		if err != nil {
			fmt.Println(err)
			continue
		}
		t0 := time.Now()
		h := usenetfs.Hint{Name: strings.TrimSuffix(filepath.Base(f), ".nzb")}
		if *pass != "" {
			h.Passwords = []string{*pass}
		}
		rel, err := e.Analyze(ctx, fmt.Sprint(i), data, h)
		fmt.Printf("\n%s\n  analyse %s : ", filepath.Base(f), time.Since(t0).Round(time.Millisecond))
		if err != nil {
			fmt.Println("ÉCHEC", err)
			continue
		}
		fmt.Printf("%d fichier(s), %d articles vérifiés, mot de passe %v\n", len(rel.Entries), rel.Checked, rel.Password)
		for _, en := range rel.Entries {
			fmt.Printf("  - %s (%s, %.2f Gio)", en.Name, en.How, float64(en.Size)/(1<<30))
			if r, err := en.Reader(); err == nil {
				head := make([]byte, 4)
				r.ReadAt(head, 0)
				fmt.Printf(" début %x", head)
			}
			if *readMB > 0 && en.How != "extract" {
				r, _ := en.Reader()
				n := min(int64(*readMB)<<20, en.Size)
				t1 := time.Now()
				got, err := io.Copy(io.Discard, io.NewSectionReader(r, en.Size/2, n))
				d := time.Since(t1)
				fmt.Printf(" lecture %d Mio en %s = %.1f Mio/s %v", got>>20, d.Round(time.Millisecond), float64(got)/(1<<20)/d.Seconds(), errText(err))
			}
			fmt.Println()
		}
	}
}

func errText(err error) string {
	if err == nil {
		return "ok"
	}
	return err.Error()
}
