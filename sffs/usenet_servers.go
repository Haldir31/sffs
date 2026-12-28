package main

// Serveurs Usenet (lecture directe) gérés depuis l'interface web : état, consommation, et liste
// modifiable (ajout, ordre, rôle principal/secours, connexions, désactivation) appliquée à chaud
// et écrite dans usenet.json. Les mots de passe ne quittent jamais sffs : la page reçoit
// seulement "has_pass", et un mot de passe laissé vide garde l'ancien.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"slices"
	"strings"
	"time"

	"sffs/internal/usenetfs"
)

// native : au moins un serveur actif, les NZB sont lus directement.
func (s *usenetSvc) native() bool {
	if s == nil || s.engine == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.nativeLocked()
}

func (s *usenetSvc) nativeLocked() bool {
	if s.engine == nil {
		return false
	}
	for _, p := range s.cfg.Providers {
		if !p.Disabled {
			return true
		}
	}
	return false
}

func providerRoles(ps []usenetfs.Provider) []string {
	var out []string
	for _, p := range ps {
		switch {
		case p.Disabled:
		case p.Backup:
			out = append(out, p.Name+" (secours)")
		default:
			out = append(out, p.Name)
		}
	}
	return out
}

type serverView struct {
	Name     string `json:"name"`
	Host     string `json:"host"`
	Port     int    `json:"port"`
	TLS      bool   `json:"tls"`
	User     string `json:"user"`
	HasPass  bool   `json:"has_pass"`
	Conns    int    `json:"conns"`
	Backup   bool   `json:"backup"`
	Disabled bool   `json:"disabled"`

	State *usenetfs.ProviderState `json:"state,omitempty"`
	Today usenetfs.Usage          `json:"today"`
	Month usenetfs.Usage          `json:"month"`
	Last  usenetfs.Usage          `json:"last30"`
	Total usenetfs.Usage          `json:"total"`
}

type serversView struct {
	Enabled   bool                `json:"enabled"`
	Native    bool                `json:"native"`
	Servers   []serverView        `json:"servers"`
	Days      []usenetfs.DayUsage `json:"days"`
	Passwords int                 `json:"passwords"` // mots de passe d'archives enregistrés (jamais renvoyés)
	Reads     []usenetEvent       `json:"reads"`
}

func (s *usenetSvc) serversView() serversView {
	if s == nil || s.engine == nil {
		return serversView{}
	}
	c := s.engine.Client()
	now := time.Now().UTC()
	today, month := now.Format("2006-01-02"), now.Format("2006-01")+"-01"
	d30 := now.AddDate(0, 0, -29).Format("2006-01-02")
	tt, tm, t30, all := c.UsageTotals(today), c.UsageTotals(month), c.UsageTotals(d30), c.UsageTotals("")
	states := map[string]usenetfs.ProviderState{}
	for _, st := range c.States() {
		states[st.Name] = st
	}
	s.mu.Lock()
	ps := append([]usenetfs.Provider(nil), s.cfg.Providers...)
	npw := len(s.cfg.Passwords)
	var reads []usenetEvent
	for _, e := range s.events {
		reads = append(reads, e)
	}
	s.mu.Unlock()
	v := serversView{Enabled: true, Native: s.native(), Days: c.UsageDays(30), Passwords: npw, Reads: reads}
	for _, p := range ps {
		sv := serverView{Name: p.Name, Host: p.Host, Port: p.Port, TLS: p.TLS, User: p.User, HasPass: p.Pass != "",
			Conns: p.Conns, Backup: p.Backup, Disabled: p.Disabled,
			Today: tt[p.Name], Month: tm[p.Name], Last: t30[p.Name], Total: all[p.Name]}
		if st, ok := states[p.Name]; ok {
			sv.State = &st
		}
		v.Servers = append(v.Servers, sv)
	}
	return v
}

// serverInput : un serveur envoyé par la page (Pass vide : inchangé ; PrevName : ancien nom).
type serverInput struct {
	usenetfs.Provider
	PrevName  string `json:"prev_name"`
	ClearPass bool   `json:"clear_pass"`
}

func (s *usenetSvc) withSecrets(in []serverInput) ([]usenetfs.Provider, error) {
	s.mu.Lock()
	old := map[string]usenetfs.Provider{}
	for _, p := range s.cfg.Providers {
		old[p.Name] = p
	}
	s.mu.Unlock()
	seen := map[string]bool{}
	var out []usenetfs.Provider
	for _, x := range in {
		p := x.Provider
		p.Name, p.Host, p.User = strings.TrimSpace(p.Name), strings.TrimSpace(p.Host), strings.TrimSpace(p.User)
		switch {
		case p.Name == "":
			return nil, errors.New("serveur sans nom")
		case seen[strings.ToLower(p.Name)]:
			return nil, fmt.Errorf("deux serveurs s'appellent %q", p.Name)
		case p.Host == "" || strings.ContainsAny(p.Host, " /:"):
			return nil, fmt.Errorf("%s : adresse invalide", p.Name)
		case p.Port < 1 || p.Port > 65535:
			return nil, fmt.Errorf("%s : port invalide", p.Name)
		case p.Conns < 1 || p.Conns > 500:
			return nil, fmt.Errorf("%s : de 1 à 500 connexions", p.Name)
		}
		seen[strings.ToLower(p.Name)] = true
		if p.Pass == "" && !x.ClearPass {
			prev := x.PrevName
			if prev == "" {
				prev = p.Name
			}
			p.Pass = old[prev].Pass
		}
		out = append(out, p)
	}
	return out, nil
}

// saveServers : nouvelle liste, appliquée à chaud puis écrite dans usenet.json.
func (s *usenetSvc) saveServers(in []serverInput, passwords *[]string) error {
	if s == nil || s.engine == nil {
		return errors.New("Usenet désactivé")
	}
	ps, err := s.withSecrets(in)
	if err != nil {
		return err
	}
	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()
	raw, err := os.ReadFile(s.cfgPath)
	if err != nil {
		return err
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		return fmt.Errorf("usenet.json illisible : %w", err)
	}
	if doc["providers"], err = json.Marshal(ps); err != nil {
		return err
	}
	if passwords != nil {
		var clean []string
		for _, p := range *passwords {
			if p = strings.TrimSpace(p); p != "" && !slices.Contains(clean, p) {
				clean = append(clean, p)
			}
		}
		if doc["passwords"], err = json.Marshal(clean); err != nil {
			return err
		}
		*passwords = clean
	}
	out, err := json.MarshalIndent(doc, "", " ")
	if err != nil {
		return err
	}
	tmp := s.cfgPath + ".tmp"
	if err := os.WriteFile(tmp, out, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, s.cfgPath); err != nil {
		return err
	}
	s.mu.Lock()
	s.cfg.Providers = ps
	if passwords != nil {
		s.cfg.Passwords = *passwords
	}
	pw := s.cfg.Passwords
	s.mu.Unlock()
	s.engine.Client().SetProviders(ps)
	s.engine.SetPasswords(pw)
	roles := strings.Join(providerRoles(ps), ", ")
	if roles == "" {
		roles = "aucun actif (NZB confiés à InfiniDysk)"
	}
	log.Printf("usenet : serveurs modifiés depuis l'interface : %s", roles)
	return nil
}

// testServer : connexion et identifiants d'un serveur du formulaire.
func (s *usenetSvc) testServer(ctx context.Context, in serverInput) (time.Duration, error) {
	if s == nil {
		return 0, errors.New("Usenet désactivé")
	}
	ps, err := s.withSecrets([]serverInput{in})
	if err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	return usenetfs.TestProvider(ctx, ps[0])
}
