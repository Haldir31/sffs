package main

// Fichiers des Alkodiques : StreamFusion synchronise leur base (alko_integration.files) — des
// fichiers déjà stockés chez AllDebrid, donc toujours lisibles sans téléchargement, rattachés à
// un film ou à un épisode par TMDB, avec leur taille exacte et une analyse ffprobe. sffs les
// présente comme des versions de plus des films et séries qu'il connaît déjà par les torrents.
// Leur clé (infoHash) est alko:<playback_id>, comme dans les listes de sources de StreamFusion ;
// ils se lisent par /playback/<config des listes>/alko/<playback_id>.

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

type alkoRow struct {
	playbackID string
	tmdb       int64
	season     int
	episode    int
	filename   string
	size       int64
	media      string
	synced     time.Time
}

// loadAlko lit les fichiers d'un type (movie ou episode), par TMDB ; ids limite aux titres donnés.
func loadAlko(ctx context.Context, conn *pgx.Conn, kind string, ids []int64) (map[int64][]alkoRow, error) {
	q := `select playback_id::text, tmdb, coalesce(season,0), coalesce(episode,0), filename, filesize,
	             coalesce(media_info,''), synced_at
	        from alko_integration.files where kind = $1`
	args := []any{kind}
	if len(ids) > 0 {
		q += ` and tmdb = any($2)`
		args = append(args, ids)
	}
	rows, err := conn.Query(ctx, q+` order by tmdb, filename, playback_id`, args...)
	if err != nil {
		return nil, fmt.Errorf("Alkodiques : %w", err)
	}
	defer rows.Close()
	out := map[int64][]alkoRow{}
	for rows.Next() {
		var r alkoRow
		var s, e int32
		if err := rows.Scan(&r.playbackID, &r.tmdb, &s, &e, &r.filename, &r.size, &r.media, &r.synced); err != nil {
			return nil, err
		}
		r.season, r.episode = int(s), int(e)
		out[r.tmdb] = append(out[r.tmdb], r)
	}
	return out, rows.Err()
}

type ffprobeOut struct {
	Format struct {
		Duration string `json:"duration"`
		BitRate  string `json:"bit_rate"`
	} `json:"format"`
	Streams []struct {
		CodecName string `json:"codec_name"`
		CodecType string `json:"codec_type"`
		Width     int    `json:"width"`
		Height    int    `json:"height"`
		Channels  int    `json:"channels"`
		PixFmt    string `json:"pix_fmt"`
		Tags      struct {
			Language string `json:"language"`
		} `json:"tags"`
	} `json:"streams"`
}

// Langues ffprobe (ISO 639-2) vers les codes de StreamFusion.
var alkoLangs = map[string]string{"fre": "fr", "fra": "fr", "fr": "fr", "eng": "en", "en": "en",
	"spa": "es", "es": "es", "ger": "de", "deu": "de", "de": "de", "ita": "it", "it": "it"}

var (
	reDV       = regexp.MustCompile(`(?i)\b(dv|dovi|dolby[ ._-]?vision)\b`)
	reHDR10p   = regexp.MustCompile(`(?i)hdr10(\+|plus|p)`)
	reHDR      = regexp.MustCompile(`(?i)\bhdr`)
	reChannels = regexp.MustCompile(`\b[1-7]\.[01]\b`)
)

