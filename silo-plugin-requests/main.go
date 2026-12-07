// Command silo-plugin-requests implémente request_router.v1 pour sffs : un titre demandé dans
// Silo est débloqué et cherché par sffs (StreamFusion, indexeurs Usenet), sans Radarr ni Sonarr.
package main

import (
	_ "embed"

	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/runtime"
)

var version string

//go:embed manifest.json
var manifestJSON []byte

func main() {
	runtime.ServeManifest(manifestJSON, version, runtime.CapabilityServers{
		RequestRouter: &server{},
	})
}
