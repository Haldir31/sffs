"use strict";

// Interface de sffs : tableau de bord, lectures et configuration (lecture seule).

const $ = (id) => document.getElementById(id);
const esc = (s) => String(s ?? "").replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[c]));
const nf = new Intl.NumberFormat("fr-FR");
const num = (n) => nf.format(n || 0);
const plural = (n, w) => `${num(n)} ${w}${n > 1 ? "s" : ""}`;

const STATUS = {
  cache: ["En cache", "ok"],
  substitution: ["Remplacée", "accent"],
  community: ["Communautaire", "info"],
  uncached: ["Hors cache", "bad"],
  denied: ["Démentie", "warn"],
  list_error: ["Erreur StreamFusion", "bad"],
  no_imdb: ["Non vérifiable", "bad"],
  "": ["Sans verdict", ""],
};

// Origine d'une version : Usenet (indexeur), Alkodiques ou StreamFusion (AllDebrid).
const SOURCE = { usenet: ["Usenet", "info"], alko: ["Alkodiques", "accent"], ad: ["AllDebrid", ""] };
function sourceBadge(src, ix) {
  if (!src) return "";
  const [label, cls] = SOURCE[src] || [src, ""];
  return badge(src === "usenet" && ix ? `${label} · ${ix}` : label, cls);
}
// Source réellement lue : celle de la remplaçante si la version a été remplacée.
const playSource = (p) => (p.status === "substitution" && p.served_source ? p.served_source : p.source);

let tab = "dashboard";
let timer = null;
let plays = [];
let configLoaded = false;
const openPasses = new Set(); // passages de surveillance dépliés
let changes = [];

const STATE = { nouveau: ["Nouveau", "ok"], "modifié": ["Modifié", "accent"], "retiré": ["Retiré", "bad"] };

// Titre lisible d'un dossier sffs : sans l'identifiant TMDB.
const dirTitle = (d) => (d || "").replace(/\s*\{tmdb-\d+\}$/, "");
const tmdbLink = (c) => {
  const m = (c.dir || "").match(/\{tmdb-(\d+)\}$/);
  return m ? `https://www.themoviedb.org/${c.kind === "film" ? "movie" : "tv"}/${m[1]}` : "";
};

function titleList(ts) {
  return `<ul class="titles">${ts.map((c) => {
    const [label, cls] = STATE[c.state] || [c.state, ""];
    return `<li>${badge(label, cls)} <span class="muted small">${esc(c.kind)}</span> <span class="title">${esc(dirTitle(c.dir))}</span>
      <span class="muted small">${c.added ? "+" + num(c.added) : ""}${c.added && c.removed ? " / " : ""}${c.removed ? "−" + num(c.removed) : ""} fichier${c.added + c.removed > 1 ? "s" : ""}</span></li>`;
  }).join("")}</ul>`;
}

// ---------------------------------------------------------------- catalogue

let catTimer = null;
let catCurrent = null; // {kind, tmdb, season}

const tmdbOf = (dir) => +(((dir || "").match(/\{tmdb-(\d+)\}/) || [])[1] || 0);

async function searchCatalog() {
  const q = $("cat-search").value.trim();
  const el = $("cat-results");
  if (q.length < 2) { el.innerHTML = `<li class="muted small">Au moins 2 lettres.</li>`; return; }
  try {
    const hits = await api(`/api/catalog/search?q=${encodeURIComponent(q)}&kind=${encodeURIComponent($("cat-kind").value)}`);
    el.innerHTML = hits.length ? hits.map((h) => `<li><button class="cat-hit${catCurrent && catCurrent.tmdb === h.tmdb && catCurrent.kind === h.kind ? " active" : ""}" data-kind="${esc(h.kind)}" data-tmdb="${h.tmdb}">
        <span class="title">${esc(dirTitle(h.dir))}</span><span class="muted small">${esc(h.kind)} · ${plural(h.files, "fichier")}</span></button></li>`).join("")
      : `<li class="muted small">Aucun titre trouvé dans sffs.</li>`;
  } catch (e) {
    if (e.message !== "auth") el.innerHTML = `<li class="error small">${esc(e.message)}</li>`;
  }
}

const CH = { 8: "7.1", 7: "6.1", 6: "5.1", 2: "2.0", 1: "1.0" };