// alkoProbe décrit le fichier d'après son analyse ffprobe (vidéo, audio, langues) et son nom
// (HDR, que l'analyse gardée par StreamFusion ne détaille pas).
func alkoProbe(r alkoRow, ext string) (probeInfo, []string) {
	pi := probeInfo{Container: strings.TrimPrefix(ext, "."), Release: r.filename, InfoHash: alkoPrefix + r.playbackID, Indexer: "Les alKODIques"}
	if pi.Container == "m4v" {
		pi.Container = "mp4"
	}
	var fp ffprobeOut
	_ = json.Unmarshal([]byte(r.media), &fp)
	pi.Duration, _ = strconv.ParseFloat(fp.Format.Duration, 64)
	if bps, _ := strconv.Atoi(fp.Format.BitRate); bps > 0 {
		pi.Bitrate = bps / 1000
	}
	var langs []string
	seen := map[string]bool{}
	for _, s := range fp.Streams {
		switch s.CodecType {
		case "video":
			if pi.CodecVideo != "" || s.Width == 0 {
				continue // pochette, ou deuxième piste vidéo
			}
			pi.CodecVideo, pi.Width, pi.Height = s.CodecName, s.Width, s.Height
			if strings.Contains(s.PixFmt, "10") {
				pi.BitDepth = 10
			}
		case "audio":
			if pi.CodecAudio == "" {
				pi.CodecAudio = audioCodec(s.CodecName)
				if pi.CodecAudio == "" {
					pi.CodecAudio = s.CodecName
				}
			}
			if s.Channels > pi.Channels {
				pi.Channels = s.Channels
			}
			if l := alkoLangs[strings.ToLower(s.Tags.Language)]; l != "" && !seen[l] {
				seen[l] = true
				langs = append(langs, l)
			}
		}
	}
	if pi.CodecVideo == "" { // pas d'analyse gardée : d'après le nom, comme pour les torrents
		pi.CodecVideo = codecOfName(r.filename)
		if m := resInName.FindString(r.filename); m != "" {
			switch b := bucketOf(m, ""); b {
			case "2160":
				pi.Width, pi.Height = 3840, 2160
			case "1080":
				pi.Width, pi.Height = 1920, 1080
			case "720":
				pi.Width, pi.Height = 1280, 720
			case "480":
				pi.Width, pi.Height = 854, 480
			}
		}
	}
	if pi.CodecAudio == "" {
		pi.CodecAudio = audioCodec(r.filename)
	}
	if pi.Channels == 0 {
		if m := reChannels.FindString(r.filename); m != "" {
			pi.Channels = channelCount(m)
		}
	}
	if len(langs) == 0 {
		for _, l := range []string{"fr", "en"} {
			if langPatterns[l].MatchString(r.filename) {
				langs = append(langs, l)
			}
		}
	}
	switch {
	case pi.Width >= 3200 || pi.Height >= 1800:
		pi.Resolution = "2160p"
	case pi.Width >= 1800 || pi.Height >= 1000:
		pi.Resolution = "1080p"
	case pi.Width >= 1200 || pi.Height >= 700:
		pi.Resolution = "720p"
	case pi.Width > 0:
		pi.Resolution = "480p"
	}
	if reDV.MatchString(r.filename) {
		pi.DolbyVision, pi.HDR = true, true
	}
	if reHDR10p.MatchString(r.filename) {
		pi.HDR10Plus, pi.HDR = true, true
	}
	if reHDR.MatchString(r.filename) {
		pi.HDR = true
	}
	if pi.HDR && pi.BitDepth == 0 {
		pi.BitDepth = 10
	}
	pi.Languages = langs
	return pi, langs
}

// alkoVersion construit la version d'un fichier des Alkodiques (nil s'il est écarté comme les
// torrents : CAM, image disque, REMUX ou encodage léger refusés par les réglages).
func alkoVersion(cfg config, r alkoRow, mediaType string) *version {
	if r.playbackID == "" || r.size <= 0 || unplayable(r.filename, "") || excludedByChoice(cfg, r.filename, "") {
		return nil
	}
	ext := strings.ToLower(pathExt(r.filename))
	if !videoExt[ext] {
		ext = ".mkv"
	}
	pi, langs := alkoProbe(r, ext)
	probe, _ := json.Marshal(pi)
	v := &version{
		id:         "alko-" + r.playbackID,
		size:       uint64(r.size),
		mtime:      r.synced,
		infoHash:   alkoPrefix + r.playbackID,
		probeJSON:  probe,
		mediaType:  mediaType,
		season:     r.season,
		episode:    r.episode,
		sizeExact:  true,
		bucket:     bucketOf(pi.Resolution, r.filename),
		langScore:  langScore(cfg.langs, r.filename, langs),
		available:  true, // stocké chez AllDebrid
		remux:      isRemux(r.filename, ""),
		releaseKey: strings.ToLower(r.filename) + fmt.Sprintf("|%d", r.size/(100<<20)),
	}
	v.name = versionFileName(r.filename, "alko"+strings.ReplaceAll(r.playbackID, "-", ""))
	return v
}

// sameFile : un torrent déjà présenté donne exactement ce fichier (même taille, à l'octet).
func sameFile(vs []*version, size int64) bool {
	for _, v := range vs {
		if v.sizeExact && int64(v.size) == size {
			return true
		}
	}
	return false
}

