package usenetfs

import (
	"encoding/json"
	"log"
	"os"
	"sort"
	"sync"
	"time"
)

// Consommation par serveur et par jour (UTC) : données reçues (décodées), articles servis,
// absents et erreurs. Gardée 400 jours dans un fichier JSON (écrit au plus une fois par minute).

// Usage : compteurs d'un serveur sur une journée.
type Usage struct {
	Bytes    int64 `json:"bytes"`
	Articles int64 `json:"articles"`
	Missing  int64 `json:"missing"`
	Errors   int64 `json:"errors"`
}

type usageBook struct {
	mu    sync.Mutex
	path  string
	days  map[string]map[string]*Usage // "2026-12-10" -> serveur -> compteurs
	dirty bool
}

const usageKeepDays = 400

func newUsageBook(path string) *usageBook {
	b := &usageBook{path: path, days: map[string]map[string]*Usage{}}
	if path != "" {
		if raw, err := os.ReadFile(path); err == nil {
			if err := json.Unmarshal(raw, &b.days); err != nil {
				log.Printf("usenet : consommation %s illisible : %v", path, err)
				b.days = map[string]map[string]*Usage{}
			}
		}
		go b.loop()
	}
	return b
}

func (b *usageBook) add(name string, f func(*Usage)) {
	day := time.Now().UTC().Format("2006-01-02")
	b.mu.Lock()
	d := b.days[day]
	if d == nil {
		d = map[string]*Usage{}
		b.days[day] = d
	}
	u := d[name]
	if u == nil {
		u = &Usage{}
		d[name] = u
	}
	f(u)
	b.dirty = true
	b.mu.Unlock()
}

func (b *usageBook) loop() {
	for range time.Tick(time.Minute) {
		b.save()
	}
}

func (b *usageBook) save() {
	if b.path == "" {
		return
	}
	b.mu.Lock()
	if !b.dirty {
		b.mu.Unlock()
		return
	}
	limit := time.Now().UTC().AddDate(0, 0, -usageKeepDays).Format("2006-01-02")
	for d := range b.days {
		if d < limit {
			delete(b.days, d)
		}
	}
	raw, err := json.Marshal(b.days)
	b.dirty = false
	b.mu.Unlock()
	if err != nil {
		return
	}
	tmp := b.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err == nil {
		os.Rename(tmp, b.path)
	}
}

// DayUsage : un jour, par serveur.
type DayUsage struct {
	Day     string           `json:"day"`
	Servers map[string]Usage `json:"servers"`
}

// Days : les n derniers jours (le plus ancien d'abord), jours vides compris.
func (b *usageBook) Days(n int) []DayUsage {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now().UTC()
	out := make([]DayUsage, 0, n)
	for i := n - 1; i >= 0; i-- {
		day := now.AddDate(0, 0, -i).Format("2006-01-02")
		du := DayUsage{Day: day, Servers: map[string]Usage{}}
		for name, u := range b.days[day] {
			du.Servers[name] = *u
		}
		out = append(out, du)
	}
	return out
}

// Totals : somme par serveur des jours depuis since ("" : tout).
func (b *usageBook) Totals(since string) map[string]Usage {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := map[string]Usage{}
	days := make([]string, 0, len(b.days))
	for d := range b.days {
		days = append(days, d)
	}
	sort.Strings(days)
	for _, d := range days {
		if d < since {
			continue
		}
		for name, u := range b.days[d] {
			t := out[name]
			t.Bytes += u.Bytes
			t.Articles += u.Articles
			t.Missing += u.Missing
			t.Errors += u.Errors
			out[name] = t
		}
	}
	return out
}

// UsageDays : consommation des n derniers jours, par serveur.
func (c *Client) UsageDays(n int) []DayUsage { return c.usage.Days(n) }

// UsageTotals : consommation cumulée par serveur depuis since (AAAA-MM-JJ, "" : tout).
func (c *Client) UsageTotals(since string) map[string]Usage { return c.usage.Totals(since) }

// SetUsageFile : fichier où garder la consommation (à appeler une fois, au démarrage).
func (c *Client) SetUsageFile(path string) { c.usage = newUsageBook(path) }

// SaveUsage : écrit la consommation tout de suite (arrêt).
func (c *Client) SaveUsage() { c.usage.save() }