function fileRow(f) {
  const p = f.probe || {};
  const hdr = [p.dolby_vision && "DV", p.hdr10_plus && "HDR10+", p.hdr && !p.dolby_vision && !p.hdr10_plus && "HDR"].filter(Boolean);
  const video = [(p.codec_video || "").toUpperCase(), ...hdr, p.bit_depth ? p.bit_depth + " bits" : ""].filter(Boolean).join(" · ");
  const audio = [(p.codec_audio || "").toUpperCase(), CH[p.channels] || (p.channels ? p.channels + " can." : "")].filter(Boolean).join(" ");
  const cache = [f.known && badge("vu en cache", "ok"), f.community && badge("communauté", "info"), f.served && `<span title="${esc(f.served)}">${badge("remplacée", "accent")}</span>`].filter(Boolean).join(" ") || `<span class="muted">inconnu</span>`;
  const q = f.bucket === "unknown" ? "?" : f.bucket + "p";
  return `<tr><td class="file-name">${esc(f.name)}<div class="muted small">${esc(p.quality || "")}${p.quality ? " · " : ""}<span title="info_hash">${esc((f.hash || "").slice(0, 8))}</span> · ajouté ${esc(dayFmt.format(new Date(f.added)))}</div></td>
    <td>${badge(q, f.bucket === "2160" ? "accent" : "")}${f.remux ? " " + badge("REMUX", "info") : ""}</td>
    <td class="small">${esc(video || "–")}</td><td class="small">${esc(audio || "–")}</td>
    <td class="small">${esc((p.languages || []).join(", ") || "–")}</td>
    <td class="num">${f.size_exact ? "" : "~"}${bytes(f.size)}</td><td class="small">${esc(p.indexer || "–")}</td>
    <td class="num">${num(f.seeders)}</td><td>${cache}</td></tr>`;
}

async function openTitle(kind, tmdb, season) {
  catCurrent = { kind, tmdb, season };
  $("cat-empty").hidden = true;
  $("cat-detail").hidden = false;
  $("cat-files").innerHTML = `<tr><td colspan="9" class="empty">Chargement…</td></tr>`;
  let t;
  try {
    t = await api(`/api/catalog/title?kind=${encodeURIComponent(kind)}&tmdb=${tmdb}${season !== undefined ? "&season=" + season : ""}`);
  } catch (e) {
    if (e.message !== "auth") $("cat-files").innerHTML = `<tr><td colspan="9" class="empty">${esc(e.message)}</td></tr>`;
    return;
  }
  catCurrent.season = t.season;
  $("cat-name").textContent = dirTitle(t.dir);
  const link = `https://www.themoviedb.org/${kind === "film" ? "movie" : "tv"}/${t.tmdb}`;
  const total = kind === "film" ? t.files.length : Object.values(t.counts || {}).reduce((a, b) => a + b, 0);
  $("cat-meta").innerHTML = `${esc(kind)} · ${plural(total, "fichier")} · <a class="ext" href="${esc(link)}" target="_blank" rel="noopener noreferrer">TMDB</a>` +
    (t.imdb ? ` · <a class="ext" href="https://www.imdb.com/title/${esc(t.imdb)}/" target="_blank" rel="noopener noreferrer">IMDb</a>` : ` · <span class="error">sans IMDb (non vérifiable)</span>`);
  $("cat-seasons").innerHTML = kind === "série" ? t.seasons.map((s) =>
    `<button role="tab" aria-selected="${s === t.season}" data-season="${s}">${s === 0 ? "Spéciaux" : "Saison " + s} <span class="muted small">${num(t.counts[s])}</span></button>`).join("") : "";
  let rows = "", ep = null;
  for (const f of t.files) {
    if (kind === "série" && f.episode !== ep) {
      ep = f.episode;
      const n = t.files.filter((x) => x.episode === ep).length;
      rows += `<tr class="ep-head"><td colspan="9">Épisode ${ep} <span class="muted small">· ${plural(n, "version")}</span></td></tr>`;
    }
    rows += fileRow(f);
  }
  $("cat-files").innerHTML = rows || `<tr><td colspan="9" class="empty">Aucun fichier</td></tr>`;
  for (const b of document.querySelectorAll(".cat-hit")) b.classList.toggle("active", +b.dataset.tmdb === tmdb && b.dataset.kind === kind);
}

// Ouvre un titre du catalogue depuis un autre onglet (lectures, nouveautés).
function gotoTitle(kind, dir) {
  const id = tmdbOf(dir);
  if (!id) return;
  selectTab("catalog");
  $("cat-search").value = dirTitle(dir);
  searchCatalog();
  openTitle(kind, id);
}

async function loadChanges() {
  changes = await api("/api/changes?limit=3000");
  renderChanges();
}

