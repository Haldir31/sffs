# Fonctionnement

*English: [en/ARCHITECTURE.md](en/ARCHITECTURE.md)*

## Vue d'ensemble

1. **Chargement.** Au démarrage, sffs lit les sources de films et de séries dans la table `torrent_items`
   de StreamFusion (lecture seule). Pour les séries, la liste des épisodes vient de TMDB, avec un cache disque.
2. **Sélection.** Pour chaque titre, sffs garde les meilleures versions (voir plus bas). Chacune devient un
   fichier virtuel :
   ```
   films/<Titre> (<Année>) {tmdb-<id>}/<release> [<hash8>].mkv
   series/<Titre> (<Année>) {tmdb-<id>}/Season 01/<Titre> - S01E01 - <release> [<hash8>].mkv
   ```
   Le fichier a la bonne taille. Ses caractéristiques (codecs, résolution, HDR, pistes audio) sont déduites
   du nom de la version et exposées en attribut étendu `user.sf.probe`.
3. **Scan.** Silo, modifié, reconnaît ces fichiers et lit `user.sf.probe` au lieu d'analyser la vidéo.
   Un scan complet ne télécharge donc rien.
4. **Lecture.** Quand un client lance une lecture, Silo « arme » le fichier (`getxattr user.sf.arm`).
   sffs demande alors le lien à StreamFusion (`/playback/…`, résolu côté serveur : le client ne voit jamais
   le token AllDebrid) et transmet les octets à la volée, avec des requêtes HTTP Range.
   Les octets passent par des blocs de 1 Mio gardés en mémoire et partagés par toutes les ouvertures du
   fichier (ffprobe, ffmpeg, ffmpeg relancé à chaque saut) ; à l'armement, sffs lit l'en-tête (taille
   réelle) et la fin du fichier (index MKV/MP4). Une lecture suivie est lue d'avance (`SFFS_READAHEAD_MB`,
   plusieurs requêtes en parallèle), un saut annule l'avance devenue inutile, une réponse muette 15 s est
   reprise, et une lecture au-delà de la vraie fin rend la fin du fichier (`stream.go`).
5. **Protection.** Un fichier non armé, ou ouvert par un autre programme que ceux de `SFFS_ALLOW_COMM`,
   est refusé sans contacter le débrideur. Un `ls`, une vignette ou un antivirus ne déclenchent aucun téléchargement.
6. **Substitution.** Si la version choisie n'est pas en cache chez AllDebrid, sffs la remplace par une version
   en cache de qualité proche : une remux par une autre remux de même qualité d'abord, sinon même qualité,
   puis la plus proche. L'attribut `user.sf.served` donne alors le hash de la version réellement servie, et
   Silo analyse cette remplaçante avant de choisir comment lire. Si les Alkodiques ont exactement le même
   fichier (même taille), il est choisi en premier. Une remplaçante encore en cache reste servie ; sffs ne
   revient à l'original que lorsqu'elle n'est plus en cache (changer de source en pleine lecture arrêterait
   le lecteur).
6 bis. **Alkodiques.** StreamFusion synchronise la base des Alkodiques (`alko_integration.files`) : des
   fichiers déjà stockés chez AllDebrid, rattachés à un film ou un épisode par TMDB, avec leur taille exacte
   et une analyse ffprobe. sffs les ajoute comme versions des films et séries déjà connus (sauf un fichier
   identique à un torrent présenté), toujours « en cache », lus par `/playback/<config des listes>/alko/<id>`.
   Leur clé (`user.sf.served`) est `alko:<id>`. Ni le scan de Silo ni sffs ne contactent AllDebrid pour eux
   avant une lecture.
