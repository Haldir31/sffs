# silo.requests.sffs

Plugin Silo `request_router.v1` : une demande de film ou de série faite dans Silo est transmise à
sffs (`POST /api/request`), qui débloque le titre (mode Alkodiques), le cherche chez ses indexeurs
Usenet et le suit jusqu'à ce qu'il ait des versions (`GET /api/request/status`). Sans Radarr ni
Sonarr ; rien n'est téléchargé avant une lecture.

- Adresse vide : socket Unix de sffs (`SFFS_API_SOCKET`, chemin vu depuis le conteneur Silo, réglable).
- Adresse HTTP : interface web de sffs, clé = mot de passe de l'interface.

Construction et installation :

    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=0.1.0" -o plugin .
    # manifest.json : checksum = sha256 du binaire (hexadécimal), puis zip manifest.json + plugin
    curl -H "Authorization: Bearer <clé admin Silo>" -F "archive=@silo.requests.sffs-0.1.0.zip;type=application/zip" \
      http://<silo>/api/v2/admin/plugins/uploads

Puis, dans Silo, ajouter un serveur de demandes avec ce plugin (films et séries).