function renderChanges() {
  const q = $("chg-search").value.trim().toLowerCase();
  const st = $("chg-state").value, kind = $("chg-kind").value;
  const days = +$("chg-period").value;
  const rows = changes.filter((c) => serverNow - new Date(c.at) < days * 86400e3 &&
    (!st || c.state === st) && (!kind || c.kind === kind) && (!q || c.dir.toLowerCase().includes(q)));
  const count = (f) => rows.filter(f).length;
  $("chg-tiles").innerHTML = [
    tile("Titres touchés", num(rows.length), days === 1 ? "sur 24 heures" : `sur ${days} jours`),
    tile("Nouveaux titres", num(count((c) => c.state === "nouveau")), `${plural(count((c) => c.state === "nouveau" && c.kind === "film"), "film")} · ${plural(count((c) => c.state === "nouveau" && c.kind === "série"), "série")}`),
    tile("Fichiers ajoutés", num(rows.reduce((a, c) => a + c.added, 0)), "nouvelles versions ou épisodes"),
    tile("Fichiers retirés", num(rows.reduce((a, c) => a + c.removed, 0)), `${plural(count((c) => c.state === "retiré"), "titre")} disparu${count((c) => c.state === "retiré") > 1 ? "s" : ""}`),
  ].join("");
  $("changes").innerHTML = rows.length ? rows.slice(0, 1000).map((c) => {
    const [label, cls] = STATE[c.state] || [c.state, ""];
    const link = tmdbLink(c);
    return `<tr><td class="when">${esc(when(c.at))}</td>
      <td><button class="linkish title" data-goto-kind="${esc(c.kind)}" data-goto-dir="${esc(c.dir)}">${esc(dirTitle(c.dir))}</button>${link ? ` <a class="ext small" href="${esc(link)}" target="_blank" rel="noopener noreferrer">TMDB</a>` : ""}</td>
      <td class="muted">${esc(c.kind)}</td><td>${badge(label, cls)}</td>
      <td class="num">${c.added ? "+" + num(c.added) : "–"}</td><td class="num">${c.removed ? "−" + num(c.removed) : "–"}</td></tr>`;
  }).join("") : `<tr><td colspan="6" class="empty">${changes.length ? "Aucun titre pour ces filtres" : "Aucun changement enregistré depuis la mise en service de cet historique"}</td></tr>`;
}
let serverNow = Date.now(); // heure de sffs (les lectures sont datées par lui)
const lastBytes = new Map(); // id -> {bytes, t} : débit entre deux actualisations
const rates = new Map();     // id -> octets/s

// Lecture en cours : des données lues dans la dernière minute.
const isLive = (p, now) => p.last_read && now - new Date(p.last_read) < 60e3;

function trackRates() {
  for (const p of plays) {
    if (!isLive(p, serverNow)) { lastBytes.delete(p.id); rates.delete(p.id); continue; }
    const prev = lastBytes.get(p.id);
    if (prev && serverNow > prev.t && p.bytes >= prev.bytes) rates.set(p.id, ((p.bytes - prev.bytes) * 1000) / (serverNow - prev.t));
    lastBytes.set(p.id, { bytes: p.bytes, t: serverNow });
  }
}

const METHOD = { direct: "lecture directe", directplay: "lecture directe", directstream: "flux direct", transcode: "transcodage", remux: "remux" };

// Qui lit : application et utilisateur selon Silo, puis processus qui ouvre le fichier.
function whoLine(p) {
  const parts = [];
  if (p.client) {
    if (p.client.app) parts.push(`<b>${esc(p.client.app)}</b>`);
    if (p.client.user) parts.push(esc(p.client.user));
    const m = p.client.play_method;
    if (m) parts.push(esc((METHOD[m.toLowerCase().replace(/[^a-z]/g, "")] || m) + (p.client.resolution ? " " + p.client.resolution : "")));
  }
  if (p.process) parts.push(`<span title="pid ${esc(p.pid)}${p.opens > 1 ? " · " + esc(p.opens) + " ouvertures" : ""}">FUSE · ${esc(p.process)}</span>`);
  return parts.length ? `<div class="who small">${parts.join(" · ")}</div>` : "";
}

function progress(p) {
  if (!p.size || !p.position) return "";
  const pct = Math.min(100, Math.round((p.position / p.size) * 100));
  return `<span class="pos"><progress max="100" value="${pct}"></progress> ${pct} %</span>`;
}

function stalls(p) {
  return p.stalls ? `<span class="warn-text">${num(p.stalls)} · ${ms(p.stall_ms)}</span>` : "0";
}

function renderLive() {
  const live = plays.filter((p) => isLive(p, serverNow));
  $("live").hidden = !live.length;
  $("live-list").innerHTML = live.map((p) => {
    const t = titleOf(p.path);
    const [label, cls] = STATUS[p.status || ""] || [p.status, ""];
    const rate = rates.get(p.id);
    const version = p.status === "substitution" && p.served ? p.served : t.file;
    return `<div class="live-row">
      <div class="live-main"><div class="title">${esc(t.title)}</div><div class="file">${esc(version)}</div>${whoLine(p)}</div>
      <div class="live-meta">${sourceBadge(playSource(p), p.status === "substitution" && p.served_source ? p.served_indexer : p.indexer)} ${badge(label, cls)}
        ${progress(p)}
        <span><b>${rate !== undefined ? bytes(rate) + "/s" : "…"}</b> <span class="muted">débit</span></span>
        <span><b>${ms(p.first_byte_ms)}</b> <span class="muted">1er octet</span></span>
        <span><b>${stalls(p)}</b> <span class="muted">blocages</span></span>
        <span><b>${bytes(p.bytes)}</b> <span class="muted">lus</span></span>
        <span class="muted">depuis ${esc(timeFmt.format(new Date(p.at)))}</span></div></div>`;
  }).join("");
}

// ---------------------------------------------------------------- formats

function bytes(n) {
  if (!n) return "0 o";
  const u = ["o", "Ko", "Mo", "Go", "To"];
  let i = 0;
  while (n >= 1024 && i < u.length - 1) { n /= 1024; i++; }
  return (n >= 100 || i === 0 ? Math.round(n) : n.toFixed(1)).toString().replace(".", ",") + " " + u[i];
}

