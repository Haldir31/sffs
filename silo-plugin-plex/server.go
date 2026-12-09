package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/protobuf/types/known/structpb"
)

// config : réglages de l'installation (clé "plex").
type config struct {
	OwnerToken string
	Product    string
}

func (c config) client() string {
	sum := sha256.Sum256([]byte("silo-auth-plex|" + c.OwnerToken))
	return "silo-auth-plex-" + hex.EncodeToString(sum[:8])
}

func parseConfig(entries []*pluginv1.ConfigEntry) config {
	c := config{Product: "Silo"}
	for _, e := range entries {
		if e.GetKey() != "plex" || e.GetValue() == nil {
			continue
		}
		m := e.GetValue().AsMap()
		if v, ok := m["owner_token"].(string); ok {
			c.OwnerToken = strings.TrimSpace(v)
		}
		if v, ok := m["product"].(string); ok && strings.TrimSpace(v) != "" {
			c.Product = strings.TrimSpace(v)
		}
	}
	return c
}

// allowList : qui peut se connecter, lu avec le jeton du propriétaire.
type allowList struct {
	ownerID   int64
	ownerUUID string
	ids       map[int64]bool  // partages de serveur, foyer
	uuids     map[string]bool // amis, foyer
	partial   error           // une source n'a pas pu être lue
	at        time.Time
}

func (a *allowList) allows(u *plexUser) bool {
	return u.ID == a.ownerID || u.UUID == a.ownerUUID || a.ids[u.ID] || a.uuids[u.UUID]
}

type provider struct {
	pluginv1.UnimplementedAuthProviderServer
	pluginv1.UnimplementedAuthProviderChecksServer

	api *plexAPI
	ttl time.Duration

	mu    sync.Mutex
	cfg   config
	list  *allowList
	token string // jeton pour lequel list a été lue
}

var (
	_ pluginv1.AuthProviderServer       = (*provider)(nil)
	_ pluginv1.AuthProviderChecksServer = (*provider)(nil)
)

func newProvider() *provider {
	return &provider{api: defaultPlexAPI(), ttl: 5 * time.Minute, cfg: config{Product: "Silo"}}
}

func (p *provider) apply(entries []*pluginv1.ConfigEntry) {
	c := parseConfig(entries)
	p.mu.Lock()
	p.cfg, p.list = c, nil
	p.mu.Unlock()
}

func (p *provider) config() config {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cfg
}

// loadAllowList lit le propriétaire, ses partages, son foyer et ses amis.
// Seul le propriétaire est indispensable ; une autre source illisible est
// notée dans partial (un refus n'est alors pas définitif).
func (p *provider) loadAllowList(ctx context.Context, c config) (*allowList, error) {
	if c.OwnerToken == "" {
		return nil, errors.New("jeton Plex du propriétaire non réglé")
	}
	client := c.client()
	owner, err := p.api.user(ctx, client, c.Product, c.OwnerToken)
	if err != nil {
		return nil, fmt.Errorf("compte propriétaire: %w", err)
	}
	a := &allowList{ownerID: owner.ID, ownerUUID: owner.UUID, ids: map[int64]bool{}, uuids: map[string]bool{}, at: time.Now()}
	var errs []string
	if ids, err := p.api.sharedUserIDs(ctx, client, c.Product, c.OwnerToken); err != nil {
		errs = append(errs, "partages: "+err.Error())
	} else {
		for id := range ids {
			a.ids[id] = true
		}
	}
	if ids, uuids, err := p.api.homeUserIDs(ctx, client, c.Product, c.OwnerToken); err != nil {
		errs = append(errs, "foyer: "+err.Error())
	} else {
		for id := range ids {
			a.ids[id] = true
		}
		for id := range uuids {
			a.uuids[id] = true
		}
	}
	if uuids, err := p.api.friendUUIDs(ctx, client, c.Product, c.OwnerToken); err != nil {
		errs = append(errs, "amis: "+err.Error())
	} else {
		for id := range uuids {
			a.uuids[id] = true
		}
	}
	if len(errs) > 0 {
		a.partial = errors.New(strings.Join(errs, "; "))
	}
	return a, nil
}

// allowed lit la liste (en cache ttl, sauf si incomplète) et dit si u y est.
func (p *provider) allowed(ctx context.Context, c config, u *plexUser) (bool, error) {
	p.mu.Lock()
	a := p.list
	if a != nil && (p.token != c.OwnerToken || time.Since(a.at) >= p.ttl || a.partial != nil) {
		a = nil
	}
	p.mu.Unlock()
	if a == nil {
		var err error
		if a, err = p.loadAllowList(ctx, c); err != nil {
			return false, err
		}
		p.mu.Lock()
		p.list, p.token = a, c.OwnerToken
		p.mu.Unlock()
	}
	if a.allows(u) {
		return true, nil
	}
	return false, a.partial
}