6 ter. **Usenet** (`SFFS_USENET=1`, `usenet.go`). Sur le modèle de la veille d'Ether, sffs tient une base
   « tampon » de releases Usenet (nom, taille, langues, TMDB/IMDb) lue chez les indexeurs Newznab :
   veille toutes les `poll_minutes` jusqu'à la dernière release vue, quelques pages anciennes par jour,
   recherche par identifiant quand un titre est débloqué et recherche texte depuis Silo (5 premiers titres
   débloqués). Aucun NZB n'est récupéré pour remplir la base. Les releases deviennent des versions des
   films et épisodes (packs de saison compris), mêlées aux torrents dans la sélection, avec au moins une
   version Usenet par qualité quand il en existe une ; un titre connu seulement par Usenet obtient son
   dossier (masqué en mode Alkodiques tant qu'il n'est pas débloqué, sauf `show_usenet_titles`).
   **À l'armement seulement**, sffs récupère le NZB, le confie à InfiniDysk (API SABnzbd, catégorie dédiée
   que Radarr et Sonarr ignorent), attend la tâche terminée puis lit le fichier par le WebDAV d'InfiniDysk.
   La taille annoncée (release moins ~5 % de parité) est corrigée à l'armement et retenue. Budgets
   quotidiens par indexeur (requêtes, NZB), plafond de NZB sur 10 minutes ; une release dont le NZB ou
   l'import échoue est retenue comme morte (`user.sf.cached` = 0, Silo passe à une autre version).
   Réglages et secrets dans `SFFS_USENET_CONFIG` (0600), base dans `SFFS_USENET_STATE` (0600, les liens
   des NZB portent un jeton). Exemple : `docs/usenet.example.json`. `show_usenet_titles` : nouveautés présentées d'office (voir « Demandes de Silo »).
7. **Mises à jour.** Chaque minute (`SFFS_WATCH`), sffs cherche les sources ajoutées ou modifiées dans
   StreamFusion, recharge seulement les titres concernés et met à jour l'arborescence **sans démonter**. Il
   repère les lignes par leur numéro de transaction Postgres (`xmin`), pas par `updated_at` : les torrents
   reçus par la synchronisation de StreamFusion gardent la date de leur source et ne seraient jamais vus.
   Les tâches de fond de StreamFusion (correspondance TMDB/IMDb) réécrivent des dizaines de milliers de
   lignes sans en changer les sources : sffs garde donc une empreinte des sources de chaque titre (nombre et
   XOR des hachages des `info_hash`, calculés par Postgres) et ne recharge que les titres dont l'empreinte change.
   Il demande ensuite à Silo un scan limité aux dossiers modifiés (`POST /api/v2/scan` avec `path`).
   Un rechargement complet a lieu toutes les `SFFS_RELOAD` (24 h) par sécurité.
8. **Bibliothèques Silo** (`SFFS_SILO_LIBRARIES=1`, application SSDV2) : dès que la clé d'API Silo existe,
   sffs crée les bibliothèques **Films** et **Séries** (métadonnées en français, `SFFS_SILO_LIBRARIES_LANG`)
   si aucune ne contient déjà ses dossiers. Une seule fois : une bibliothèque supprimée n'est pas recréée.
   Elles sont créées sans surveillance en temps réel (sffs prévient Silo lui-même ; sur 160 000 fichiers la
   file d'événements du noyau déborde) et sans le fournisseur de métadonnées NFO (aucun `.nfo` à côté des fichiers).
9. **Auto-réparation.** Chaque minute, sffs vérifie son montage ; après 3 échecs de suite, il s'arrête et
   Docker le relance (le démarrage nettoie le montage mort). Toutes les 5 minutes, une bibliothèque sffs que
   Silo a marquée injoignable (`dead_root`, typiquement après un redémarrage de sffs pendant un scan) voit son
   scan relancé dès que son dossier répond. L'image a un *healthcheck* Docker (montage lisible).

## Sélection des versions

1. **Écartés :** doublons (même torrent proposé par plusieurs indexeurs), CAM, TS, TC, screener, R5, 3D, et
   images disque (ISO, BDMV, COMPLETE/Full BluRay, BD25/50/66/100, M2TS), que Silo ne sait pas lire.
   Selon les réglages : les REMUX (`SFFS_REMUX=0`), les encodages légers HDLight, 4KLight, mHD… (écartés par
   défaut, `SFFS_LIGHT=1` pour les garder), et avec `SFFS_CACHED_ONLY=1` les versions qui ne sont pas vues en cache.
   Pour un film, une version dont l'année s'écarte de plus d'un an de celle du film est aussi écartée.
2. **Langue d'abord.** Seule la meilleure langue de `SFFS_LANGS` présente pour ce titre est gardée. Elle est
   détectée dans le nom (FRENCH, TRUEFRENCH, VFF, VFQ, VFI, VF2, MULTI…) ou dans les langues relevées par
   StreamFusion. Avec `SFFS_REQUIRE_PREFERRED_HD=1`, un titre sans aucune version dans une langue préférée
   n'apparaît pas.
3. **Classement :** les versions déjà connues en cache passent d'abord (drapeau StreamFusion ou
   `known-cached.json`), puis celles qui ont le plus de seeders.