function ms(n) {
  if (!n) return "–";
  if (n < 1000) return n + " ms";
  if (n < 60000) return (n / 1000).toFixed(1).replace(".", ",") + " s";
  const m = Math.floor(n / 60000), s = Math.round((n % 60000) / 1000);
  return m + " min" + (s ? " " + s + " s" : "");
}

function since(t, now) {
  if (!t) return "jamais";
  const d = Math.max(0, (now - new Date(t)) / 1000);
  if (d < 60) return "à l'instant";
  if (d < 3600) return "il y a " + Math.floor(d / 60) + " min";
  if (d < 86400) return "il y a " + Math.floor(d / 3600) + " h " + String(Math.floor((d % 3600) / 60)).padStart(2, "0");
  return "il y a " + Math.floor(d / 86400) + " j";
}

function uptime(t, now) {
  const d = Math.max(0, (now - new Date(t)) / 1000);
  const j = Math.floor(d / 86400), h = Math.floor((d % 86400) / 3600), m = Math.floor((d % 3600) / 60);
  return (j ? j + " j " : "") + (j || h ? h + " h " : "") + m + " min";
}

const timeFmt = new Intl.DateTimeFormat("fr-FR", { hour: "2-digit", minute: "2-digit" });
const dayFmt = new Intl.DateTimeFormat("fr-FR", { day: "numeric", month: "short", hour: "2-digit", minute: "2-digit" });
function when(t) {
  const d = new Date(t);
  return new Date().toDateString() === d.toDateString() ? timeFmt.format(d) : dayFmt.format(d);
}

function kv(el, rows) {
  el.innerHTML = rows.filter(Boolean).map(([k, v]) => `<dt>${esc(k)}</dt><dd>${v}</dd>`).join("");
}

function badge(text, cls) {
  return `<span class="badge ${cls || ""}">${esc(text)}</span>`;
}

function tile(label, value, sub) {
  return `<div class="tile"><div class="label">${esc(label)}</div><div class="value">${value}</div>${sub ? `<div class="sub">${sub}</div>` : ""}</div>`;
}

// Titre lisible tiré du chemin : dossier du film ou de la série, avec l'épisode.
function titleOf(path) {
  const parts = (path || "").split("/");
  const dir = (parts[1] || path || "").replace(/\s*\{tmdb-\d+\}$/, "");
  const file = parts[parts.length - 1] || "";
  const ep = parts[0] === "series" ? (file.match(/S\d{2}E\d{2,3}/i) || [""])[0] : "";
  return { title: dir + (ep ? " · " + ep.toUpperCase() : ""), file, series: parts[0] === "series" };
}

// ---------------------------------------------------------------- API

async function api(path, opts) {
  const r = await fetch(path, { credentials: "same-origin", ...opts });
  if (r.status === 401) { showLogin(); throw new Error("auth"); }
  if (!r.ok) throw new Error(await r.text());
  return r.status === 204 ? null : r.json();
}

// ---------------------------------------------------------------- tableau de bord

