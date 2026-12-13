package main

// Diagnostic mémoire et CPU (net/http/pprof), désactivé par défaut : SFFS_PPROF=127.0.0.1:<port>.
// Refusé sur une adresse non locale : les profils exposent noms de fichiers et jetons en mémoire.

import (
	"log"
	"net"
	"net/http"
	"net/http/pprof"
	"os"
	"strings"
)

func startPprof() {
	addr := strings.TrimSpace(os.Getenv("SFFS_PPROF"))
	if addr == "" {
		return
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil || !(host == "127.0.0.1" || host == "::1" || host == "localhost") {
		log.Printf("pprof : adresse %q refusée (127.0.0.1:<port> seulement)", addr)
		return
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	go func() {
		log.Printf("pprof sur http://%s/debug/pprof/", addr)
		if err := http.ListenAndServe(addr, mux); err != nil {
			log.Printf("pprof : %v", err)
		}
	}()
}