4. **Quotas par qualité :** 2160p, 1080p et 720p ; le SD et la qualité inconnue sont exclus s'il existe du HD.
   Films : `SFFS_PER_QUALITY` (5). Épisodes : `SFFS_SERIES_PER_QUALITY` (2).
   **Une remux 4K et une remux 1080p sont toujours gardées s'il en existe une** dans la bonne langue
   (sauf avec `SFFS_REMUX=0`).

## Réglages de sffs

| Variable | Rôle | Défaut |
|---|---|---|
| `SF_PG_DSN` | Base Postgres de StreamFusion (lecture seule) | obligatoire |
| `SF_BASE` | URL de StreamFusion vue du serveur | obligatoire |
| `SF_STREAM_CFG` | Config Stremio chiffrée (liste des sources, état du cache) | obligatoire |
| `SF_PLAYBACK_CFG` | 1er segment des URL `/playback/` (contient le token AllDebrid) | obligatoire |
| `SFFS_MOUNT` | Point de montage | obligatoire |
| `SFFS_ALLOW_COMM` | Programmes autorisés à lire (regex sur le nom du processus). Valeur conseillée : `^(silo\|ffmpeg\|ffprobe)$` | `.` (tous) |
| `SFFS_ALLOW_OTHER` | `1` : montage lisible par les autres utilisateurs (Silo sous un autre UID, Docker) | `0` |
| `SFFS_ARM_TTL` | Durée de validité d'un armement | `6h` |
| `SFFS_LANGS` | Langues préférées, dans l'ordre | `fr` |
| `SFFS_REQUIRE_PREFERRED_HD` | Ignorer les titres sans version dans une langue préférée | `0` |
| `SFFS_PER_QUALITY` | Versions par qualité pour un film (`0` = pas de limite ; langue, année et doublons restent filtrés) | `5` |
| `SFFS_TMDB` | Limiter aux films listés (IDs TMDB, tests) | tous |
| `SFFS_SERIES` | Exposer aussi les séries | `0` |
| `SFFS_USENET` | `1` : releases Usenet des indexeurs, NZB pris à la lecture et lu par InfiniDysk | `0` |
| `SFFS_USENET_CONFIG` | Réglages Usenet (indexeurs, budgets, InfiniDysk), fichier 0600. `"disabled": true` sur un indexeur le coupe : plus aucune requête vers lui, ses releases non lues ne sont plus présentées, ses références sont gardées. Se gèrent aussi dans l'interface (onglet Usenet), sans redémarrer. `"kind": "rss"` : flux RSS de NZB, seulement lu (jamais cherché) ; sans identifiant TMDB, le titre est reconnu par le nom de la release (titre identique et année), sinon la release est écartée ; torrents ignorés | `<données>/usenet.json` |
| `SFFS_USENET_STATE` | Base des références Usenet et des releases confiées à InfiniDysk | `<données>/usenet-state.json` |
| `SFFS_SERIES_PER_QUALITY` | Versions par qualité et par épisode (`0` = pas de limite) | `2` |
| `SFFS_REMUX` | `0` : écarter les REMUX (et ne plus en garder d'office) | `1` |
| `SFFS_LIGHT` | `1` : garder les encodages légers (HDLight, 4KLight, UHDLight, mHD, miniHD, « BluRay.Light »…) | `0` |
| `SFFS_ALL_VERSIONS` | `1` : toutes les versions lisibles de StreamFusion. Ni quota, ni filtre de langue (langues de `SFFS_LANGS` en tête), ni filtre SD/qualité inconnue, ni écart des encodages légers ; restent écartés les doublons stricts (même torrent), les formats illisibles par Silo et les erreurs d'année | `0` |
| `SFFS_CACHED_ONLY` | `1` : seulement les versions vues en cache chez le débrideur (colonne `availability` de StreamFusion, ou torrents déjà vus en cache par sffs) ; un titre sans version en cache n'apparaît pas. L'état du cache entre dans l'empreinte de la surveillance : une version qui passe en cache fait apparaître son titre | `0` |
| `SFFS_SERIES_TMDB` | Limiter aux séries listées | toutes |
| `SFFS_TMDB_KEY` | Clé API TMDB (obligatoire avec les séries) | |
| `SFFS_TMDB_CACHE` | Cache disque des réponses TMDB | |
| `SFFS_KNOWN_CACHE` | Sources déjà vues en cache | `$HOME/silo-test/run/known-cached.json` |
| `SFFS_COMMUNITY_CACHE` | `0` : ignorer le cache communautaire de StreamFusion (table `debrid_cache`, StreamFusion ≥ 1.13.13). Sinon : une version vue en cache récemment passe en tête de la sélection, et au lancement une version absente de la liste vérifiée par StreamFusion est jouée telle quelle au lieu d'être remplacée ; le verdict de StreamFusion prime pour ce qu'il a vérifié, et une entrée démentie à la lecture est oubliée | `1` |
| `SFFS_COMMUNITY_MAX_AGE` | Âge maximal d'une vérification communautaire prise en compte | `168h` |
| `SFFS_DEBRID_PROXY` | Proxy des lectures chez le débrideur, ex. `socks5://warp:1080` (le même que StreamFusion) : AllDebrid refuse les adresses de datacenter | aucun |
| `SFFS_CACHE_MB` | Mémoire des blocs lus, tous fichiers confondus (hors en-tête et fin gardés : 20 Mio par fichier lu depuis moins de 10 min) | `512` |
| `SFFS_READAHEAD_MB` | Lecture d'avance d'une lecture suivie | `32` |
| `SFFS_CONNS` | Requêtes simultanées par fichier chez le débrideur (une reste libre pour un saut) | `4` |
| `SFFS_WATCH` | Intervalle de détection des nouveautés (`0` = désactivé) | `1m` |
| `SFFS_RELOAD` | Rechargement complet (`0` = jamais) | `24h` |
| `SFFS_SILO_URL`, `SFFS_SILO_KEY` | API Silo pour les scans ciblés (vide = désactivé) | |
| `SFFS_SILO_KEY_FILE` | Fichier de la clé Silo, relu à chaque passage (si `SFFS_SILO_KEY` est vide) : la clé peut être créée après le démarrage | |
| `SFFS_SILO_LIBRARIES` | `1` : créer les bibliothèques Films et Séries dans Silo, une seule fois (repère : `SFFS_SILO_LIBRARIES_DONE`) | |
| `SFFS_SILO_LIBRARIES_LANG`, `SFFS_SILO_FILMS_NAME`, `SFFS_SILO_SERIES_NAME` | Langue des métadonnées et noms des bibliothèques créées | `fr`, `Films`, `Séries` |
| `SFFS_SILO_FILMS`, `SFFS_SILO_SERIES` | Chemins des dossiers vus par Silo | `/mnt/sf/films`, `/mnt/sf/series` (SSDV2 : `/mnt/sffs/films`, `/mnt/sffs/series`) |
| `SFFS_UI` | Adresse d'écoute de l'interface web, ex. `127.0.0.1:27462` (vide = pas d'interface) | |
| `SFFS_UI_PASSWORD`, `SFFS_UI_PASSWORD_FILE` | Mot de passe de l'interface, ou fichier qui le contient. Sans l'un ni l'autre, sffs en crée un dans `ui-password`, à côté de `SFFS_KNOWN_CACHE` | |
| `SFFS_UI_HISTORY` | Historique des lectures (30 jours, 2 000 lectures au plus) | `play-history.json` à côté de `SFFS_KNOWN_CACHE` |
| `SFFS_DRY_RUN`, `SFFS_DRY_LIST` | Charger sans monter, et lister les versions retenues | |

Le service de lecture est fixé sur AllDebrid (`"service":"AD"` dans `playbackURL`, `sffs/main.go`).

## Attributs étendus

| Attribut | Contenu |
|---|---|
| `user.sf.id` | Identifiant interne de la version |
| `user.sf.probe` | Caractéristiques JSON déduites du nom de la version |
| `user.sf.arm` | Lu par Silo pour autoriser la lecture (armement) |
| `user.sf.armed` | Le fichier est-il armé ? |
| `user.sf.cached` | La version (ou une remplaçante) est-elle en cache chez AllDebrid ? |
| `user.sf.served` | Hash de la source réellement servie (remplaçante comprise) |

## Modifications de Silo (`silo/patches`)

| Patch | Rôle |
|---|---|
| 0001 | Version sffs + musique : anciens patchs 0001 à 0025 (détail ci-dessous), lecture sans volume FUSE (arborescence sffs lue par HTTP local), musique Deezer et bibliothèque musicale de la branche « music » de [javexed/silo-server](https://github.com/javexed/silo-server) |
| 0002 | La tâche « HDR10+ backfill » reconnaît les fichiers sffs lus sans volume |
| 0003 | Règles d'accès des applications et contrats d'API régénérés |
| 0004 | Exemption `can_add` de l'onglet Deezer |
| 0005 | Pochettes de musique lues sans volume |
| 0006 | Page d'un artiste : toute sa discographie Deezer |
| 0007 | Filmographie complète d'une personne (titres absents à demander) et saisons sans fichier |
| 0008 | Test d'affichage de la filmographie |
| 0009 | Recherche sur d'autres serveurs Silo, reliés par code et propres à chaque compte ; accès chiffrés en base (table `sffs_linked_servers`) |
| 0010 | Fiche d'un titre : bouton « Autres serveurs » avec leurs versions |
| 0011 | Page d'une personne : titres présents sur les autres serveurs reliés |

Comportements des premiers patchs, regroupés dans 0001 :

- Reconnaissance des fichiers sffs (`internal/sfvirtual`) : caractéristiques lues dans `user.sf.probe`, armement avant lecture
- Pas de réparation d'analyse ni de scan « copy-safety » sur les fichiers sffs (ils seraient téléchargés)
- Réparation de l'analyse seulement pour un fichier armé, donc au moment d'une lecture
- Compatibilité Jellyfin : la version demandée dans PlaybackInfo est armée (Apple TV, Infuse…)
- Une version hors cache bascule sur une autre version du même titre
- Analyse de la source réellement servie (`user.sf.served`) quand sffs a substitué une version ; après un échec, pas de nouvel essai pendant une heure
- Débit estimé (taille et durée) pour la version plus basse proposée dans le menu des qualités d'une 4K : sans lui, l'application Silo Apple TV rejetait la réponse (`keyNotFound: bitrateKbps`) ; entrée omise si l'estimation est impossible
- Une version sffs hors cache est refusée avec le code `source_not_cached` et un message en français (« pas disponible chez AllDebrid pour le moment ») au lieu de `source_unreadable` (« fichier vide ou endommagé ») ; le repli sur une autre version ne change pas
- Pendant un scan, une racine de série n'est mise en file de rattachement qu'au premier de ses fichiers (au lieu d'une fois par fichier, chaque appel relisant tous les fichiers de la série) ; la synchronisation de la file en fin de scan fait le reste. Indispensable avec `SFFS_ALL_VERSIONS` (séries de dizaines de milliers de versions)
- Un fichier sffs inchangé (taille et date) n'est plus réécrit à chaque scan : l'absence de durée, connue seulement après la première lecture, le faisait marquer « analyse à réparer » à chaque passage, alors qu'il ne peut pas être analysé au scan. Le scan nocturne de Silo ne retraite plus les millions de versions
- La tâche « HDR10+ backfill » ne lit plus la première image d'un fichier sffs (refusée faute d'armement : 335 000 échecs, et autant d'ouvertures, chaque jour) : l'état HDR10+ vient de `user.sf.probe`

Les patchs ne changent rien hors de `SILO_SF_ROOT` : les autres bibliothèques se comportent comme dans Silo officiel. Exceptions : la bibliothèque musicale, la filmographie, les autres serveurs, et le correctif de performance de la file des séries, qui s'applique à toutes les bibliothèques de séries.

Silo trouve les fichiers sffs sous `SILO_SF_ROOT` : `/mnt/sffs` avec SSDV2 (mêmes chemins que l'hôte), `/mnt/sf` avec Compose et Podman.

## Demandes de Silo (`requests.go`, `silo-plugin-requests/`)

Le plugin `silo.requests.sffs` transmet chaque demande à sffs par sa socket (`POST /api/request`) :
le titre est débloqué, cherché chez les indexeurs Usenet et suivi (`SFFS_REQUESTS_FILE`). Il est
« disponible » dès que le catalogue lui présente des versions ; sinon sffs le cherche de nouveau
toutes les 6 heures (20 titres au plus par passage). Avec `show_usenet_titles`, les nouveautés vues
par la veille Usenet sont présentées d'office (débloquées pour de bon), comme la veille d'Ether ouvre
un titre récent dès qu'une release correspond ; le rattrapage et les recherches ne débloquent rien.
L'interface web montre les compteurs Usenet (références, budgets du jour, veille, NZB récupérés,
recherches) et la liste des demandes.