function renderStatus(s) {
  const now = new Date(s.now);
  renderLive();
  const c = s.counters, rt = s.runtime, cat = s.catalog;
  const ph = $("phase");
  ph.textContent = s.phase === "monté" ? "En service" : "Chargement du catalogue…";
  ph.className = "badge " + (s.phase === "monté" ? "ok" : "warn");

  const day = plays.filter((p) => now - new Date(p.at) < 86400e3);
  const ok = day.filter((p) => ["cache", "substitution", "community"].includes(p.status)).length;
  const bytesDay = day.reduce((a, p) => a + (p.bytes || 0), 0);

  const liveN = plays.filter((p) => isLive(p, now)).length;
  $("tiles").innerHTML = [
    tile("En cours", num(liveN), liveN ? "lecture" + (liveN > 1 ? "s" : "") + " en cours" : "aucune lecture"),
    tile("Fichiers exposés", num(cat.files), `${num(cat.movie_dirs)} films · ${num(cat.show_dirs)} séries`),
    tile("Lectures (24 h)", num(day.length), day.length ? `${Math.round((ok / day.length) * 100)} % lancées sans téléchargement` : "aucune"),
    tile("Données lues (24 h)", bytes(bytesDay), `${bytes(c.bytes_read)} depuis le démarrage`),
    tile("Scans Silo en attente", num(s.silo.pending), s.silo.enabled ? `${num(s.silo.requested)} demandés` : "Silo non configuré"),
    tile("Mémoire", bytes(rt.rss), rt.gomemlimit ? `plafond Go ${esc(rt.gomemlimit)}` : "sans plafond Go"),
    tile("Processeur", (rt.cpu_percent || 0).toFixed(0) + " %", `${rt.gomaxprocs} cœurs autorisés`),
  ].join("");

  const L = cat.load, R = cat.reload;
  kv($("catalog"), [
    ["Films", `${num(L.movies)} <span class="muted">· ${num(L.movie_versions)} versions</span>`],
    L.shows ? ["Séries", `${num(L.shows)} <span class="muted">· ${num(L.episodes)} épisodes</span>`] : null,
    L.shows ? ["Versions d'épisodes", num(L.episode_versions)] : null,
    ["Chargement complet", L.at ? `${since(L.at, now)} <span class="muted">· ${ms(L.ms)}</span>` : "en cours…"],
    ["Rechargement automatique", cat.reload_every === "désactivé" ? "désactivé" : "toutes les " + esc(cat.reload_every)],
    R.at ? ["Dernier rechargement", R.error ? badge("échec", "bad") + " " + esc(R.error) : `+${num(R.added)} / −${num(R.removed)} fichiers <span class="muted">· ${since(R.at, now)}</span>`] : null,
    ["Montage", `<span class="cfg-value">${esc(s.mount)}</span>`],
  ]);

  const avgRes = c.resolves ? Math.round(c.resolve_ms_sum / c.resolves) : 0;
  const avgList = c.list_fetches ? Math.round(c.list_ms_sum / c.list_fetches) : 0;
  const cm = s.community;
  kv($("cache"), [
    ["Lectures depuis le démarrage", num(c.plays)],
    ["En cache telles quelles", num(c.cached)],
    ["Remplacées par une version en cache", num(c.substituted)],
    ["Lues grâce au cache communautaire", num(c.community)],
    ["Hors cache (non lancées)", c.uncached ? `<span class="badge bad">${num(c.uncached)}</span>` : "0"],
    ["Démenties à la lecture", num(c.denied)],
    ["Listes StreamFusion consultées", `${num(c.list_fetches)} <span class="muted">· ${ms(avgList)} en moyenne${c.list_errors ? " · " + num(c.list_errors) + " erreurs" : ""}</span>`],
    ["Liens AllDebrid obtenus", `${num(c.resolves)} <span class="muted">· ${ms(avgRes)} en moyenne, ${ms(c.resolve_ms_max)} au pire</span>`],
    ["Erreurs de lecture", c.read_errors ? badge(num(c.read_errors), "bad") : "0"],
    ["Titres déjà vus en cache", num(s.known_titles)],
    ["Cache communautaire", !cm.enabled ? "désactivé" : cm.failed ? badge("indisponible", "bad") :
      `${num(cm.size)} torrents <span class="muted">· ${since(cm.loaded, now)}</span>`],
    ["Fichiers armés en ce moment", num(s.armed)],
  ]);

  const w = s.watch;
  $("watch-summary").textContent = w.every === "désactivé" ? "désactivé" :
    `toutes les ${w.every} · dernier passage ${since(w.last, now)} · ${num(w.runs)} passages`;
  const passes = [...w.passes].reverse();
  $("passes").innerHTML = passes.length ? passes.slice(0, 15).map((p) => {
    const open = openPasses.has(p.at), has = p.titles && p.titles.length;
    const detail = has && open ? `<tr class="pass-detail"><td colspan="8">${titleList(p.titles)}${p.dirs > p.titles.length ? `<div class="muted small">… et ${num(p.dirs - p.titles.length)} autres titres (onglet Nouveautés)</div>` : ""}</td></tr>` : "";
    return `<tr class="${has ? "expandable" : ""}" ${has ? `data-pass="${esc(p.at)}" tabindex="0" aria-expanded="${open}"` : ""}>
      <td class="when">${has ? `<span class="chev" aria-hidden="true">${open ? "▾" : "▸"}</span>` : ""}${esc(when(p.at))}</td><td>${esc(p.mode || "ciblé")}</td>
      <td class="num">${num(p.changed)}<span class="muted"> / ${num(p.touched)}</span></td>
      <td class="num">${num(p.movies)}</td><td class="num">${num(p.shows)}</td>
      <td class="num">${p.added ? "+" + num(p.added) : "–"}</td><td class="num">${p.removed ? "−" + num(p.removed) : "–"}</td>
      <td class="num">${ms(p.ms)}</td></tr>${detail}`;
  }).join("")
    : `<tr><td colspan="8" class="empty">Aucun changement depuis le démarrage</td></tr>`;
  if (w.error) $("passes").insertAdjacentHTML("afterbegin", `<tr><td colspan="8">${badge("erreur", "bad")} ${esc(w.error)}</td></tr>`);
  drawChart(w.passes);

  const si = s.silo;
  kv($("silo"), si.enabled ? [
    ["Scans ciblés demandés", num(si.requested)],
    ["En attente", num(si.pending)],
    ["Limite de requêtes atteinte", num(si.rate_limited) + " fois"],
    ["Dossiers refusés par Silo", si.refused ? badge(num(si.refused), "warn") : "0"],
    ["Demandes en échec", si.failed ? badge(num(si.failed), "bad") : "0"],
    ["Dernière demande", since(si.last_at, now)],
    si.last_error ? ["Dernière erreur", `<span class="error">${esc(si.last_error)}</span>`] : null,
  ] : [["État", "Silo non configuré (SFFS_SILO_URL / SFFS_SILO_KEY)"]]);

  kv($("runtime"), [
    ["Mémoire résidente", bytes(rt.rss)],
    ["Tas Go utilisé / réservé", `${bytes(rt.heap_inuse)} / ${bytes(rt.heap_sys)}`],
    ["Plafond du ramasse-miettes", esc(rt.gomemlimit || "aucun")],
    ["Processeur", `${(rt.cpu_percent || 0).toFixed(1).replace(".", ",")} % <span class="muted">· ${num(Math.round(rt.cpu_seconds))} s au total</span>`],
    ["Cœurs autorisés (GOMAXPROCS)", num(rt.gomaxprocs)],
    ["Threads · goroutines", `${num(rt.threads)} · ${num(rt.goroutines)}`],
    ["Ramasse-miettes", num(rt.gc_count) + " passages"],
    ["Démarré", `${uptime(s.started, now)} <span class="muted">· ${esc(dayFmt.format(new Date(s.started)))}</span>`],
  ]);

  const ref = [...s.refused].reverse();
  $("refused").innerHTML = ref.length ? ref.slice(0, 20).map((r) => `<tr><td class="when">${esc(when(r.at))}</td>
      <td class="file">${esc(r.what)}</td><td>${esc(r.reason)}</td></tr>`).join("")
    : `<tr><td colspan="3" class="empty">Aucun refus depuis le démarrage</td></tr>`;

  $("foot").textContent = `sffs ${s.version} · ${rt.go_version || ""} · actualisé à ${timeFmt.format(now)}`;
}

