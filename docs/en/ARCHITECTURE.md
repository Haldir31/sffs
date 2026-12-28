# How it works

*Français : [../ARCHITECTURE.md](../ARCHITECTURE.md)*

## Overview

1. **Loading.** At startup, sffs reads the movie and TV sources from StreamFusion's `torrent_items` table
   (read-only). For TV shows, the episode list comes from TMDB, with a disk cache.
2. **Selection.** For each title, sffs keeps the best versions (see below). Each one becomes a virtual file:
   ```
   films/<Title> (<Year>) {tmdb-<id>}/<release> [<hash8>].mkv
   series/<Title> (<Year>) {tmdb-<id>}/Season 01/<Title> - S01E01 - <release> [<hash8>].mkv
   ```
   The file has the right size. Its characteristics (codecs, resolution, HDR, audio tracks) are derived from
   the release name and exposed in the `user.sf.probe` extended attribute.
3. **Scan.** The patched Silo recognises these files and reads `user.sf.probe` instead of analysing the
   video. A full scan therefore downloads nothing.
4. **Playback.** When a client starts playing, Silo "arms" the file (`getxattr user.sf.arm`). sffs then asks
   StreamFusion for the link (`/playback/…`, resolved server side: the client never sees the AllDebrid token)
   and streams the bytes on the fly, with HTTP Range requests.
   Bytes go through 1 MiB blocks kept in memory and shared by every open of the file (ffprobe, ffmpeg,
   ffmpeg restarted on each seek); when arming, sffs reads the head (real size) and the end of the file
   (MKV/MP4 index). Sequential playback is read ahead (`SFFS_READAHEAD_MB`, several parallel requests), a
   seek cancels read-ahead that became useless, a response silent for 15 s is resumed, and a read past the
   real end returns end of file (`stream.go`).
5. **Protection.** A file that is not armed, or opened by a program not listed in `SFFS_ALLOW_COMM`, is
   refused without contacting the debrid service. An `ls`, a thumbnailer or an antivirus never triggers a download.
6. **Substitution.** If the chosen version is not cached at AllDebrid, sffs replaces it with a cached version
   of similar quality: a remux with another remux of the same quality first, otherwise the same quality, then
   the closest one. The `user.sf.served` attribute then gives the hash of the version actually served, and
   Silo analyses that replacement before deciding how to play it. If the original becomes cached again, sffs
   goes back to it.
7. **Updates.** Every minute (`SFFS_WATCH`), sffs looks for sources added or changed in StreamFusion, reloads
   only the affected titles and updates the tree **without unmounting**. It finds rows by their Postgres
   transaction number (`xmin`), not by `updated_at`: torrents received through StreamFusion's sync keep the
   date of their source and would never be seen. StreamFusion's background jobs (TMDB/IMDb matching) rewrite
   tens of thousands of rows without changing their sources, so sffs keeps a fingerprint of each title's
   sources (count and XOR of the `info_hash` hashes, computed by Postgres) and only reloads titles whose
   fingerprint changed. It then asks Silo to scan only the changed folders (`POST /api/v2/scan` with `path`).
   A full reload runs every `SFFS_RELOAD` (24 h) as a safety net.
8. **Silo libraries** (`SFFS_SILO_LIBRARIES=1`, SSDV2 app): as soon as the Silo API key exists, sffs creates
   the **Films** and **Séries** libraries (French metadata, `SFFS_SILO_LIBRARIES_LANG`) if no library already
   contains its folders. Only once: a library that was deleted is not recreated. They are created without
   real-time monitoring (sffs notifies Silo itself; with 160,000 files the kernel event queue overflows) and
   without the NFO metadata provider (there is never a `.nfo` next to the files).
9. **Self-healing.** Every minute, sffs checks its mount; after 3 failures in a row it exits and Docker
   restarts it (startup cleans the dead mount). Every 5 minutes, an sffs library that Silo marked unreachable
   (`dead_root`, typically after an sffs restart during a scan) gets its scan restarted as soon as its folder
   answers. The image has a Docker healthcheck (mount readable).

## Version selection

1. **Discarded:** duplicates (same torrent offered by several indexers), CAM, TS, TC, screener, R5, 3D, and
   disc images (ISO, BDMV, COMPLETE/Full BluRay, BD25/50/66/100, M2TS), which Silo cannot play. For a movie,
   a version whose year is more than one year away from the movie's year is also discarded. Depending on
   the settings: REMUX releases (`SFFS_REMUX=0`), light encodes such as HDLight, 4KLight, mHD (discarded by
   default, `SFFS_LIGHT=1` keeps them), and with `SFFS_CACHED_ONLY=1` versions not seen in cache.
2. **Language first.** Only the best language of `SFFS_LANGS` available for the title is kept. It is detected
   in the name (FRENCH, TRUEFRENCH, VFF, VFQ, VFI, VF2, MULTI…) or in the languages found by StreamFusion.
   With `SFFS_REQUIRE_PREFERRED_HD=1`, a title without any version in a preferred language is not shown.
