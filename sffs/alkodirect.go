package main

// Lien direct des Alkodiques (comme Ether) : l'adresse alldebrid.com/f/… gardée par StreamFusion
// est échangée par sffs contre un lien de téléchargement, avec la clé AllDebrid de l'utilisateur
// (SFFS_ALLDEBRID_KEY_FILE). Sans clé, le lien passe par StreamFusion comme avant.
//
// Une seule demande par appel, jamais de nouvel essai ici : resolve applique les plafonds et la
// mise à l'écart (linkguard.go). La clé et les adresses ne sont jamais écrites dans le journal.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

var allDebridAPI = "https://api.alldebrid.com"

// alkoSourceURL lit l'adresse source d'un fichier des Alkodiques ; remplacé par les tests.
var alkoSourceURL = func(ctx context.Context, dsn, playbackID string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return "", errors.New("base StreamFusion injoignable")
	}
	defer conn.Close(context.Background())
	var u string
	err = conn.QueryRow(ctx, `SELECT l.source_url FROM alko_integration.files f
		JOIN alko_integration.source_links l ON l.token = f.token
		WHERE f.playback_id::text = $1`, playbackID).Scan(&u)
	if err != nil {
		return "", errors.New("lien source absent de StreamFusion")
	}
	return u, nil
}

// allDebridKey relit la clé à chaque demande : la changer ne demande pas de redémarrage.
func allDebridKey() string {
	f := os.Getenv("SFFS_ALLDEBRID_KEY_FILE")
	if f == "" {
		return ""
	}
	b, err := os.ReadFile(f)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// unlockAlko échange le fichier contre un lien direct. gone : ce fichier seul est en cause (une
// remplaçante peut servir) ; sinon l'erreur touche le compte ou le service.
func (r *resolver) unlockAlko(ctx context.Context, key, hash string) (link string, gone bool, err error) {
	src, err := alkoSourceURL(ctx, r.cfg.dsn, strings.TrimPrefix(hash, alkoPrefix))
	if err != nil {
		return "", true, err
	}
	return r.unlockLink(ctx, key, src)
}

// unlockLink échange une adresse alldebrid.com/f/… contre un lien de téléchargement.
func (r *resolver) unlockLink(ctx context.Context, key, src string) (link string, gone bool, err error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, allDebridAPI+"/v4/link/unlock?agent=sffs",
		strings.NewReader(url.Values{"link": {src}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := r.client.Do(req)
	if err != nil {
		return "", false, fmt.Errorf("alldebrid : %w", redactErr(err))
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var out struct {
		Status string `json:"status"`
		Data   struct {
			Link string `json:"link"`
		} `json:"data"`
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &out) != nil {
		return "", false, fmt.Errorf("alldebrid : statut %d, réponse illisible", resp.StatusCode)
	}
	if out.Status != "success" || out.Data.Link == "" {
		c := out.Error.Code
		gone = c == "LINK_DOWN" || c == "LINK_NOT_FOUND" || c == "LINK_ERROR" || c == "LINK_NOT_SUPPORTED" || c == "LINK_INFRINGING_FILE"
		return "", gone, fmt.Errorf("alldebrid : %s %s", c, shortDetail([]byte(out.Error.Message)))
	}
	return out.Data.Link, false, nil
}