// ---------------------------------------------------------------- Usenet et demandes

function pollCell(p, now) {
  if (!p || !p.at) return `<span class="muted">pas encore</span>`;
  const r = p.error ? badge("erreur", "bad") + ` <span class="small">${esc(p.error)}</span>` : (p.fresh ? `+${num(p.fresh)}` : "à jour");
  return `${esc(since(p.at, now))} · ${r}`;
}

function renderUsenet(d, now) {
  const u = d.usenet;
  $("usenet-card").hidden = !u.enabled;
  if (u.enabled) {
    $("usenet-summary").textContent = `veille toutes les ${u.poll_minutes} min`;
    kv($("usenet"), [
      ["Références", `${num(u.refs)} <span class="muted">· ${num(u.movies)} films, ${num(u.shows)} séries</span>`],
      ["Releases confiées à InfiniDysk", num(u.jobs)],
      ["Releases mortes", u.dead ? badge(num(u.dead), "warn") : "0"],
      ["Recherches texte du jour", `${num(u.searches_today)} / ${num(u.searches_limit)}`],
      ["Nouveautés présentées d'office", u.show_titles ? badge("oui", "ok") : "non (débloquées à la demande)"],
    ]);
    $("usenet-indexers").innerHTML = (u.indexers || []).map((ix) => `<tr><td>${esc(ix.name)}</td>
      <td class="num">${num(ix.refs)}</td><td class="num">${num(ix.requests)} / ${num(ix.requests_limit)}</td>
      <td class="num">${num(ix.grabs)} / ${num(ix.grabs_limit)}</td>
      <td>${pollCell(ix.movies, now)}</td><td>${pollCell(ix.shows, now)}</td><td class="small">${esc(ix.backfill || "–")}</td></tr>`).join("");
    const ev = [...(u.events || [])].reverse();
    $("usenet-events").innerHTML = ev.length ? ev.map((e) => `<tr><td class="when">${esc(when(e.at))}</td>
      <td class="file">${esc(e.what)}</td><td>${esc(e.indexer || "")}</td>
      <td>${badge(e.ok ? "prêt" : "échec", e.ok ? "ok" : "bad")} ${e.ok ? "" : esc(e.result)}</td><td class="num">${ms(e.ms)}</td></tr>`).join("")
      : `<tr><td colspan="5" class="empty">Aucun NZB récupéré depuis le démarrage</td></tr>`;
    const se = [...(u.recent_searches || [])].reverse();
    $("usenet-searches").innerHTML = se.length ? se.map((e) => `<tr><td class="when">${esc(when(e.at))}</td>
      <td>${esc(e.what)}</td><td>${esc(e.result)}</td></tr>`).join("")
      : `<tr><td colspan="3" class="empty">Aucune recherche depuis le démarrage</td></tr>`;
  }
  const rq = d.requests || [];
  $("requests").innerHTML = rq.length ? rq.slice(0, 50).map((r) => `<tr><td class="when">${esc(when(r.at))}</td>
    <td>${esc(r.title || (r.kind === "series" ? "série " : "film ") + r.tmdb)}${r.year ? ` <span class="muted">(${r.year})</span>` : ""}
      <span class="muted small">· ${r.kind === "series" ? "série" : "film"} ${r.tmdb}</span></td>
    <td>${esc(r.requester || "")}</td>
    <td>${r.status === "completed" ? badge("disponible", "ok") : badge("en recherche", "warn")}</td>
    <td class="num">${num(r.versions)}</td><td class="num">${num(r.searches || 0)}</td>
    <td>${r.last_search ? esc(since(r.last_search, now)) : "–"}</td></tr>`).join("")
    : `<tr><td colspan="7" class="empty">Aucune demande</td></tr>`;
}

