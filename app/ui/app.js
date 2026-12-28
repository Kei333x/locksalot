"use strict";
// All text from torrents is untrusted: it is only ever inserted with textContent.

const TOKEN = window.__LOCKSALOT || "";
const $ = (id) => document.getElementById(id);

// ---- language ----

// "" is English, the language of the source. The page arrives with the saved one in <html lang>.
let lang = document.documentElement.lang === "it" ? "it" : "";
let savedLang = lang;

const fill = (s, args) => s.replace(/\{(\d)\}/g, (_, i) => args[i]);
const T = (text, ...args) => fill(lang === "it" && IT[text] || text, args);
const N = (text) => text; // marks a text translated later, where it is shown

// Messages of the engine carry values: each becomes a pattern, the most specific first.
const APP_PATTERNS = Object.keys(IT_APP).filter((k) => /\{\w\}/.test(k)).map((key) => {
  const holes = key.match(/\{\w\}/g);
  const re = new RegExp("^" + key.split(/\{\w\}/).map((p) => p.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")).join("(.+?)") + "$", "s");
  return { re, holes, to: IT_APP[key] };
}).sort((a, b) => a.holes.length - b.holes.length || b.re.source.length - a.re.source.length);

function fromApp(msg) {
  if (lang !== "it" || !msg) return msg;
  if (Object.hasOwn(IT_APP, msg)) return IT_APP[msg];
  for (const { re, holes, to } of APP_PATTERNS) {
    const m = re.exec(msg);
    if (!m) continue;
    let n = 0;
    return to.replace(/\{(\w)\}/g, (hole, kind) => {
      if (kind === "e") return fromApp(m[holes.indexOf(hole) + 1]);
      if (kind === "n") { while (holes[n] !== "{n}") n++; return m[++n].replace(".", ","); }
      return m[holes.indexOf(hole) + 1];
    });
  }
  return msg; // for example an error from Windows, already in the user's language
}

// The texts of index.html, collected before anything changes them.
const PAGE = [];
for (const walk = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT); walk.nextNode();) {
  const node = walk.currentNode, text = node.data.trim();
  if (Object.hasOwn(IT, text)) PAGE.push({ text, set: (v) => { node.data = node.data.replace(node.data.trim(), () => v); } });
}
for (const e of document.body.querySelectorAll("[title], [placeholder], [aria-label]")) {
  for (const a of ["title", "placeholder", "aria-label"]) {
    const text = e.getAttribute(a);
    if (text !== null && Object.hasOwn(IT, text)) PAGE.push({ text, set: (v) => e.setAttribute(a, v) });
  }
}

let nf, nfRatio;
function applyLanguage() {
  const locale = lang || "en";
  document.documentElement.lang = locale;
  nf = new Intl.NumberFormat(locale, { maximumFractionDigits: 1 });
  nfRatio = new Intl.NumberFormat(locale, { minimumFractionDigits: 2, maximumFractionDigits: 2 });
  for (const p of PAGE) p.set(T(p.text));
}
applyLanguage();

// Settings, clear-history and adding a torrent can wait for the torrent client to restart.
const SLOW_MS = 60000;

async function api(path, body, timeoutMs = 10000) {
  const opt = { headers: { "X-Locksalot-Token": TOKEN } };
  if (timeoutMs > 0) opt.signal = AbortSignal.timeout(timeoutMs);
  if (body !== undefined) {
    opt.method = "POST";
    opt.headers["Content-Type"] = "application/json";
    opt.body = JSON.stringify(body);
  }
  let r;
  try {
    r = await fetch("/api/" + path, opt);
  } catch (e) {
    if (e && (e.name === "TimeoutError" || e.name === "AbortError")) throw new Error(T("The app is not responding. Try again."));
    e.message = fromApp(e.message);
    throw e;
  }
  const j = await r.json().catch(() => {
    if (r.ok) throw new Error(T("Invalid response from the app."));
    return {};
  });
  if (!r.ok) throw new Error(fromApp(j.error) || r.statusText);
  return j;
}

function el(tag, cls, text) {
  const e = document.createElement(tag);
  if (cls) e.className = cls;
  if (text !== undefined) e.textContent = text;
  return e;
}

function icon(name) {
  const s = Bird.el("svg", { class: "ic", "aria-hidden": "true" });
  Bird.el("use", { href: "#i-" + name }, s);
  return s;
}

function button(label, cls, onClick) {
  const b = el("button", "btn " + (cls || ""), label);
  b.type = "button";
  b.addEventListener("click", onClick);
  return b;
}

const NBSP = " ";

function fmtBytes(n) {
  if (!n) return "0" + NBSP + "B";
  const u = ["B", "KB", "MB", "GB", "TB"];
  let i = 0;
  while (n >= 1024 && i < u.length - 1) { n /= 1024; i++; }
  return nf.format(n) + NBSP + u[i];
}
const fmtSpeed = (n) => fmtBytes(Math.round(n)) + "/s";
function fmtETA(s) {
  if (!s || s < 0) return "";
  if (s < 60) return s + NBSP + T("s");
  if (s < 3600) return Math.floor(s / 60) + NBSP + T("min");
  if (s < 86400) {
    const h = Math.floor(s / 3600), m = Math.floor((s % 3600) / 60);
    return h + NBSP + T("h") + (m ? " " + m + NBSP + T("min") : "");
  }
  const d = Math.floor(s / 86400), h = Math.floor((s % 86400) / 3600);
  return d + NBSP + T("d") + (h ? " " + h + NBSP + T("h") : "");
}

function displayName(t) {
  return t.name || T("Unnamed torrent ({0})", String(t.infoHash || "").slice(0, 8));
}

const STATE_LABEL = {
  metadata: N("Fetching metadata…"), downloading: N("Downloading"), paused: N("Paused"),
  seeding: N("Seeding"), completed: N("Completed"), error: N("Error"), stopped: N("Stopped"),
  verifying: N("Verifying data…"), nofiles: N("No files selected"),
};

function announce(msg) {
  const live = $("live");
  live.textContent = "";
  setTimeout(() => { live.textContent = msg; }, 50);
}

// ---- Sir Locksalot ----

const CHEER = { lift: 3, nod: -9 }, FLINCH = { lift: .3, nod: 9 };
$("bird").setAttribute("viewBox", `-300 -345 560 ${Bird.PERCH_Y + 339}`);
$("bird").setAttribute("preserveAspectRatio", "xMidYMax meet");
const bird = Bird.live($("bird"), { lift: .8, nod: 3 });
const removeBird = Bird.live($("remove-bird"), { lift: 2, nod: 6 }, true);

// The wire is the VPN: whole while it holds, cut when it is gone.
function drawWire() {
  const wire = $("wire"), w = wire.clientWidth, end = $("bird").clientWidth;
  const cut = $("app").dataset.net === "blocked";
  wire.replaceChildren();
  for (const cls of ["cord", "shine"]) {
    const y = cls === "cord" ? 2 : 1;
    if (!cut) { Bird.el("path", { class: cls, d: `M-4,${y}H${w + 4}` }, wire); continue; }
    const a = end + 34, b = a + 92;
    Bird.el("path", { class: cls, d: `M-4,2H${a - 26}C${a - 4},2 ${a - 2},16 ${a - 8},32` }, wire);
    Bird.el("path", { class: cls, d: `M${w + 4},2H${b + 26}C${b + 2},2 ${b + 2},18 ${b + 12},30` }, wire);
  }
}
new ResizeObserver(drawWire).observe($("wire"));

// The eyes follow the pointer; a blink now and then, only while the window is visible.
document.addEventListener("pointermove", (e) => {
  const r = $("bird").getBoundingClientRect();
  const to = (v) => Math.max(-1, Math.min(1, v));
  bird.look(to((e.clientX - r.left - r.width * .55) / 300), to((e.clientY - r.top - r.height * .45) / 260));
}, { passive: true });
(function idle() { setTimeout(() => { bird.blink(); idle(); }, 3500 + Math.random() * 4000); })();

let ipShown = false;

// ---- adding torrents ----

function showAddError(msg) {
  const p = $("add-error");
  p.textContent = msg || "";
  p.hidden = !msg;
  $("magnet").setAttribute("aria-invalid", msg ? "true" : "false");
  if (msg) bird.react(FLINCH, 420);
}
$("magnet").addEventListener("input", () => { if (!$("add-error").hidden) showAddError(""); });

async function addMagnet(v) {
  const btn = $("add-btn");
  btn.disabled = true;
  try {
    await api("add-magnet", { magnet: v }, SLOW_MS);
    $("magnet").value = "";
    showAddError("");
    bird.react(CHEER, 800);
    refresh();
  } catch (e) { showAddError(e.message); $("magnet").focus(); } finally { btn.disabled = false; }
}

$("add-form").addEventListener("submit", (ev) => {
  ev.preventDefault();
  const v = $("magnet").value.trim();
  if (v) addMagnet(v);
});

function toBase64(buf) {
  const bytes = new Uint8Array(buf);
  let s = "";
  for (let i = 0; i < bytes.length; i += 0x8000) s += String.fromCharCode.apply(null, bytes.subarray(i, i + 0x8000));
  return btoa(s);
}

// One at a time, and every failure is reported: a later success must not hide it.
async function addTorrentFiles(files) {
  const errors = [];
  for (const file of files) {
    try {
      if (!file.name.toLowerCase().endsWith(".torrent")) throw new Error(T("only .torrent files can be added."));
      if (file.size > 10 * 1024 * 1024) throw new Error(T("the .torrent file is too large."));
      await api("add-torrent", { data: toBase64(await file.arrayBuffer()) }, SLOW_MS);
    } catch (e) { errors.push(file.name + ": " + e.message); }
  }
  showAddError(errors.join("\n"));
  refresh();
}

$("open-torrent").addEventListener("click", () => $("torrent-file").click());
$("torrent-file").addEventListener("change", (ev) => {
  const f = ev.target.files[0];
  ev.target.value = "";
  if (f) addTorrentFiles([f]);
});

let dragDepth = 0;
function dragHasPayload(e) {
  const types = e.dataTransfer ? Array.from(e.dataTransfer.types || []) : [];
  return types.includes("Files") || types.includes("text/plain") || types.includes("text/uri-list");
}
document.addEventListener("dragenter", (e) => {
  if (!dragHasPayload(e)) return;
  e.preventDefault();
  dragDepth++;
  if ($("drop").hidden) bird.react(CHEER, 900);
  $("drop").hidden = false;
});
document.addEventListener("dragleave", () => { if (--dragDepth <= 0) { dragDepth = 0; $("drop").hidden = true; } });
document.addEventListener("dragover", (e) => { if (dragHasPayload(e)) e.preventDefault(); });
document.addEventListener("drop", (e) => {
  if (!dragHasPayload(e)) return;
  e.preventDefault();
  dragDepth = 0;
  $("drop").hidden = true;
  if (e.dataTransfer.files.length) { addTorrentFiles(Array.from(e.dataTransfer.files)); return; }
  const text = (e.dataTransfer.getData("text/plain") || e.dataTransfer.getData("text/uri-list") || "").trim();
  if (text.toLowerCase().startsWith("magnet:")) addMagnet(text);
});

// Links never navigate the window away from the app.
document.addEventListener("click", (e) => { if (e.target.closest("a")) e.preventDefault(); }, true);
window.open = () => null;

// ---- list ----

const cards = new Map();   // infoHash -> card
const expanded = new Set();
let removeTarget = null;

function sync(c, key, val, apply) {
  if (c.v[key] === val) return;
  c.v[key] = val;
  apply(val);
}

function buildCard(t) {
  const root = el("article", "card");
  const row = el("div", "row-t");
  const open = el("button", "name");
  open.type = "button";
  const name = el("span", "n");
  name.translate = false;
  const line = el("span", "line");
  const state = el("span", "state");
  const meta = el("span", "meta");
  line.append(state, meta);
  open.append(icon("open"), name, line);
  open.addEventListener("click", () => {
    if (expanded.has(t.infoHash)) expanded.delete(t.infoHash); else expanded.add(t.infoHash);
    const c = cards.get(t.infoHash);
    update(c, c.last);
    refresh(); // brings the file list, sent only for the open torrents
  });

  const prog = el("div", "prog");
  const bar = el("div", "bar");
  bar.setAttribute("role", "progressbar");
  bar.setAttribute("aria-valuemin", "0");
  bar.setAttribute("aria-valuemax", "100");
  bar.setAttribute("aria-valuenow", "0");
  const vane = feather();
  bar.append(vane.svg);
  const pct = el("span", "pct");
  prog.append(bar, pct);

  const speed = el("div", "speed");
  const speeds = {};
  for (const [k, label] of [["down", T("Down") + " "], ["up", T("Up") + " "]]) {
    const box = el("span"), val = el("span");
    box.append(icon(k), el("span", "sr", label), val);
    box.hidden = true;
    speeds[k] = { box, val };
    speed.append(box);
  }

  const actions = el("div", "acts");
  const pause = button("", "icon", async () => {
    const cur = cards.get(t.infoHash).last;
    const resume = cur.state === "paused" || cur.state === "error";
    try {
      await api("pause", { infoHash: t.infoHash, paused: !resume });
      bird.react(resume ? CHEER : { lift: .8, blink: .5 }, 600);
      refresh();
    } catch (e) { alertInline(e.message); }
  });
  const remove = button("", "icon", () => {
    removeTarget = t.infoHash;
    $("remove-name").textContent = displayName(cards.get(t.infoHash).last);
    $("remove-files").checked = false;
    syncRemoveDialog();
    $("remove").showModal();
    $("remove-no").focus();
  });
  remove.append(icon("trash"));
  actions.append(pause, remove);
  row.append(open, prog, speed, actions);
  const err = el("p", "err");
  const files = el("div", "files");
  files.setAttribute("role", "group");
  root.append(row, err, files);
  return { root, open, name, state, meta, vane, bar, pct, speeds, err, pause, remove, files, filesSig: "", fileRows: new Map(), last: t, v: {}, prevState: undefined };
}

// Progress is a feather: its barbs take colour from the root to the tip.
const BARBS = 46;
const VANE = (() => {
  let d = "";
  for (let i = 0; i < BARBS; i++) {
    const u = i / BARBS, x = Math.round(34 + u * 522), w = 8.4;
    const env = Math.sin(Math.PI * Math.min(1, u * .86 + .1) ** .8) ** .6;
    const tip = (x + 30 * env).toFixed(1);
    d += `M${x},15.2L${tip},${(16 - 11 * env).toFixed(1)}h${w}L${x + w},15.2ZM${x},16.8L${tip},${(16 + 15 * env).toFixed(1)}h${w}L${x + w},16.8Z`;
  }
  return d;
})();
function feather() {
  const svg = Bird.el("svg", { viewBox: "0 0 600 32", preserveAspectRatio: "none", "aria-hidden": "true" });
  Bird.el("path", { class: "off", d: VANE }, svg);
  const on = Bird.el("path", { class: "on", d: VANE }, svg);
  Bird.el("path", { class: "shaft", d: "M2,16H582" }, svg);
  return { svg, on };
}
// The cut follows the slant of the barbs. Coordinates of the path's own box: 34 to 594 wide.
function setFeather(on, pct) {
  const x = pct >= 100 ? 120 : pct <= 0 ? -10 : pct * .945;
  on.style.clipPath = `polygon(-10% -10%, ${x + 5}% -10%, ${x}% 48%, ${x + 5}% 110%, -10% 110%)`;
}

function update(c, t) {
  c.last = t;
  const name = displayName(t);
  sync(c, "name", name, (v) => {
    c.name.textContent = v;
    c.name.title = v;
    c.bar.setAttribute("aria-label", T("Progress of {0}", v));
    c.files.setAttribute("aria-label", T("Files in {0}", v));
    c.remove.setAttribute("aria-label", T("Remove: {0}", v));
    c.remove.title = T("Remove");
  });
  sync(c, "state", t.state, (v) => {
    c.state.textContent = T(STATE_LABEL[v] || v);
    c.root.dataset.state = v;
  });
  if (c.prevState !== undefined && c.prevState !== t.state) {
    if (t.state === "error") { announce(T("Error: {0}", name)); bird.react(FLINCH, 700); }
    else if ((t.state === "seeding" || t.state === "completed") && c.prevState === "downloading") { announce(T("Download complete: {0}", name)); bird.react(CHEER, 1200); }
  }
  c.prevState = t.state;

  const pct = t.size > 0 ? Math.min(100, (t.done / t.size) * 100) : 0;
  // Rounded down: 100% is shown only when it is.
  const shown = Math.floor(pct * 10) / 10;
  sync(c, "pct", t.hasInfo ? shown : -1, (v) => {
    setFeather(c.vane.on, v);
    c.bar.setAttribute("aria-valuenow", String(Math.max(0, Math.floor(v))));
    c.pct.textContent = v < 0 ? "–" : nf.format(v) + "%";
  });

  const live = t.state === "downloading" || t.state === "seeding" || t.state === "metadata";
  const count = t.fileCount || 0;
  const bits = [];
  if (t.hasInfo) bits.push(t.done < t.size ? T("{0} of {1}", fmtBytes(t.done), fmtBytes(t.size)) : fmtBytes(t.size));
  if (live) bits.push((t.peers === 1 ? T("{0} peer", t.peers) : T("{0} peers", t.peers)) + " (" + (t.seeds === 1 ? T("{0} seed", t.seeds) : T("{0} seeds", t.seeds)) + ")");
  if (t.eta) bits.push(T("{0} left", fmtETA(t.eta)));
  if (t.hasInfo) bits.push(T("ratio {0}", nfRatio.format(t.ratio)), count === 1 ? T("{0} file", count) : T("{0} files", count));
  sync(c, "meta", bits.join(" · "), (v) => { c.meta.textContent = v ? " · " + v : ""; c.open.lastChild.title = v; });
  for (const k of ["down", "up"]) {
    sync(c, k, live ? fmtSpeed(t[k]) : "", (v) => { c.speeds[k].val.textContent = v; c.speeds[k].box.hidden = !v; });
  }

  sync(c, "err", fromApp(t.error) || "", (v) => { c.err.textContent = v; c.err.hidden = !v; });
  const stopped = t.state === "paused" || t.state === "error";
  const act = t.state === "paused" ? T("Resume") : t.state === "error" ? T("Retry") : T("Pause");
  sync(c, "pause", act + "|" + name, () => {
    c.pause.replaceChildren(icon(stopped ? "play" : "pause"));
    c.pause.title = act;
    c.pause.setAttribute("aria-label", act + ": " + name);
  });
  sync(c, "filesDis", !t.hasInfo, (v) => { c.open.disabled = v; });
  sync(c, "open", expanded.has(t.infoHash), (v) => {
    c.open.setAttribute("aria-expanded", String(v));
    c.open.firstChild.classList.toggle("turned", v);
  });
  renderFiles(c, t);
}

function buildFileRow(t, f) {
  const r = { f, sizeText: "", selected: null, doneShown: null };
  r.row = el("div", "file");
  r.cb = el("input");
  r.cb.type = "checkbox";
  r.cb.setAttribute("aria-label", T("Download {0}", f.path));
  r.cb.addEventListener("change", async () => {
    try { await api("select", { infoHash: t.infoHash, index: r.f.index, selected: r.cb.checked }); } catch (e) { alertInline(e.message); }
  });
  const name = el("div", "fname");
  name.translate = false;
  if (f.dangerous) name.append(el("span", "danger-tag", T("DANGEROUS")));
  name.append(document.createTextNode(f.path));
  name.title = f.dangerous
    ? T("Dangerous file (executable, or read by File Explorer as soon as you open the folder): open it only if you trust the source. {0}", f.path)
    : f.path;
  r.size = el("div", "fsize");
  const act = el("div", "fact");
  if (f.media === "inline" && !f.dangerous) {
    const g = button(T("Play"), "small", () => play(r.f, t.infoHash));
    g.setAttribute("aria-label", T("Play: {0}", f.path));
    act.append(g);
  }
  if (f.media && !f.dangerous) {
    const v = button("VLC", "small", async () => {
      try { await api("vlc", { infoHash: t.infoHash, index: r.f.index }, SLOW_MS); } catch (e) { alertInline(e.message); }
    });
    v.setAttribute("aria-label", T("Open with VLC: {0}", f.path));
    act.append(v);
  }
  r.show = button(T("Show"), "small", async () => {
    try { await api("show", { infoHash: t.infoHash, index: r.f.index }); } catch (e) { alertInline(e.message); }
  });
  r.show.setAttribute("aria-label", T("Show in folder: {0}", f.path));
  r.show.hidden = true;
  act.append(r.show);
  r.row.append(r.cb, name, r.size, act);
  return r;
}

function renderFiles(c, t) {
  if (!expanded.has(t.infoHash)) { c.files.hidden = true; return; }
  if (!t.files || !t.files.length) return; // on its way
  c.files.hidden = false;
  const sig = t.files.map((f) => f.index).join(",");
  if (sig !== c.filesSig) {
    c.filesSig = sig;
    c.fileRows = new Map();
    for (const f of t.files) c.fileRows.set(f.index, buildFileRow(t, f));
    c.files.replaceChildren(...Array.from(c.fileRows.values(), (r) => r.row));
  }
  for (const f of t.files) {
    const r = c.fileRows.get(f.index);
    r.f = f;
    const pct = f.size ? Math.floor((f.done / f.size) * 100) : 100;
    const sizeText = fmtBytes(f.size) + " · " + pct + "%";
    if (r.sizeText !== sizeText) { r.sizeText = sizeText; r.size.textContent = sizeText; }
    if (r.cb.checked !== f.selected) r.cb.checked = f.selected;
    const hasDone = f.done > 0;
    if (r.doneShown !== hasDone) { r.doneShown = hasDone; r.show.hidden = !hasDone; }
  }
}

function play(f, infoHash) {
  const c = cards.get(infoHash);
  // The missing part would never come, and the player would wait forever.
  if (f.done < f.size && c && c.last.state !== "downloading") {
    alertInline(c.last.state === "paused" ? T("This torrent is paused: resume it to play a file that is not complete.") : T("This file is not complete yet, and the torrent is not downloading."));
    return;
  }
  const v = $("video");
  $("player-error").hidden = true;
  $("player-title").textContent = f.path;
  v.src = f.stream;
  $("player").showModal();
  v.play().catch(() => {});
}
$("video").addEventListener("error", () => {
  if (!$("video").getAttribute("src")) return;
  const p = $("player-error");
  p.textContent = T("This file cannot be played in the built-in player. Try opening it with VLC.");
  p.hidden = false;
});
$("player").addEventListener("close", () => {
  const v = $("video");
  v.pause();
  v.removeAttribute("src");
  v.load();
  $("player-error").hidden = true;
});

function alertInline(msg) {
  const b = $("banner");
  $("banner-text").textContent = msg;
  b.className = "notice bad";
  b.setAttribute("role", "alert");
  b.hidden = false;
  clearTimeout(alertInline.t);
  alertInline.t = setTimeout(() => { b.hidden = true; lastBanner = ""; alertInline.t = 0; }, 12000);
}

$("banner-close").addEventListener("click", () => {
  // An error shown over a status message: the message comes back with the next refresh.
  if (alertInline.t) lastBanner = "";
  clearTimeout(alertInline.t);
  alertInline.t = 0;
  $("banner").hidden = true;
});

function syncRemoveDialog() {
  const del = $("remove-files").checked;
  const yes = $("remove-yes");
  yes.textContent = del ? T("Remove and delete files") : T("Remove");
  yes.classList.toggle("solid", del);
  $("remove-warn").hidden = !del;
  removeBird.pose(del ? { lift: 3, eye: 1.15 } : { lift: 2, eye: 1 });
}
$("remove-files").addEventListener("change", syncRemoveDialog);

$("remove-yes").addEventListener("click", async () => {
  const ih = removeTarget;
  $("remove").close();
  if (!ih) return;
  try { await api("remove", { infoHash: ih, deleteFiles: $("remove-files").checked }); bird.react({ lift: .4, nod: 8 }, 600); refresh(); } catch (e) { alertInline(e.message); }
});

// ---- status ----

// The headline is the character's; the line under it always says the state in plain words.
const NET = {
  protected: { title: N("Visor up, wire holding"), tag: "", pose: { lift: 1.3, helm: 1, visor: 0, nod: 0, eye: 1, tail: 0 } },
  exposed: { title: N("Helm off, in plain sight"), tag: N("Direct connection"), pose: { lift: 3, helm: 0, visor: 0, nod: -5, eye: 1.14, tail: -4 } },
  blocked: { title: N("Visor down, nothing leaves"), tag: N("Wire cut"), pose: { lift: 0, helm: 1, visor: 1, nod: 5, eye: 1, tail: 5 } },
  setup: { title: N("Which way out?"), tag: N("Not connected"), pose: { lift: 2.6, helm: 1, visor: 1, nod: 0, eye: 1, tail: 0 } },
  error: { title: N("Grounded"), tag: N("Not started"), pose: { lift: .5, helm: 1, visor: 0, nod: 12, eye: 1, tail: 5 } },
  idle: { title: N("Waking up…"), tag: "", pose: { lift: .8, helm: 1, visor: 0, nod: 3, eye: 1, tail: 0 } },
  lost: { title: N("No answer"), tag: "", pose: { lift: 2.6, helm: 1, visor: 0, nod: -4, eye: 1.1, tail: 0 } },
};

let netText = "";
// parts: plain text and, in odd positions, the words in bold.
function setNet(net, parts, tag) {
  const app = $("app");
  if (app.dataset.net !== net) {
    app.dataset.net = net;
    bird.pose(NET[net].pose);
    drawWire();
  }
  const title = T(NET[net].title);
  if ($("net-title").textContent !== title) $("net-title").textContent = title;
  const text = parts.join("");
  if (text === netText) return;
  netText = text;
  $("net").replaceChildren(...parts.map((p, i) => i % 2 ? el("b", "", p) : document.createTextNode(p)));
  const label = tag || T(NET[net].tag);
  $("tag").textContent = label;
  $("tag").hidden = !label;
  // The address on screen was asked through a connection that is no longer the same.
  if (ipShown) hideIP();
}

let setup = false; // first start: the connection is still to be chosen
let lastBanner = "";
let pendingKey = "";
let pendingLang = lang;
function renderStatus(s) {
  if (s.state === "running" && s.vpnIp) setNet("protected", [T("VPN active · "), s.vpn + " · " + s.vpnIp, T(". If it drops, everything stops by itself.")], s.vpn);
  else if (s.state === "running") setNet("exposed", ["", T("No VPN: your IP is visible to peers"), T(". To hide it, choose a VPN adapter in Settings.")]);
  else if (s.state === "vpn-missing") setNet("blocked", ["", T("VPN missing: downloads stopped"), T(". They resume by themselves when it is back.")]);
  else if (s.state === "setup") {
    setNet("setup", ["", T("Nothing has left this PC yet"), T(". Choose a VPN adapter, or none for a direct connection, in Settings and press Save.")]);
    if (!setup) { setup = true; openSettings(); }
  } else if (s.state === "error") setNet("error", ["", T("Error: downloads stopped"), T(". The reason is in the notice below.")]);
  else setNet("idle", [T("Starting…")]);
  if (s.state !== "setup") setup = false;
  $("t-incog").hidden = !s.incognito;

  const b = $("banner");
  // Both: a stop reason must not hide a warning such as an unreadable torrent list.
  const msg = [s.message, ...String(s.warning || "").split("\n")].filter(Boolean).map(fromApp).join(" ");
  if (msg !== lastBanner && !alertInline.t) {
    const bad = s.message && (s.state === "error" || s.state === "vpn-missing");
    $("banner-text").textContent = msg;
    b.className = "notice " + (bad ? "bad" : "warn");
    b.setAttribute("role", bad ? "alert" : "status");
    b.hidden = !msg;
  }
  lastBanner = msg;

  const key = s.pending.map((p) => p.id).join("|");
  if (key === pendingKey && lang === pendingLang) return;
  const changed = key !== pendingKey;
  pendingKey = key;
  pendingLang = lang;
  if (changed && s.pending.length) {
    announce(T("A magnet link wants to add a torrent: confirm or ignore it."));
    bird.react(CHEER, 900);
  }
  const answered = $("pending").contains(document.activeElement);
  $("pending").replaceChildren(...s.pending.map((p) => {
    const box = el("div", "pending");
    const what = el("div", "what");
    const hash = el("bdi", "mono", p.hash);
    hash.translate = false;
    what.append(el("strong", "", T("A magnet link wants to add a torrent")), el("br"),
      el("bdi", "", p.name || T("(unnamed)")), document.createTextNode(" "), hash);
    const answer = async (accept) => {
      if (box.dataset.sent) return; // a second click would only find it already gone
      box.dataset.sent = "1";
      try { await api("pending", { id: p.id, accept }, SLOW_MS); if (accept) bird.react(CHEER, 800); } catch (e) {
        alertInline(e.message);
        delete box.dataset.sent;
      }
      refresh();
    };
    const add = button(T("Add"), "primary small", () => answer(true));
    const ignore = button(T("Ignore"), "small", () => answer(false));
    box.append(what, add, ignore);
    return box;
  }));
  if (answered) ($("pending").querySelector("button") || $("magnet")).focus();
}

function setEmpty(mode) {
  const title = $("empty-title"), text = $("empty-text"), retry = $("empty-retry");
  $("empty").hidden = mode === "hidden";
  retry.hidden = mode !== "error";
  if (mode === "loading") { title.textContent = T("Loading…"); text.textContent = ""; }
  else if (mode === "error") { title.textContent = T("Cannot reach the app"); text.textContent = T("No response was received."); }
  else if (mode === "empty") {
    title.textContent = T("Nothing on the wire yet");
    text.textContent = T("Paste a magnet link above, open a .torrent file or drop one anywhere in this window.");
  }
}
$("empty-retry").addEventListener("click", () => { setEmpty("loading"); refresh(); });

let loaded = false;
function renderList(list) {
  const seen = new Set();
  const root = $("list");
  list.forEach((t, i) => {
    seen.add(t.infoHash);
    let c = cards.get(t.infoHash);
    if (!c) { c = buildCard(t); cards.set(t.infoHash, c); }
    if (root.children[i] !== c.root) root.insertBefore(c.root, root.children[i] || null);
    update(c, t);
  });
  for (const [ih, c] of cards) {
    if (seen.has(ih)) continue;
    // The keyboard goes on from the next torrent, not from the top of the page.
    const next = c.root.contains(document.activeElement) ? c.root.nextElementSibling || c.root.previousElementSibling : undefined;
    c.root.remove();
    cards.delete(ih);
    expanded.delete(ih);
    if (next !== undefined) (next ? next.querySelector(".acts button:last-child") : $("magnet")).focus();
  }
  setEmpty(list.length > 0 ? "hidden" : "empty");
  const sum = (k) => fmtSpeed(list.reduce((n, t) => n + (t[k] || 0), 0));
  for (const [id, text] of [["t-down", sum("down")], ["t-up", sum("up")], ["t-count", list.length === 1 ? T("{0} torrent", 1) : T("{0} torrents", list.length)]]) {
    if ($(id).textContent !== text) $(id).textContent = text;
  }
}

let busy = false;
let again = false; // something changed while an answer was on its way
let failures = 0;
let inTray = false;
let incogTorrents = 0;
let lastState = null;
async function refresh() {
  if (busy) { again = true; return; }
  busy = true;
  try {
    const s = await api("state?files=" + Array.from(expanded).join(","), undefined, 4000);
    loaded = true;
    failures = 0;
    incogTorrents = s.incognitoTorrents || 0;
    // Hidden to the tray, a video would go on playing with nothing on the screen to stop it.
    if (s.inTray && !inTray) $("video").pause();
    inTray = s.inTray;
    lastState = s;
    renderStatus(s);
    renderList(s.torrents);
  } catch (e) {
    // One slow answer (the client restarting) is not an unreachable app.
    if (++failures < 3) return;
    setNet("lost", ["", T("App not reachable"), T(". Close it from the tray icon and open it again.")]);
    if (!loaded) setEmpty("error");
  } finally {
    busy = false;
    if (again) { again = false; refresh(); }
  }
}

// ---- settings ----

let settings = null;
let adapters = [];

// The texts of the dialog that depend on the answers of the app.
function labelSettings(vpn) {
  const s = settings;
  const opts = [new Option(T("None"), "")];
  for (const a of adapters) {
    opts.push(new Option([a.name, a.address, a.likeVpn && "VPN?", !a.up && T("not connected")].filter(Boolean).join(" · "), a.name));
  }
  if (s.vpnAdapter && !adapters.some((a) => a.name === s.vpnAdapter)) opts.push(new Option(s.vpnAdapter + " · " + T("not found"), s.vpnAdapter));
  $("s-vpn").replaceChildren(...opts);
  $("s-vpn").value = vpn;
  $("s-magnet").textContent = s.magnetHandler ? T("Stop opening magnet links with this app") : T("Open magnet links with this app");
  $("s-magnet-state").textContent = s.magnetHandler ? T("On: each link asks for confirmation before it is added.") : "";
  $("s-vlc").textContent = s.vlc ? T("VLC found: MKV and AVI videos open in VLC.") : T("VLC not found: for MKV, AVI and similar files, install it from videolan.org.");
}

// Shown at once, saved with the other settings: on the first start saving also means connecting.
function setLanguage(code) {
  if (code === lang) return;
  lang = code;
  applyLanguage();
  $("s-lang").value = lang;
  showSettingsError("");
  $("s-incog-confirm").hidden = true;
  if (settings) labelSettings($("s-vpn").value);
  // Everything drawn from the state is drawn again.
  const scroll = document.querySelector(".body").scrollTop;
  for (const c of cards.values()) c.root.remove();
  cards.clear();
  netText = lastBanner = "";
  if (ipShown) hideIP(); else $("myip").textContent = T("hidden");
  const dismissed = $("banner").hidden;
  if (lastState) { renderStatus(lastState); renderList(lastState.torrents); }
  if (dismissed) $("banner").hidden = true;
  document.querySelector(".body").scrollTop = scroll;
}
$("s-lang").addEventListener("change", () => setLanguage($("s-lang").value));
$("settings").addEventListener("close", () => setLanguage(savedLang));

let opening = false;
async function openSettings() {
  if (opening || $("settings").open) return;
  opening = true;
  showSettingsError("");
  $("s-clear-confirm").hidden = true;
  $("s-incog-confirm").hidden = true;
  try {
    const [s, list] = await Promise.all([api("settings"), api("adapters")]);
    settings = s;
    adapters = list.sort((a, b) => Number(b.likeVpn) - Number(a.likeVpn));
    $("s-lang").value = lang;
    $("s-dir").value = s.downloadDir;
    $("s-down").value = s.downKBps;
    $("s-up").value = s.upKBps;
    $("s-seed").value = s.seedMode;
    $("s-enc").value = s.encryption;
    $("s-dht").checked = s.dht;
    $("s-lan").checked = s.allowLanPeers;
    $("s-incog").checked = s.incognito;
    $("s-reqvpn").checked = s.requireVpn;
    $("s-port").value = s.listenPort;
    $("s-block").value = s.blocklistFile;
    labelSettings(s.vpnAdapter);
    // A private mesh network looks like a VPN but does not lead to the Internet.
    const likely = setup && adapters.find((a) => a.likeVpn && a.up && a.default);
    if (likely) {
      // A proposal: nothing changes until the user saves.
      $("s-vpn").value = likely.name;
      $("s-reqvpn").checked = true;
    }
    $("settings").showModal();
  } catch (e) { alertInline(e.message); } finally { opening = false; }
}

$("open-settings").addEventListener("click", openSettings);
$("s-close").addEventListener("click", () => $("settings").close());
$("s-pick").addEventListener("click", async () => {
  try { const r = await api("pick-folder", {}, 0); if (r.path) $("s-dir").value = r.path; } catch (e) { showSettingsError(e.message); }
});

const NUM_FIELDS = ["s-down", "s-up", "s-port"];

function showSettingsError(msg) {
  const p = $("settings-error");
  p.textContent = msg || "";
  p.hidden = !msg;
  if (msg) p.scrollIntoView({ block: "nearest" });
  else for (const id of NUM_FIELDS) $(id).setAttribute("aria-invalid", "false");
}

function validateSettings() {
  for (const id of NUM_FIELDS) {
    const i = $(id);
    const n = i.valueAsNumber;
    // Own texts: the browser's follow the Windows language, not the one chosen here.
    i.setCustomValidity("");
    if (id === "s-port" ? !Number.isInteger(n) || n < 0 || n > 65535 || (n > 0 && n < 1024) : !i.checkValidity()) {
      i.setCustomValidity(id === "s-port" ? T("Use 0 or a port from 1024 to 65535.") : T("Use a whole number from 0 to 1000000."));
    }
    if (i.checkValidity()) continue;
    const label = i.labels && i.labels[0] ? i.labels[0].textContent : i.name;
    showSettingsError(label + ": " + i.validationMessage);
    i.setAttribute("aria-invalid", "true");
    i.focus();
    i.reportValidity();
    return false;
  }
  return true;
}

function readSettingsForm() {
  return {
    downloadDir: $("s-dir").value,
    vpnAdapter: $("s-vpn").value,
    requireVpn: $("s-reqvpn").checked,
    encryption: $("s-enc").value,
    dht: $("s-dht").checked,
    seedMode: $("s-seed").value,
    allowLanPeers: $("s-lan").checked,
    blocklistFile: $("s-block").value.trim(),
    incognito: $("s-incog").checked,
    downKBps: $("s-down").valueAsNumber,
    upKBps: $("s-up").valueAsNumber,
    listenPort: $("s-port").valueAsNumber,
    language: lang,
  };
}

async function saveSettings() {
  const save = $("s-save");
  save.disabled = true;
  try { const s = readSettingsForm(); await api("settings", s, SLOW_MS); savedLang = s.language; $("settings").close(); setLanguage(savedLang); refresh(); } catch (e) {
    showSettingsError(e.message);
    // Some errors come after the settings were saved: closing must go back to the language in use.
    try { savedLang = (await api("settings")).language || ""; } catch { /* the error above says enough */ }
  } finally { save.disabled = false; }
}

$("settings-form").addEventListener("submit", (ev) => {
  ev.preventDefault();
  showSettingsError("");
  $("s-incog-confirm").hidden = true;
  if (!validateSettings()) return;
  // Leaving incognito drops the torrents added in it: ask first.
  if (settings && settings.incognito && !$("s-incog").checked && incogTorrents > 0) {
    $("s-incog-text").textContent = incogTorrents === 1
      ? T("1 torrent added in incognito mode will be removed from the list. Its downloaded files stay on the disk.")
      : T("{0} torrents added in incognito mode will be removed from the list. Their downloaded files stay on the disk.", incogTorrents);
    $("s-incog-confirm").hidden = false;
    $("s-incog-no").focus();
    return;
  }
  saveSettings();
});
$("s-incog-yes").addEventListener("click", () => { $("s-incog-confirm").hidden = true; if (validateSettings()) saveSettings(); });
$("s-incog-no").addEventListener("click", () => { $("s-incog-confirm").hidden = true; $("s-incog").focus(); });
$("s-incog").addEventListener("change", () => { $("s-incog-confirm").hidden = true; });

$("s-magnet").addEventListener("click", async () => {
  try {
    await api("magnet-handler", { enabled: !(settings && settings.magnetHandler) });
    settings = await api("settings");
    labelSettings($("s-vpn").value);
    if (!settings.magnetHandler) $("s-magnet-state").textContent = T("Off.");
  } catch (e) { showSettingsError(e.message); }
});
$("s-clear").addEventListener("click", () => { $("s-clear-confirm").hidden = false; $("s-clear-no").focus(); });
$("s-clear-no").addEventListener("click", () => { $("s-clear-confirm").hidden = true; $("s-clear").focus(); });
$("s-clear-yes").addEventListener("click", async () => {
  $("s-clear-confirm").hidden = true;
  try { await api("clear-history", {}, SLOW_MS); $("settings").close(); refresh(); } catch (e) { showSettingsError(e.message); }
});

// ---- refresh loop ----

let timer = 0;
async function tick() {
  await refresh();
  // The window can become visible while a refresh is running: only one loop goes on.
  clearTimeout(timer);
  timer = setTimeout(tick, document.hidden ? 8000 : inTray ? 3000 : 1000);
}
// Back from the tray: do not wait for the slow timer.
for (const ev of ["focus", "pointermove"]) window.addEventListener(ev, () => {
  if (!inTray) return;
  inTray = false;
  clearTimeout(timer);
  tick();
}, { passive: true });
document.addEventListener("visibilitychange", () => {
  if (document.hidden) return;
  clearTimeout(timer);
  tick();
});
tick();

// ---- public IP (eye icon) ----

function setEye() {
  const b = $("eye");
  b.replaceChildren(icon(ipShown ? "eye-off" : "eye"));
  b.setAttribute("aria-pressed", String(ipShown));
}
setEye();

let ipAsk = 0;
function hideIP() {
  ipAsk++; // an answer still on its way is for the old state
  ipShown = false;
  $("myip").className = "mono";
  $("myip").textContent = T("hidden");
  setEye();
}

$("eye").addEventListener("click", async () => {
  const box = $("myip");
  if (ipShown) { hideIP(); return; }
  const ask = ++ipAsk;
  ipShown = true;
  setEye();
  box.className = "mono";
  box.textContent = T("Checking…");
  try {
    const r = await api("public-ip", {}, 20000);
    if (ask !== ipAsk) return;
    box.textContent = $("app").dataset.net === "protected" ? T("{0} (VPN)", r.ip) : T("{0} (yours, no VPN)", r.ip);
  } catch (e) {
    if (ask !== ipAsk) return;
    box.textContent = e.message;
    box.className = "";
  }
});