func denial(d pluginv1.AuthDenial, detail string) *pluginv1.AuthenticateResponse {
	return &pluginv1.AuthenticateResponse{Denial: d, DenialDetail: detail}
}

func (p *provider) Authenticate(context.Context, *pluginv1.AuthenticateRequest) (*pluginv1.AuthenticateResponse, error) {
	return denial(pluginv1.AuthDenial_AUTH_DENIAL_INVALID_CREDENTIALS, "connexion Plex seulement par plex.tv"), nil
}

// InitAuthorize crée un PIN Plex ; plex.tv renvoie ensuite le navigateur sur
// redirect_uri avec state et code = numéro du PIN.
func (p *provider) InitAuthorize(ctx context.Context, req *pluginv1.InitAuthorizeRequest) (*pluginv1.InitAuthorizeResponse, error) {
	c := p.config()
	client := c.client()
	pin, err := p.api.createPin(ctx, client, c.Product)
	if err != nil {
		return nil, err
	}
	fwd, err := url.Parse(req.GetRedirectUri())
	if err != nil || fwd.Scheme == "" {
		return nil, fmt.Errorf("adresse de retour invalide")
	}
	q := fwd.Query()
	q.Set("state", req.GetState())
	q.Set("code", strconv.FormatInt(pin.ID, 10))
	fwd.RawQuery = q.Encode()
	frag := url.Values{}
	frag.Set("clientID", client)
	frag.Set("code", pin.Code)
	frag.Set("forwardUrl", fwd.String())
	frag.Set("context[device][product]", c.Product)
	state, err := structpb.NewStruct(map[string]any{"pin_id": strconv.FormatInt(pin.ID, 10), "client": client})
	if err != nil {
		return nil, err
	}
	return &pluginv1.InitAuthorizeResponse{AuthorizeUrl: p.api.app + "#?" + frag.Encode(), ProviderState: state}, nil
}

// ExchangeCode lit le jeton du PIN, le compte Plex, et vérifie qu'il est
// autorisé.
func (p *provider) ExchangeCode(ctx context.Context, req *pluginv1.ExchangeCodeRequest) (*pluginv1.AuthenticateResponse, error) {
	c := p.config()
	st := req.GetProviderState().AsMap()
	pinID, _ := st["pin_id"].(string)
	client, _ := st["client"].(string)
	id, err := strconv.ParseInt(pinID, 10, 64)
	if err != nil || id <= 0 || client == "" || req.GetCode() != pinID {
		return denial(pluginv1.AuthDenial_AUTH_DENIAL_INVALID_CREDENTIALS, "PIN Plex inconnu"), nil
	}
	var token string
	for try := 0; try < 4 && token == ""; try++ {
		if try > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Second):
			}
		}
		pin, err := p.api.checkPin(ctx, client, c.Product, id)
		if err != nil {
			if strings.Contains(err.Error(), "HTTP 404") {
				return denial(pluginv1.AuthDenial_AUTH_DENIAL_INVALID_CREDENTIALS, "PIN Plex expiré"), nil
			}
			return denial(pluginv1.AuthDenial_AUTH_DENIAL_PROVIDER_UNAVAILABLE, err.Error()), nil
		}
		token = pin.AuthToken
	}
	if token == "" {
		return denial(pluginv1.AuthDenial_AUTH_DENIAL_INVALID_CREDENTIALS, "PIN Plex non validé"), nil
	}
	u, err := p.api.user(ctx, client, c.Product, token)
	if err != nil {
		return denial(pluginv1.AuthDenial_AUTH_DENIAL_PROVIDER_UNAVAILABLE, "compte Plex: "+err.Error()), nil
	}
	ok, err := p.allowed(ctx, c, u)
	switch {
	case ok:
	case err != nil:
		return denial(pluginv1.AuthDenial_AUTH_DENIAL_PROVIDER_UNAVAILABLE, "liste des amis Plex: "+err.Error()), nil
	default:
		return denial(pluginv1.AuthDenial_AUTH_DENIAL_NOT_PERMITTED, "compte Plex "+u.Username+" : ni ami ni partage"), nil
	}
	return identity(u, token), nil
}

