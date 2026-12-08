# silo.auth.plex

Plugin Silo `auth_provider.v1` : bouton « Plex » sur la page de connexion. La personne se connecte
sur plex.tv (PIN Plex) ; Silo l'accepte si elle est, pour le compte Plex propriétaire configuré :
le propriétaire lui-même, un utilisateur avec un partage de serveur, un membre du foyer Plex ou un
ami Plex. À la première connexion, le compte Silo est créé (liaison avec création automatique).
Silo revérifie régulièrement : une personne retirée des amis et des partages perd l'accès. Si une
source Plex est illisible, un inconnu est refusé sans que ce soit définitif (« fournisseur indisponible »).

- Réglage : jeton (X-Plex-Token) du compte propriétaire, stocké chiffré par Silo.
- Le jeton Plex de chaque personne est gardé (chiffré) dans l'état de la liaison, pour un futur
  import de son historique Plex.

Construction et installation :

    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=0.1.0" -o plugin .
    # manifest.json : checksum = sha256 du binaire, puis zip manifest.json + plugin (exécutable)
    curl -H "Authorization: Bearer <clé admin Silo>" -F "archive=@silo.auth.plex-0.1.0.zip;type=application/zip" \
      http://<silo>/api/v2/admin/plugins/uploads

Puis : `PUT /api/v2/admin/plugins/installations/<id>/config` (`{"key":"plex","value":{"owner_token":…}}`)
et `PUT …/auth-binding` (`{"capability_id":"plex","enabled":true,"auto_provision":true}`).
