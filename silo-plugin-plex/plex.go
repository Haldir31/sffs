package main

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// plexAPI parle à plex.tv (PIN, compte, partages) et à l'API communautaire
// (amis). Les adresses sont réglables pour les tests.
type plexAPI struct {
	tv, community, app string
	http               *http.Client
}

func defaultPlexAPI() *plexAPI {
	return &plexAPI{tv: "https://plex.tv", community: "https://community.plex.tv/api",
		app: "https://app.plex.tv/auth", http: &http.Client{Timeout: 20 * time.Second}}
}

var errUnauthorized = errors.New("plex: jeton refusé")

type plexUser struct {
	ID           int64  `json:"id"`
	UUID         string `json:"uuid"`
	Username     string `json:"username"`
	Title        string `json:"title"`
	FriendlyName string `json:"friendlyName"`
	Email        string `json:"email"`
	Thumb        string `json:"thumb"`
	// Confirmed : adresse e-mail confirmée chez Plex.
	Confirmed bool `json:"confirmed"`
}

type plexPin struct {
	ID        int64  `json:"id"`
	Code      string `json:"code"`
	AuthToken string `json:"authToken"`
}

func (p *plexAPI) headers(req *http.Request, client, product, token string) {
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Plex-Client-Identifier", client)
	req.Header.Set("X-Plex-Product", product)
	if token != "" {
		req.Header.Set("X-Plex-Token", token)
	}
}

func (p *plexAPI) do(ctx context.Context, method, url, client, product, token string, body []byte, out any) error {
	var rd *bytes.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	} else {
		rd = bytes.NewReader(nil)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, rd)
	if err != nil {
		return err
	}
	p.headers(req, client, product, token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := p.http.Do(req)
	if err != nil {
		// L'erreur de transport ne contient pas le jeton (il est en en-tête).
		return fmt.Errorf("plex: %w", err)
	}
	defer res.Body.Close()
	switch {
	case res.StatusCode == http.StatusUnauthorized:
		return errUnauthorized
	case res.StatusCode/100 != 2:
		return fmt.Errorf("plex: HTTP %d sur %s", res.StatusCode, strings.SplitN(url, "?", 2)[0])
	}
	if strings.Contains(res.Header.Get("Content-Type"), "xml") {
		return xml.NewDecoder(res.Body).Decode(out)
	}
	return json.NewDecoder(res.Body).Decode(out)
}

func (p *plexAPI) createPin(ctx context.Context, client, product string) (*plexPin, error) {
	var pin plexPin
	if err := p.do(ctx, http.MethodPost, p.tv+"/api/v2/pins?strong=true", client, product, "", nil, &pin); err != nil {
		return nil, err
	}
	if pin.ID == 0 || pin.Code == "" {
		return nil, errors.New("plex: PIN vide")
	}
	return &pin, nil
}

func (p *plexAPI) checkPin(ctx context.Context, client, product string, id int64) (*plexPin, error) {
	var pin plexPin
	err := p.do(ctx, http.MethodGet, p.tv+"/api/v2/pins/"+strconv.FormatInt(id, 10), client, product, "", nil, &pin)
	return &pin, err
}

func (p *plexAPI) user(ctx context.Context, client, product, token string) (*plexUser, error) {
	var u plexUser
	if err := p.do(ctx, http.MethodGet, p.tv+"/api/v2/user", client, product, token, nil, &u); err != nil {
		return nil, err
	}
	if u.UUID == "" {
		return nil, errors.New("plex: compte sans identifiant")
	}
	return &u, nil
}

// sharedUserIDs : utilisateurs avec qui le compte partage un serveur, et son
// foyer (identifiants numériques).
func (p *plexAPI) sharedUserIDs(ctx context.Context, client, product, token string) (map[int64]bool, error) {
	var doc struct {
		Users []struct {
			ID int64 `xml:"id,attr"`
		} `xml:"User"`
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.tv+"/api/users", nil)
	if err != nil {
		return nil, err
	}
	p.headers(req, client, product, token)
	req.Header.Set("Accept", "application/xml")
	res, err := p.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("plex: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusUnauthorized {
		return nil, errUnauthorized
	}
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("plex: HTTP %d sur /api/users", res.StatusCode)
	}
	if err := xml.NewDecoder(res.Body).Decode(&doc); err != nil {
		return nil, fmt.Errorf("plex: /api/users illisible: %w", err)
	}
	ids := map[int64]bool{}
	for _, u := range doc.Users {
		if u.ID > 0 {
			ids[u.ID] = true
		}
	}
	return ids, nil
}

// friendUUIDs : amis Plex du compte (identifiants uuid).
func (p *plexAPI) friendUUIDs(ctx context.Context, client, product, token string) (map[string]bool, error) {
	body, _ := json.Marshal(map[string]string{"query": "query { allFriendsV2 { user { id } } }"})
	var out struct {
		Data struct {
			AllFriendsV2 []struct {
				User struct {
					ID string `json:"id"`
				} `json:"user"`
			} `json:"allFriendsV2"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := p.do(ctx, http.MethodPost, p.community, client, product, token, body, &out); err != nil {
		return nil, err
	}
	if len(out.Errors) > 0 {
		return nil, fmt.Errorf("plex: amis: %s", out.Errors[0].Message)
	}
	ids := map[string]bool{}
	for _, f := range out.Data.AllFriendsV2 {
		if f.User.ID != "" {
			ids[f.User.ID] = true
		}
	}
	return ids, nil
}

// homeUserIDs : membres du foyer Plex (identifiants numériques).
func (p *plexAPI) homeUserIDs(ctx context.Context, client, product, token string) (map[int64]bool, map[string]bool, error) {
	var out struct {
		Users []struct {
			ID   int64  `json:"id"`
			UUID string `json:"uuid"`
		} `json:"users"`
	}
	if err := p.do(ctx, http.MethodGet, p.tv+"/api/v2/home/users", client, product, token, nil, &out); err != nil {
		return nil, nil, err
	}
	ids, uuids := map[int64]bool{}, map[string]bool{}
	for _, u := range out.Users {
		if u.ID > 0 {
			ids[u.ID] = true
		}
		if u.UUID != "" {
			uuids[u.UUID] = true
		}
	}
	return ids, uuids, nil
}