func isAlko(v *version) bool { return strings.HasPrefix(v.infoHash, alkoPrefix) }

func pathExt(name string) string {
	if i := strings.LastIndexByte(name, '.'); i >= 0 && !strings.ContainsAny(name[i:], "/ ") {
		return name[i:]
	}
	return ""
}

// short8 : début d'une clé de source pour les journaux.
func short8(h string) string {
	if len(h) > 8 {
		return h[:8]
	}
	return h
}

// mergeSameFile ne garde qu'une version par fichier : des torrents différents qui donnent un
// fichier de même taille exacte sont le même fichier (republication sur plusieurs trackers).
// La première, la mieux classée par la sélection, est présentée ; les autres deviennent ses
// jumeaux, essayés à la lecture si elle n'est pas en cache (cached).
func mergeSameFile(vs []*version) []*version {
	first := map[uint64]*version{}
	out := vs[:0]
	for _, v := range vs {
		if !v.sizeExact || v.size == 0 || isAlko(v) {
			out = append(out, v)
			continue
		}
		if keep, ok := first[v.size]; ok {
			if v.infoHash != keep.infoHash {
				keep.twins = append(keep.twins, v.infoHash)
			}
			continue
		}
		first[v.size] = v
		out = append(out, v)
	}
	return out
}

// attachAlkoSpares donne aux versions des Alkodiques présentées les fichiers des Alkodiques
// que la sélection a écartés (quota par qualité, 720p) : des remplaçants déjà stockés chez
// AllDebrid, essayés avant StreamFusion et Usenet (useAlkoSpare). Une version Usenet reçoit
// tous les fichiers des Alkodiques du titre, pour le cas où son NZB est refusé.
func attachAlkoSpares(all, shown []*version) {
	in := map[*version]bool{}
	for _, v := range shown {
		in[v] = true
	}
	var spares, alko []*version
	for _, v := range all {
		if !isAlko(v) {
			continue
		}
		alko = append(alko, v)
		if !in[v] {
			spares = append(spares, v)
		}
	}
	for _, v := range shown {
		switch {
		case isAlko(v):
			v.spares = spares
		case isUsenet(v):
			v.spares = alko
		}
	}
}

// useAlkoSpare sert à la place de v (fichier des Alkodiques mis de côté) un autre fichier des
// Alkodiques du même titre : même qualité d'abord (puis les voisines), langue préférée, même
// codec. Appelé sous r.mu. false s'il n'y en a aucun de disponible.
func (r *resolver) useAlkoSpare(v *version) bool {
	if v.sub != nil {
		if !strings.HasPrefix(v.sub.hash, alkoPrefix) {
			return false // une autre remplaçante est déjà servie : on n'en change pas
		}
		if t, ok := r.alkoDown[v.sub.hash]; !ok || time.Since(t) > alkoDownTTL {
			stats.playStatus(v.id, "substitution", v.sub.file, v.sub.bucket, v.sub.hash)
			return true
		}
	}
	orig := codecOfVersion(v)
	for _, b := range fallbackBuckets[v.bucket] {
		var best *version
		for _, s := range v.spares {
			if s.bucket != b {
				continue
			}
			if t, ok := r.alkoDown[s.infoHash]; ok && time.Since(t) <= alkoDownTTL {
				continue
			}
			if best == nil || s.langScore < best.langScore ||
				(s.langScore == best.langScore && substituteRank(orig, s.name) < substituteRank(orig, best.name)) {
				best = s
			}
		}
		if best == nil {
			continue
		}
		src := &streamSrc{hash: best.infoHash, instant: true, bucket: best.bucket, file: best.name, remux: best.remux,
			size: int64(best.size), path: "/playback/" + r.cfg.streamCfg + "/alko/" + strings.TrimPrefix(best.infoHash, alkoPrefix)}
		v.sub = src
		v.sizeExact = false // taille réelle apprise à l'armement
		delete(r.cache, v.id)
		log.Printf("substitution %s %q -> réserve Alkodiques %q (%s)", v.id, v.name, best.name, best.bucket)
		stats.playStatus(v.id, "substitution", best.name, best.bucket, best.infoHash)
		return true
	}
	return false
}