// Barres des fichiers ajoutés (haut) et retirés (bas) par passage de surveillance.
function drawChart(passes) {
  const el = $("watch-chart");
  const ps = passes.filter((p) => p.added || p.removed).slice(-60);
  if (!ps.length) { el.innerHTML = ""; el.hidden = true; return; }
  el.hidden = false;
  const W = 600, H = 70, mid = 46, n = 60, bw = W / n;
  const maxA = Math.max(1, ...ps.map((p) => p.added)), maxR = Math.max(1, ...ps.map((p) => p.removed));
  const off = n - ps.length;
  let bars = "";
  ps.forEach((p, i) => {
    const x = (off + i) * bw + 1, w = Math.max(1, bw - 2);
    const ha = Math.max(p.added ? 1.5 : 0, (p.added / maxA) * (mid - 2));
    const hr = Math.max(p.removed ? 1.5 : 0, (p.removed / maxR) * (H - mid - 4));
    const label = `${when(p.at)} : +${p.added} / −${p.removed}`;
    bars += `<g><title>${esc(label)}</title><rect class="add" x="${x}" y="${mid - ha}" width="${w}" height="${ha}" rx="1"/>` +
      `<rect class="rem" x="${x}" y="${mid + 1}" width="${w}" height="${hr}" rx="1"/></g>`;
  });
  el.innerHTML = `<svg viewBox="0 0 ${W} ${H}" preserveAspectRatio="none" role="img"><line class="axis" x1="0" x2="${W}" y1="${mid + 0.5}" y2="${mid + 0.5}"/>${bars}</svg>`;
}

// ---------------------------------------------------------------- lectures

function renderPlays() {
  const q = $("play-search").value.trim().toLowerCase();
  const f = $("play-filter").value;
  const days = +$("play-period").value;
  const sf = $("play-source").value;
  const now = serverNow;
  const rows = plays.filter((p) => now - new Date(p.at) < days * 86400e3 &&
    (!f || p.status === f) && (!sf || playSource(p) === sf) && (!q || p.path.toLowerCase().includes(q)));
  const bySrc = { usenet: 0, alko: 0, ad: 0 };
  for (const p of rows) if (playSource(p) in bySrc) bySrc[playSource(p)]++;

  const ok = rows.filter((p) => ["cache", "substitution", "community"].includes(p.status)).length;
  const sub = rows.filter((p) => p.status === "substitution").length;
  const res = rows.filter((p) => p.resolve_ms).map((p) => p.resolve_ms).sort((a, b) => a - b);
  const med = res.length ? res[Math.floor(res.length / 2)] : 0;
  $("play-tiles").innerHTML = [
    tile("Lectures", num(rows.length), days === 1 ? "sur 24 heures" : `sur ${days} jours`),
    tile("Lancées sans téléchargement", rows.length ? Math.round((ok / rows.length) * 100) + " %" : "–", `${num(ok)} sur ${num(rows.length)}`),
    tile("Remplacées", num(sub), "par une version en cache"),
    tile("Par source", `${num(bySrc.usenet)} · ${num(bySrc.alko)} · ${num(bySrc.ad)}`, "Usenet · Alkodiques · AllDebrid"),
    tile("Délai médian du lien", ms(med), "réponse d'AllDebrid"),
    tile("Données lues", bytes(rows.reduce((a, p) => a + (p.bytes || 0), 0)), ""),
  ].join("");

  $("plays").innerHTML = rows.length ? rows.slice(0, 500).map((p) => {
    const t = titleOf(p.path);
    const [label, cls] = STATUS[p.status || ""] || [p.status, ""];
    const served = p.status === "substitution" && p.served
      ? `<div class="file">${esc(p.served)}</div>${p.served_source ? sourceBadge(p.served_source, p.served_indexer) + " " : ""}${p.bucket ? `<span class="muted small">${esc(p.bucket === "unknown" ? "qualité inconnue" : p.bucket + "p")}</span>` : ""}`
      : `<span class="muted">${["uncached", "no_imdb", "", "list_error"].includes(p.status || "") ? "–" : "originale"}</span>`;
    const err = p.errors ? `<div class="error small">${num(p.errors)} erreur(s) : ${esc(p.last_error)}</div>` : "";
    return `<tr><td class="when">${esc(when(p.at))}</td>
      <td><button class="linkish title" data-goto-kind="${t.series ? "série" : "film"}" data-goto-dir="${esc((p.path || "").split("/")[1] || "")}">${esc(t.title)}</button><div class="file">${esc(t.file)}</div>${whoLine(p)}${err}</td>
      <td>${sourceBadge(p.source, p.indexer)}</td><td>${badge(label, cls)}${isLive(p, serverNow) ? " " + badge("En cours", "ok") : ""}</td><td>${served}</td>
      <td class="num">${progress(p) || "–"}</td><td class="num">${ms(p.resolve_ms)}</td><td class="num">${ms(p.first_byte_ms)}</td>
      <td class="num">${p.process ? stalls(p) : "–"}</td><td class="num">${p.bytes ? bytes(p.bytes) : "–"}</td></tr>`;
  }).join("") : `<tr><td colspan="10" class="empty">Aucune lecture sur cette période</td></tr>`;
}

// ---------------------------------------------------------------- configuration