3. **Ranking:** versions already known to be cached come first (StreamFusion flag or `known-cached.json`),
   then those with the most seeders.
4. **Quotas per quality:** 2160p, 1080p and 720p; SD and unknown quality are excluded when HD exists.
   Movies: `SFFS_PER_QUALITY` (5). Episodes: `SFFS_SERIES_PER_QUALITY` (2).
   **A 4K remux and a 1080p remux are always kept when one exists** in the right language (unless
   `SFFS_REMUX=0`).

## sffs settings

| Variable | Purpose | Default |
|---|---|---|
| `SF_PG_DSN` | StreamFusion Postgres database (read-only) | required |
| `SF_BASE` | StreamFusion URL as seen from the server | required |
| `SF_STREAM_CFG` | Encrypted Stremio config (source list, cache status) | required |
| `SF_PLAYBACK_CFG` | First segment of the `/playback/` URLs (contains the AllDebrid token) | required |
| `SFFS_MOUNT` | Mount point | required |
| `SFFS_ALLOW_COMM` | Programs allowed to read (regex on the process name). Recommended: `^(silo\|ffmpeg\|ffprobe)$` | `.` (all) |
| `SFFS_ALLOW_OTHER` | `1`: mount readable by other users (Silo under another UID, Docker) | `0` |
| `SFFS_ARM_TTL` | How long an arming stays valid | `6h` |
| `SFFS_LANGS` | Preferred languages, in order | `fr` |
| `SFFS_REQUIRE_PREFERRED_HD` | Skip titles without a version in a preferred language | `0` |
| `SFFS_PER_QUALITY` | Versions per quality for a movie (`0` = no limit; language, year and duplicates are still filtered) | `5` |
| `SFFS_TMDB` | Only the listed movies (TMDB IDs, tests) | all |
| `SFFS_SERIES` | Also expose TV shows | `0` |
| `SFFS_SERIES_PER_QUALITY` | Versions per quality and per episode (`0` = no limit) | `2` |
| `SFFS_REMUX` | `0`: discard REMUX releases (and stop always keeping one) | `1` |
| `SFFS_LIGHT` | `1`: keep light encodes (HDLight, 4KLight, UHDLight, mHD, miniHD, "BluRay.Light"…) | `0` |
| `SFFS_ALL_VERSIONS` | `1`: every playable StreamFusion version. No quota, no language filter (`SFFS_LANGS` languages first), no SD/unknown-quality filter, light encodes kept; strict duplicates (same torrent), formats Silo cannot read and year mismatches are still dropped | `0` |
| `SFFS_CACHED_ONLY` | `1`: only versions seen in cache at the debrid service (StreamFusion `availability` column, or torrents already seen cached by sffs); a title without a cached version is not shown. The cache status is part of the watch fingerprint: a version that becomes cached makes its title appear | `0` |
| `SFFS_SERIES_TMDB` | Only the listed shows | all |
| `SFFS_TMDB_KEY` | TMDB API key (required with TV shows) | |
| `SFFS_TMDB_CACHE` | Disk cache of TMDB answers | |
| `SFFS_KNOWN_CACHE` | Sources already seen cached | `$HOME/silo-test/run/known-cached.json` |
| `SFFS_COMMUNITY_CACHE` | `0`: ignore StreamFusion's community cache (`debrid_cache` table, StreamFusion ≥ 1.13.13). Otherwise a version seen cached recently is ranked first, and at playback a version missing from StreamFusion's checked list is played as is instead of being replaced; StreamFusion's verdict wins for what it checked, and an entry disproved at playback is forgotten | `1` |
| `SFFS_COMMUNITY_MAX_AGE` | Maximum age of a community check taken into account | `168h` |
| `SFFS_DEBRID_PROXY` | Proxy for reading from the debrid service, e.g. `socks5://warp:1080` (the same as StreamFusion's): AllDebrid refuses datacenter addresses | none |
| `SFFS_CACHE_MB` | Memory for read blocks, all files together (besides the kept head and end: 20 MiB per file read in the last 10 min) | `512` |
| `SFFS_READAHEAD_MB` | Read-ahead for sequential playback | `32` |
| `SFFS_CONNS` | Concurrent requests per file to the debrid service (one stays free for a seek) | `4` |
| `SFFS_WATCH` | Interval for detecting new content (`0` = off) | `1m` |
| `SFFS_RELOAD` | Full reload (`0` = never) | `24h` |
| `SFFS_SILO_URL`, `SFFS_SILO_KEY` | Silo API for targeted scans (empty = off) | |
| `SFFS_SILO_KEY_FILE` | File holding the Silo key, re-read on each pass (when `SFFS_SILO_KEY` is empty): the key can be created after startup | |
| `SFFS_SILO_LIBRARIES` | `1`: create the Films and Séries libraries in Silo, once (marker: `SFFS_SILO_LIBRARIES_DONE`) | |
| `SFFS_SILO_LIBRARIES_LANG`, `SFFS_SILO_FILMS_NAME`, `SFFS_SILO_SERIES_NAME` | Metadata language and names of the created libraries | `fr`, `Films`, `Séries` |
| `SFFS_SILO_FILMS`, `SFFS_SILO_SERIES` | Folder paths as seen by Silo | `/mnt/sf/films`, `/mnt/sf/series` (SSDV2: `/mnt/sffs/films`, `/mnt/sffs/series`) |
| `SFFS_UI` | Listen address of the web interface, e.g. `127.0.0.1:27462` (empty = no interface) | |
| `SFFS_UI_PASSWORD`, `SFFS_UI_PASSWORD_FILE` | Interface password, or a file holding it. With neither, sffs creates one in `ui-password`, next to `SFFS_KNOWN_CACHE` | |
| `SFFS_UI_HISTORY` | Playback history (30 days, at most 2,000 playbacks) | `play-history.json` next to `SFFS_KNOWN_CACHE` |
| `SFFS_DRY_RUN`, `SFFS_DRY_LIST` | Load without mounting, and list the selected versions | |

The playback service is fixed to AllDebrid (`"service":"AD"` in `playbackURL`, `sffs/main.go`).

## Extended attributes

| Attribute | Contents |
|---|---|
| `user.sf.id` | Internal version ID |
| `user.sf.probe` | JSON characteristics derived from the release name |
| `user.sf.arm` | Read by Silo to allow playback (arming) |
| `user.sf.armed` | Is the file armed? |
| `user.sf.cached` | Is the version (or a replacement) cached at AllDebrid? |
| `user.sf.served` | Hash of the source actually served (replacement included) |

## Silo changes (`silo/patches`)

| Patch | Purpose |
|---|---|
| 0001 | sffs + music build: former patches 0001 to 0025 (details below), reading without a FUSE volume (sffs tree over local HTTP), Deezer music, and the music library from the "music" branch of [javexed/silo-server](https://github.com/javexed/silo-server) |
| 0002 | The "HDR10+ backfill" task recognises sffs files read without a volume |
| 0003 | App access rules and regenerated API contracts |
| 0004 | `can_add` exemption for the Deezer tab |
| 0005 | Music covers read without a volume |
| 0006 | Artist page: the full Deezer discography |
| 0007 | A person's full filmography (missing titles can be requested) and seasons without files |
| 0008 | Filmography display test |
| 0009 | Search on other Silo servers, linked by code and private to each account; access tokens encrypted in the database (`sffs_linked_servers`) |
| 0010 | Title page: "Other servers" button listing their versions |
| 0011 | Person page: titles available on the linked servers |

Behaviours of the first patches, now grouped in 0001:

- Recognise sffs files (`internal/sfvirtual`): characteristics read from `user.sf.probe`, arming before playback
- No probe repair and no "copy-safety" scan on sffs files (they would be downloaded)
- Probe repair only for an armed file, i.e. when it is being played
- Jellyfin compatibility: the version requested in PlaybackInfo is armed (Apple TV, Infuse…)
- An uncached version falls back to another version of the same title
- Analyse the source actually served (`user.sf.served`) when sffs substituted a version; after a failure, no new attempt for one hour
- Estimated bitrate (size and runtime) for the lower version offered in a 4K title's quality menu: without it the Silo Apple TV app rejected the answer (`keyNotFound: bitrateKbps`); the entry is left out when no estimate is possible
- A sffs version that is not cached is refused with the `source_not_cached` reason and a French message ("not available at AllDebrid right now") instead of `source_unreadable` ("empty or damaged file"); falling back to another version is unchanged
- During a scan, a series root is queued for matching only at its first file (instead of once per file, each call re-reading every file of the series); the queue sync at the end of the scan does the rest. Needed with `SFFS_ALL_VERSIONS` (series with tens of thousands of versions)
- An unchanged sffs file (size and date) is no longer rewritten on every scan: its missing duration, only known after first playback, marked it "probe repair" on every pass although it cannot be probed during a scan. Silo's nightly scan no longer reprocesses millions of versions
- The "HDR10+ backfill" task no longer reads the first frame of an sffs file (refused without arming: 335,000 failures, and as many opens, every day): the HDR10+ status comes from `user.sf.probe`

The patches change nothing outside `SILO_SF_ROOT`: other libraries behave as in official Silo. Exceptions: the music library, the filmography, the other servers, and the series queue performance fix, which applies to every series library.

Silo finds the sffs files under `SILO_SF_ROOT`: `/mnt/sffs` with SSDV2 (same paths as the host), `/mnt/sf`
with Compose and Podman.
