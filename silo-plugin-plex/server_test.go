package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/manifest"
	"google.golang.org/protobuf/types/known/structpb"
)

// fakePlex : propriétaire "own", ami uuid "f1", partagé id 20, foyer id 30.
type fakePlex struct {
	tokens      map[string]plexUser
	friendsDown bool
	friends     []string
	pinToken    string
}

func (f *fakePlex) handler(t *testing.T) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v2/pins", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Plex-Client-Identifier") == "" {
			t.Error("client id absent")
		}
		json.NewEncoder(w).Encode(plexPin{ID: 77, Code: "abc"})
	})
	mux.HandleFunc("GET /api/v2/pins/77", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(plexPin{ID: 77, Code: "abc", AuthToken: f.pinToken})
	})
	mux.HandleFunc("GET /api/v2/user", func(w http.ResponseWriter, r *http.Request) {
		u, ok := f.tokens[r.Header.Get("X-Plex-Token")]
		if !ok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		json.NewEncoder(w).Encode(u)
	})
	mux.HandleFunc("GET /api/users", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Plex-Token") != "own" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/xml")
		w.Write([]byte(`<MediaContainer><User id="20" title="s"><Server id="1"/></User></MediaContainer>`))
	})
	mux.HandleFunc("GET /api/v2/home/users", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"users":[{"id":30,"uuid":"h3"}]}`))
	})
	mux.HandleFunc("POST /community", func(w http.ResponseWriter, r *http.Request) {
		if f.friendsDown {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		var out struct {
			Data struct {
				All []map[string]map[string]string `json:"allFriendsV2"`
			} `json:"data"`
		}
		for _, id := range f.friends {
			out.Data.All = append(out.Data.All, map[string]map[string]string{"user": {"id": id}})
		}
		json.NewEncoder(w).Encode(out)
	})
	return mux
}

func setup(t *testing.T) (*provider, *fakePlex) {
	f := &fakePlex{tokens: map[string]plexUser{
		"own":   {ID: 1, UUID: "o1", Username: "owner"},
		"tfr":   {ID: 10, UUID: "f1", Username: "ami", FriendlyName: "Ami", Email: "a@x", Thumb: "https://plex.tv/u/a.png", Confirmed: true},
		"tsh":   {ID: 20, UUID: "s2", Username: "partage"},
		"thome": {ID: 30, UUID: "h3", Username: "foyer"},
		"tno":   {ID: 99, UUID: "x9", Username: "inconnu"},
	}, friends: []string{"f1"}}
	srv := httptest.NewServer(f.handler(t))
	t.Cleanup(srv.Close)
	p := newProvider()
	p.api = &plexAPI{tv: srv.URL, community: srv.URL + "/community", app: "https://app.plex.tv/auth", http: srv.Client()}
	v, _ := structpb.NewStruct(map[string]any{"owner_token": "own"})
	p.apply([]*pluginv1.ConfigEntry{{Key: "plex", Value: v}})
	return p, f
}

func signIn(t *testing.T, p *provider, f *fakePlex, token string) *pluginv1.AuthenticateResponse {
	t.Helper()
	ctx := context.Background()
	init, err := p.InitAuthorize(ctx, &pluginv1.InitAuthorizeRequest{RedirectUri: "https://silo.example/api/v2/auth/oauth/cb/5", State: "st"})
	if err != nil {
		t.Fatal(err)
	}
	frag, _ := url.ParseQuery(strings.SplitN(init.GetAuthorizeUrl(), "#?", 2)[1])
	fwd, _ := url.Parse(frag.Get("forwardUrl"))
	if frag.Get("code") != "abc" || fwd.Query().Get("state") != "st" || fwd.Query().Get("code") != "77" || fwd.Host != "silo.example" {
		t.Fatalf("URL d'autorisation: %s", init.GetAuthorizeUrl())
	}
	f.pinToken = token
	res, err := p.ExchangeCode(ctx, &pluginv1.ExchangeCodeRequest{Code: "77", State: "st", ProviderState: init.GetProviderState()})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestSignInAllowed(t *testing.T) {
	p, f := setup(t)
	for tok, subj := range map[string]string{"own": "o1", "tfr": "f1", "tsh": "s2", "thome": "h3"} {
		res := signIn(t, p, f, tok)
		if res.GetExternalSubject() != subj || res.GetDenial() != 0 {
			t.Fatalf("%s: %+v", tok, res)
		}
	}
	res := signIn(t, p, f, "tfr")
	if res.GetDisplayName() != "Ami" || res.GetUsername() != "ami" || res.GetPictureUrl() == "" || res.GetRefreshState().AsMap()["plex_token"] != "tfr" {
		t.Fatalf("identité: %+v", res)
	}
	if res.EmailVerified == nil || !*res.EmailVerified {
		t.Fatalf("e-mail confirmé par Plex non transmis: %+v", res)
	}
	// E-mail non confirmé chez Plex : pas vérifié.
	if res := signIn(t, p, f, "tsh"); res.EmailVerified != nil {
		t.Fatalf("e-mail non confirmé marqué vérifié: %+v", res)
	}
}

func TestSignInRefused(t *testing.T) {
	p, f := setup(t)
	res := signIn(t, p, f, "tno")
	if res.GetExternalSubject() != "" || res.GetDenial() != pluginv1.AuthDenial_AUTH_DENIAL_NOT_PERMITTED {
		t.Fatalf("inconnu accepté: %+v", res)
	}
	// Amis illisibles : refus non définitif pour un inconnu, accès pour un partagé.
	f.friendsDown = true
	p.list = nil
	if res := signIn(t, p, f, "tno"); res.GetDenial() != pluginv1.AuthDenial_AUTH_DENIAL_PROVIDER_UNAVAILABLE {
		t.Fatalf("amis en panne: %+v", res)
	}
	if res := signIn(t, p, f, "tsh"); res.GetExternalSubject() != "s2" {
		t.Fatalf("partagé refusé: %+v", res)
	}
	// PIN non validé.
	start := time.Now()
	if res := signIn(t, p, f, ""); res.GetDenial() != pluginv1.AuthDenial_AUTH_DENIAL_INVALID_CREDENTIALS || time.Since(start) > 10*time.Second {
		t.Fatalf("PIN vide: %+v", res)
	}
	// Code qui n'est pas le PIN de l'état.
	init, _ := p.InitAuthorize(context.Background(), &pluginv1.InitAuthorizeRequest{RedirectUri: "https://s/cb", State: "x"})
	if res, _ := p.ExchangeCode(context.Background(), &pluginv1.ExchangeCodeRequest{Code: "78", ProviderState: init.GetProviderState()}); res.GetDenial() != pluginv1.AuthDenial_AUTH_DENIAL_INVALID_CREDENTIALS {
		t.Fatalf("code falsifié: %+v", res)
	}
}

func TestCheckAccount(t *testing.T) {
	p, f := setup(t)
	res := signIn(t, p, f, "tfr")
	check := func() pluginv1.CheckAccountStatus {
		p.list = nil
		r, err := p.CheckAccount(context.Background(), &pluginv1.CheckAccountRequest{ExternalSubject: res.GetExternalSubject(), RefreshState: res.GetRefreshState()})
		if err != nil {
			t.Fatal(err)
		}
		return r.GetStatus()
	}
	if s := check(); s != pluginv1.CheckAccountStatus_CHECK_ACCOUNT_STATUS_ACTIVE {
		t.Fatalf("ami: %v", s)
	}
	f.friendsDown = true
	if s := check(); s != pluginv1.CheckAccountStatus_CHECK_ACCOUNT_STATUS_UNAVAILABLE {
		t.Fatalf("panne: %v", s)
	}
	f.friendsDown, f.friends = false, nil
	if s := check(); s != pluginv1.CheckAccountStatus_CHECK_ACCOUNT_STATUS_NOT_PERMITTED {
		t.Fatalf("retiré des amis: %v", s)
	}
}

func TestTestConnection(t *testing.T) {
	p, _ := setup(t)
	v, _ := structpb.NewStruct(map[string]any{"owner_token": "own"})
	r, _ := p.TestConnection(context.Background(), &pluginv1.AuthTestConnectionRequest{Config: []*pluginv1.ConfigEntry{{Key: "plex", Value: v}}})
	if !r.GetOk() || len(r.GetSteps()) != 2 {
		t.Fatalf("%+v", r)
	}
	v, _ = structpb.NewStruct(map[string]any{"owner_token": "faux"})
	r, _ = p.TestConnection(context.Background(), &pluginv1.AuthTestConnectionRequest{Config: []*pluginv1.ConfigEntry{{Key: "plex", Value: v}}})
	if r.GetOk() || !strings.Contains(r.GetSteps()[0].GetMessage(), "refusé") {
		t.Fatalf("%+v", r)
	}
}

func TestManifest(t *testing.T) {
	m, err := manifest.Load(manifestJSON)
	if err != nil {
		t.Fatal(err)
	}
	if err := manifest.Validate(m); err != nil {
		t.Fatal(err)
	}
}