async function loadConfig() {
  const entries = await api("/api/config");
  const groups = new Map();
  for (const e of entries) {
    if (!groups.has(e.group)) groups.set(e.group, []);
    groups.get(e.group).push(e);
  }
  $("config").innerHTML = [...groups].map(([g, es]) => `<article class="card cfg-group"><h2>${esc(g)}</h2>
    <div class="table-wrap"><table><thead><tr><th>Réglage</th><th>Valeur</th><th>Description</th></tr></thead><tbody>
    ${es.map((e) => `<tr><td class="cfg-name">${esc(e.name)}</td>
      <td class="cfg-value ${e.set ? "" : "default"}">${e.value === "" ? "<span class=\"muted\">(vide)</span>" : esc(e.value)}${e.set ? "" : ` <span class="muted small">par défaut</span>`}</td>
      <td class="muted">${esc(e.desc)}</td></tr>`).join("")}
    </tbody></table></div></article>`).join("");
  configLoaded = true;
}

// ---------------------------------------------------------------- boucle

async function refresh() {
  clearTimeout(timer);
  try {
    const [s, p, un] = await Promise.all([api("/api/status"), api("/api/plays?limit=2000"), api("/api/usenet").catch(() => null)]);
    plays = p;
    serverNow = new Date(s.now).getTime();
    trackRates();
    $("stale").hidden = true;
    renderStatus(s);
    if (un) renderUsenet(un, new Date(s.now));
    if (tab === "plays") renderPlays();
    if (tab === "changes") await loadChanges();
  } catch (e) {
    if (e.message === "auth") return;
    $("stale").hidden = false;
  }
  timer = setTimeout(refresh, document.hidden ? 30000 : 5000);
}

function selectTab(name) {
  tab = name;
  for (const b of document.querySelectorAll(".tabs button")) b.setAttribute("aria-selected", b.dataset.tab === name);
  for (const s of document.querySelectorAll(".tab")) s.hidden = s.id !== "tab-" + name;
  try { localStorage.setItem("sffs-tab", name); } catch (_) { /* stockage indisponible */ }
  if (name === "plays") renderPlays();
  if (name === "config" && !configLoaded) loadConfig().catch(() => {});
  if (name === "changes") loadChanges().catch(() => {});
}

function showLogin() {
  clearTimeout(timer);
  $("app").hidden = true;
  $("login").hidden = false;
  $("password").focus();
}

function showApp() {
  $("login").hidden = true;
  $("app").hidden = false;
  let saved = "dashboard";
  try { saved = localStorage.getItem("sffs-tab") || saved; } catch (_) { /* stockage indisponible */ }
  selectTab(["dashboard", "plays", "changes", "catalog", "config"].includes(saved) ? saved : "dashboard");
  refresh();
}

document.addEventListener("DOMContentLoaded", async () => {
  $("login-form").addEventListener("submit", async (ev) => {
    ev.preventDefault();
    $("login-error").textContent = "";
    const r = await fetch("/api/login", {
      method: "POST", headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ password: $("password").value }),
    });
    if (r.ok) { $("password").value = ""; showApp(); }
    else $("login-error").textContent = (await r.text()).trim() || "Connexion impossible";
  });
  $("logout").addEventListener("click", async () => {
    await fetch("/api/logout", { method: "POST" });
    configLoaded = false;
    showLogin();
  });
  for (const b of document.querySelectorAll(".tabs button")) b.addEventListener("click", () => selectTab(b.dataset.tab));
  for (const id of ["play-search", "play-filter", "play-source", "play-period"]) $(id).addEventListener("input", renderPlays);
  for (const id of ["chg-search", "chg-state", "chg-kind", "chg-period"]) $(id).addEventListener("input", renderChanges);
  const togglePass = (ev) => {
    const tr = ev.target.closest("tr[data-pass]");
    if (!tr || (ev.type === "keydown" && ev.key !== "Enter" && ev.key !== " ")) return;
    ev.preventDefault();
    const k = tr.dataset.pass;
    openPasses.has(k) ? openPasses.delete(k) : openPasses.add(k);
    refresh();
  };
  $("passes").addEventListener("click", togglePass);
  $("cat-search").addEventListener("input", () => { clearTimeout(catTimer); catTimer = setTimeout(searchCatalog, 250); });
  $("cat-kind").addEventListener("input", searchCatalog);
  $("cat-results").addEventListener("click", (ev) => {
    const b = ev.target.closest(".cat-hit");
    if (b) openTitle(b.dataset.kind, +b.dataset.tmdb);
  });
  $("cat-seasons").addEventListener("click", (ev) => {
    const b = ev.target.closest("button[data-season]");
    if (b && catCurrent) openTitle(catCurrent.kind, catCurrent.tmdb, +b.dataset.season);
  });
  document.addEventListener("click", (ev) => {
    const b = ev.target.closest("[data-goto-dir]");
    if (b) gotoTitle(b.dataset.gotoKind, b.dataset.gotoDir);
  });
  $("passes").addEventListener("keydown", togglePass);
  document.addEventListener("visibilitychange", () => { if (!document.hidden && !$("app").hidden) refresh(); });

  try {
    const s = await (await fetch("/api/session")).json();
    s.authenticated ? showApp() : showLogin();
  } catch (_) {
    showLogin();
  }
});
