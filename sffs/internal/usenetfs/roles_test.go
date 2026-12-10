package usenetfs

import (
	"context"
	"sync"
	"testing"

	"sffs/internal/nntptest"
	"sffs/internal/yenc"
)

func article(t *testing.T, srvs []*nntptest.Server, id string, data []byte) {
	t.Helper()
	for _, s := range srvs {
		if _, err := s.AddYenc(id, data, yenc.EncodeOptions{Name: "f", Part: 1, Total: 1, Begin: 1, FileSize: int64(len(data))}); err != nil {
			t.Fatal(err)
		}
	}
}

func prov(name string, s *nntptest.Server, backup bool) Provider {
	return Provider{Name: name, Host: s.Host(), Port: s.Port(), Conns: 4, Backup: backup}
}

func TestBackupOnlyWhenPrimaryMisses(t *testing.T) {
	a := nntptest.Start(t, nntptest.Options{})
	b := nntptest.Start(t, nntptest.Options{})
	article(t, []*nntptest.Server{a, b}, "both@x", []byte("commun"))
	article(t, []*nntptest.Server{b}, "only-backup@x", []byte("secours"))
	c := NewClient([]Provider{prov("secours", b, true), prov("principal", a, false)})
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		if p, err := c.Body(ctx, "both@x"); err != nil || string(p.Data) != "commun" {
			t.Fatalf("%v %v", p, err)
		}
	}
	if n := b.BodyRequests("both@x"); n != 0 {
		t.Fatalf("secours interrogé %d fois pour un article du principal", n)
	}
	if p, err := c.Body(ctx, "only-backup@x"); err != nil || string(p.Data) != "secours" {
		t.Fatalf("secours non utilisé : %v", err)
	}
	if _, err := c.Body(ctx, "nowhere@x"); err != ErrNoArticle {
		t.Fatalf("article absent : %v", err)
	}
	tot := c.UsageTotals("")
	if tot["principal"].Articles != 5 || tot["principal"].Missing != 2 || tot["secours"].Articles != 1 || tot["secours"].Bytes != 7 {
		t.Fatalf("consommation : %+v", tot)
	}
	// Principal injoignable : le secours prend le relais.
	a.Close()
	if p, err := c.Body(ctx, "both@x"); err != nil || string(p.Data) != "commun" {
		t.Fatalf("panne du principal : %v", err)
	}
}

func TestPrimariesShareLoad(t *testing.T) {
	a := nntptest.Start(t, nntptest.Options{})
	b := nntptest.Start(t, nntptest.Options{})
	srvs := []*nntptest.Server{a, b}
	ids := make([]string, 40)
	for i := range ids {
		ids[i] = string(rune('a'+i%26)) + string(rune('0'+i/26)) + "@x"
		article(t, srvs, ids[i], []byte("x"))
	}
	a.SetLatency(20e6)
	b.SetLatency(20e6)
	c := NewClient([]Provider{prov("p1", a, false), prov("p2", b, false)})
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			if _, err := c.Body(context.Background(), id); err != nil {
				t.Error(err)
			}
		}(id)
	}
	wg.Wait()
	tot := c.UsageTotals("")
	if tot["p1"].Articles == 0 || tot["p2"].Articles == 0 {
		t.Fatalf("charge non répartie : %+v", tot)
	}
}

func TestSetProvidersHot(t *testing.T) {
	a := nntptest.Start(t, nntptest.Options{})
	b := nntptest.Start(t, nntptest.Options{})
	article(t, []*nntptest.Server{a, b}, "id@x", []byte("v"))
	c := NewClient([]Provider{prov("a", a, false)})
	if _, err := c.Body(context.Background(), "id@x"); err != nil {
		t.Fatal(err)
	}
	pa := c.order()[0]
	// a désactivé, b ajouté ; puis a réactivé tel quel : connexions de a gardées tant qu'il ne change pas.
	pb := prov("b", b, false)
	disabled := prov("a", a, false)
	disabled.Disabled = true
	c.SetProviders([]Provider{disabled, pb})
	if st := c.States(); len(st) != 1 || st[0].Name != "b" {
		t.Fatalf("états : %+v", st)
	}
	if _, err := c.Body(context.Background(), "id@x"); err != nil || b.BodyRequests("id@x") != 1 {
		t.Fatalf("b non utilisé : %v", err)
	}
	c.SetProviders([]Provider{pb, prov("a", a, true)})
	if st := c.States(); len(st) != 2 || !st[1].Backup || c.order()[0].p.Name != "b" {
		t.Fatalf("états : %+v", st)
	}
	if c.order()[1] == pa {
		t.Fatal("pool retiré réutilisé")
	}
}
