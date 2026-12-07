package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

const defaultSocket = "/home/haldir/silo/run/sffs-api.sock"

type server struct {
	pluginv1.UnimplementedRequestRouterServer
}

// sffsClient parle à sffs par sa socket Unix (adresse vide ou unix:/chemin) ou en HTTP
// (interface web de sffs, clé = mot de passe de l'interface).
type sffsClient struct {
	base string
	key  string
	http *http.Client
}

func clientFor(c *pluginv1.RouterConnection) *sffsClient {
	base := strings.TrimSpace(c.GetBaseUrl())
	socket := ""
	if c.GetConfig() != nil {
		if v, ok := c.GetConfig().AsMap()["socket_path"].(string); ok {
			socket = strings.TrimSpace(v)
		}
	}
	switch {
	case strings.HasPrefix(base, "unix:"):
		socket, base = strings.TrimPrefix(strings.TrimPrefix(base, "unix:"), "//"), ""
	case strings.HasPrefix(base, "/"):
		socket, base = base, ""
	}
	cl := &sffsClient{key: c.GetApiKey(), http: &http.Client{Timeout: 30 * time.Second}}
	if base == "" {
		if socket == "" {
			socket = defaultSocket
		}
		cl.base = "http://sffs"
		cl.http.Transport = &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socket)
		}}
	} else {
		if !strings.Contains(base, "://") {
			base = "http://" + base
		}
		cl.base = strings.TrimRight(base, "/")
	}
	return cl
}

type sffsState struct {
	Status   string `json:"status"`
	Versions int    `json:"versions"`
	Message  string `json:"message"`
	Key      string `json:"key"`
}

func (c *sffsClient) do(ctx context.Context, method, path string, body any) (sffsState, error) {
	var st sffsState
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, rd)
	if err != nil {
		return st, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.key != "" {
		req.Header.Set("Authorization", "Bearer "+c.key)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return st, fmt.Errorf("sffs injoignable : %w", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return st, fmt.Errorf("sffs : statut %d %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	if err := json.Unmarshal(b, &st); err != nil {
		return st, fmt.Errorf("sffs : réponse illisible")
	}
	return st, nil
}

func kindAndID(d *pluginv1.RequestDescriptor) (string, int64, error) {
	if d == nil {
		return "", 0, fmt.Errorf("demande vide")
	}
	id, _ := strconv.ParseInt(d.GetExternalIds()["tmdb"], 10, 64)
	if id <= 0 {
		return "", 0, fmt.Errorf("identifiant TMDB absent : sffs ne range les titres que par TMDB")
	}
	switch d.GetMediaType() {
	case "movie":
		return "movie", id, nil
	case "series", "tv":
		return "series", id, nil
	}
	return "", 0, fmt.Errorf("type %q non pris en charge", d.GetMediaType())
}

func qualities(req []*pluginv1.RequestedQuality) []string {
	var out []string
	for _, q := range req {
		out = append(out, q.GetId())
	}
	if len(out) == 0 {
		out = []string{""}
	}
	return out
}

// Fulfill transmet la demande à sffs (déblocage + recherche Usenet) ; une cible par qualité.
func (s *server) Fulfill(ctx context.Context, req *pluginv1.FulfillRequest) (*pluginv1.FulfillResponse, error) {
	d := req.GetRequest()
	kind, id, err := kindAndID(d)
	if err != nil {
		return &pluginv1.FulfillResponse{Message: err.Error()}, nil
	}
	if len(req.GetConnections()) == 0 {
		return &pluginv1.FulfillResponse{Message: "aucun serveur sffs configuré"}, nil
	}
	conn := req.GetConnections()[0]
	who := d.GetRequesterUsername()
	if who == "" {
		who = d.GetRequesterEmail()
	}
	st, err := clientFor(conn).do(ctx, http.MethodPost, "/api/request", map[string]any{
		"kind": kind, "tmdb": id, "title": d.GetTitle(), "year": d.GetYear(), "requester": who,
	})
	var targets []*pluginv1.FulfillmentTarget
	for _, q := range qualities(req.GetQualities()) {
		t := &pluginv1.FulfillmentTarget{Quality: q, ConnectionId: conn.GetId(), ExternalId: fmt.Sprintf("%s:%d", kind, id)}
		if err != nil {
			t.Status, t.Message = "failed", err.Error()
		} else {
			t.Status, t.ExternalStatus, t.Message = st.Status, st.Status, st.Message
		}
		targets = append(targets, t)
	}
	return &pluginv1.FulfillResponse{Targets: targets}, nil
}

// CheckStatus : disponible (completed) dès que sffs présente des versions, sinon en file (queued).
func (s *server) CheckStatus(ctx context.Context, req *pluginv1.CheckStatusRequest) (*pluginv1.CheckStatusResponse, error) {
	kind, id, err := kindAndID(req.GetRequest())
	if err != nil {
		return &pluginv1.CheckStatusResponse{}, nil
	}
	byID := map[string]*pluginv1.RouterConnection{}
	for _, c := range req.GetConnections() {
		byID[c.GetId()] = c
	}
	var out []*pluginv1.TargetStatus
	for _, t := range req.GetTargets() {
		c, ok := byID[t.GetConnectionId()]
		if !ok {
			continue
		}
		q := url.Values{"kind": {kind}, "tmdb": {strconv.FormatInt(id, 10)}}
		st, err := clientFor(c).do(ctx, http.MethodGet, "/api/request/status?"+q.Encode(), nil)
		if err != nil {
			continue
		}
		out = append(out, &pluginv1.TargetStatus{Quality: t.GetQuality(), ConnectionId: t.GetConnectionId(),
			Status: st.Status, ExternalStatus: st.Status, Message: st.Message})
	}
	return &pluginv1.CheckStatusResponse{Statuses: out}, nil
}

func (s *server) TestConnection(ctx context.Context, req *pluginv1.TestConnectionRequest) (*pluginv1.TestConnectionResponse, error) {
	_, err := clientFor(req.GetConnection()).do(ctx, http.MethodGet, "/api/request/status?kind=movie&tmdb=550", nil)
	if err != nil {
		return &pluginv1.TestConnectionResponse{Ok: false, Message: err.Error()}, nil
	}
	return &pluginv1.TestConnectionResponse{Ok: true, Message: "sffs répond"}, nil
}

func (s *server) ListConfigOptions(context.Context, *pluginv1.ListConfigOptionsRequest) (*pluginv1.ListConfigOptionsResponse, error) {
	return &pluginv1.ListConfigOptionsResponse{}, nil
}

func (s *server) Validate(context.Context, *pluginv1.ValidateRequest) (*pluginv1.ValidateResponse, error) {
	return &pluginv1.ValidateResponse{FieldErrors: map[string]string{}}, nil
}