func identity(u *plexUser, token string) *pluginv1.AuthenticateResponse {
	name := u.FriendlyName
	if name == "" {
		name = u.Title
	}
	if name == "" {
		name = u.Username
	}
	r := &pluginv1.AuthenticateResponse{
		ExternalSubject: u.UUID,
		DisplayName:     name,
		Email:           u.Email,
		Issuer:          "https://plex.tv",
		Username:        u.Username,
	}
	// E-mail confirmé par Plex : Silo peut relier la connexion au compte existant de même
	// adresse (réglage de correspondance par e-mail), au lieu de refuser un second compte.
	if r.Email != "" && u.Confirmed {
		verified := true
		r.EmailVerified = &verified
	}
	if strings.HasPrefix(u.Thumb, "https://") || strings.HasPrefix(u.Thumb, "http://") {
		r.PictureUrl = u.Thumb
	}
	if token != "" {
		// Gardé (chiffré par Silo) pour revérifier le compte et, plus tard,
		// importer son historique Plex.
		r.RefreshState, _ = structpb.NewStruct(map[string]any{"plex_token": token, "plex_id": strconv.FormatInt(u.ID, 10)})
	}
	return r
}

// CheckAccount revérifie qu'une personne est toujours amie ou partagée.
func (p *provider) CheckAccount(ctx context.Context, req *pluginv1.CheckAccountRequest) (*pluginv1.CheckAccountResponse, error) {
	if req.GetGroupMembershipRequired() {
		return &pluginv1.CheckAccountResponse{Status: pluginv1.CheckAccountStatus_CHECK_ACCOUNT_STATUS_UNSUPPORTED}, nil
	}
	c := p.config()
	st := req.GetRefreshState().AsMap()
	token, _ := st["plex_token"].(string)
	u := &plexUser{UUID: req.GetExternalSubject()}
	if s, _ := st["plex_id"].(string); s != "" {
		u.ID, _ = strconv.ParseInt(s, 10, 64)
	}
	if token != "" {
		if cur, err := p.api.user(ctx, c.client(), c.Product, token); err == nil && cur.UUID == u.UUID {
			u = cur
		}
	}
	ok, err := p.allowed(ctx, c, u)
	switch {
	case ok:
		resp := &pluginv1.CheckAccountResponse{Status: pluginv1.CheckAccountStatus_CHECK_ACCOUNT_STATUS_ACTIVE}
		if u.Username != "" {
			acc := identity(u, "")
			resp.Account = acc
		} else {
			resp.Account = &pluginv1.AuthenticateResponse{ExternalSubject: u.UUID}
		}
		return resp, nil
	case err != nil:
		return &pluginv1.CheckAccountResponse{Status: pluginv1.CheckAccountStatus_CHECK_ACCOUNT_STATUS_UNAVAILABLE}, nil
	default:
		return &pluginv1.CheckAccountResponse{Status: pluginv1.CheckAccountStatus_CHECK_ACCOUNT_STATUS_NOT_PERMITTED}, nil
	}
}

func (p *provider) TestConnection(ctx context.Context, req *pluginv1.AuthTestConnectionRequest) (*pluginv1.AuthTestConnectionResponse, error) {
	c := parseConfig(req.GetConfig())
	step := func(id, label string, ok bool, msg string) *pluginv1.AuthTestStep {
		return &pluginv1.AuthTestStep{Id: id, Label: label, Ok: ok, Message: msg}
	}
	if c.OwnerToken == "" {
		return &pluginv1.AuthTestConnectionResponse{Steps: []*pluginv1.AuthTestStep{step("owner", "Compte Plex propriétaire", false, "Jeton non réglé.")}}, nil
	}
	a, err := p.loadAllowList(ctx, c)
	if err != nil {
		msg := "Plex injoignable."
		if errors.Is(err, errUnauthorized) {
			msg = "Jeton refusé par Plex."
		}
		return &pluginv1.AuthTestConnectionResponse{Steps: []*pluginv1.AuthTestStep{step("owner", "Compte Plex propriétaire", false, msg)}}, nil
	}
	steps := []*pluginv1.AuthTestStep{step("owner", "Compte Plex propriétaire", true, "Jeton accepté.")}
	if a.partial != nil {
		steps = append(steps, step("access", "Amis et partages", false, "Liste incomplète : "+a.partial.Error()))
	} else {
		steps = append(steps, step("access", "Amis et partages", true,
			fmt.Sprintf("%d comptes par identifiant, %d par uuid.", len(a.ids), len(a.uuids))))
	}
	return &pluginv1.AuthTestConnectionResponse{Steps: steps, Ok: a.partial == nil}, nil
}
