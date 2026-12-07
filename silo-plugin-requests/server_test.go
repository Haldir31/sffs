package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"path/filepath"
	"testing"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/protobuf/types/known/structpb"
)

func fakeSffs(t *testing.T) (string, *map[string]any) {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "sffs.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]any{}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/request", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		_ = json.NewEncoder(w).Encode(sffsState{Status: "queued", Message: "Recherche en cours", Key: "movie:550"})
	})
	mux.HandleFunc("GET /api/request/status", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(sffsState{Status: "completed", Versions: 7, Message: "Disponible : 7 fichiers"})
	})
	srv := &http.Server{Handler: mux}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	return sock, &got
}

func TestFulfillAndStatus(t *testing.T) {
	sock, got := fakeSffs(t)
	cfg, _ := structpb.NewStruct(map[string]any{"socket_path": sock})
	conn := &pluginv1.RouterConnection{Id: "c1", Config: cfg}
	d := &pluginv1.RequestDescriptor{MediaType: "movie", Title: "Fight Club", Year: 1999, ExternalIds: map[string]string{"tmdb": "550"}, RequesterUsername: "zaco"}
	s := &server{}
	resp, err := s.Fulfill(context.Background(), &pluginv1.FulfillRequest{Request: d, Connections: []*pluginv1.RouterConnection{conn},
		Qualities: []*pluginv1.RequestedQuality{{Id: "hd"}, {Id: "4k", Is4K: true}}})
	if err != nil || len(resp.GetTargets()) != 2 || resp.GetTargets()[0].GetStatus() != "queued" || resp.GetTargets()[0].GetExternalId() != "movie:550" {
		t.Fatalf("Fulfill : %v %+v", err, resp)
	}
	if (*got)["tmdb"] != float64(550) || (*got)["kind"] != "movie" || (*got)["requester"] != "zaco" {
		t.Fatalf("demande transmise : %+v", *got)
	}
	st, err := s.CheckStatus(context.Background(), &pluginv1.CheckStatusRequest{Request: d, Connections: []*pluginv1.RouterConnection{conn},
		Targets: []*pluginv1.TargetRef{{Quality: "hd", ConnectionId: "c1", ExternalId: "movie:550"}}})
	if err != nil || len(st.GetStatuses()) != 1 || st.GetStatuses()[0].GetStatus() != "completed" {
		t.Fatalf("CheckStatus : %v %+v", err, st)
	}
	tc, _ := s.TestConnection(context.Background(), &pluginv1.TestConnectionRequest{Connection: conn})
	if !tc.GetOk() {
		t.Fatalf("TestConnection : %+v", tc)
	}
}

func TestNoTMDB(t *testing.T) {
	resp, _ := (&server{}).Fulfill(context.Background(), &pluginv1.FulfillRequest{Request: &pluginv1.RequestDescriptor{MediaType: "movie"}})
	if resp.GetMessage() == "" || len(resp.GetTargets()) != 0 {
		t.Fatalf("%+v", resp)
	}
}
