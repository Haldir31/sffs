// Command silo-plugin-plex implémente auth_provider.v1 : connexion et
// inscription à Silo avec un compte Plex, réservées au propriétaire du compte
// Plex configuré, aux utilisateurs avec qui il partage un serveur, à son foyer
// Plex et à ses amis Plex.
package main

import (
	"context"
	_ "embed"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/runtime"
)

var version string

//go:embed manifest.json
var manifestJSON []byte

func main() {
	p := newProvider()
	runtime.ServeManifestWithOptions(manifestJSON, version,
		runtime.CapabilityServers{AuthProvider: p},
		runtime.WithAuthProviderChecks(p),
		runtime.WithConfigure(func(_ context.Context, entries []*pluginv1.ConfigEntry) error {
			p.apply(entries)
			return nil
		}))
}
