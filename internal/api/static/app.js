/* xcut web UI — vanilla JS, no framework, no build step. */
"use strict";

const $ = (id) => document.getElementById(id);
let currentProject = null;
let pollTimer = null;
// The poll's own memory: the job rows as last rendered, and which jobs had
// already finished at the previous tick. Both exist so that a tick which
// learns nothing costs one request and no DOM work (see refreshJobs).
let jobsSig = null;
let seenTerminal = new Set();
const TERMINAL = new Set(["succeeded", "failed", "cancelled"]);

/* ---------- i18n ---------- */
/* Dictionary lives in i18n.js (window.XCUT_I18N, plain JSON so the Go test
 * gate can parse it). Keys are the English source strings; t() falls back
 * to the key itself, so English needs no entry. The choice persists in
 * localStorage and defaults to the browser language. */
const I18N = (typeof window !== "undefined" && window.XCUT_I18N) || {};
let lang = "en";
try {
  lang = localStorage.getItem("xcut_lang") ||
    ((navigator.language || "").toLowerCase().startsWith("zh") ? "zh" : "en");
} catch (_) { /* storage unavailable — stay with the default */ }
if (lang !== "zh") lang = "en";

const t = (s) => (I18N[lang] && I18N[lang][s]) || s;
const tf = (s, params) =>
  t(s).replace(/\{(\w+)\}/g, (m, k) => (params && k in params) ? String(params[k]) : m);

function applyI18n() {
  document.documentElement.lang = lang === "zh" ? "zh-CN" : "en";
  for (const el of document.querySelectorAll("[data-i18n]")) el.textContent = t(el.dataset.i18n);
  for (const el of document.querySelectorAll("[data-i18n-title]")) el.title = t(el.dataset.i18nTitle);
  for (const el of document.querySelectorAll("[data-i18n-placeholder]")) el.placeholder = t(el.dataset.i18nPlaceholder);
  // A placeholder is not an accessible name: the sign-in field for a remote
  // server is the one input a screen reader has to describe without context.
  for (const el of document.querySelectorAll("[data-i18n-aria]")) el.setAttribute("aria-label", t(el.dataset.i18nAria));
  $("lang").value = lang;
}

function setLang(l) {
  lang = l === "zh" ? "zh" : "en";
  try { localStorage.setItem("xcut_lang", lang); } catch (_) { /* private mode etc. */ }
  applyI18n();
  // Re-render every dynamic surface so in-flight text follows the switch;
  // each of these guards itself when no project is open.
  refreshHealth();
  refreshTimeline();
  renderProjButton();
  refreshJobs();
  refreshSubtitlesStatus();
  refreshROIStatus();
}

/* ---------- theme ---------- */
// The stylesheet's :root block is dark: that is what renders before this runs
// and what a script-less client gets. applyTheme resolves the knob ("auto"
// follows prefers-color-scheme) into an explicit data-theme attribute, so the
// two token blocks in the CSS cannot disagree about which one is showing.
function applyTheme(v) {
  const sysLight = window.matchMedia && window.matchMedia("(prefers-color-scheme: light)").matches;
  const mode = (v === "light" || v === "dark") ? v : (sysLight ? "light" : "dark");
  document.documentElement.dataset.theme = mode;
  document.documentElement.style.colorScheme = mode;
}
function setTheme(v) {
  try { localStorage.setItem("xcut_theme", v); } catch (_) { /* private mode etc. */ }
  applyTheme(v);
}
let themePref = "auto";
try { themePref = localStorage.getItem("xcut_theme") || "auto"; } catch (_) { /* private mode etc. */ }
$("theme").value = themePref;
applyTheme(themePref);
$("theme").addEventListener("change", (e) => setTheme(e.target.value));
if (window.matchMedia) {
  const mq = window.matchMedia("(prefers-color-scheme: light)");
  const followSystem = () => { if (($("theme").value || "auto") === "auto") applyTheme("auto"); };
  if (mq.addEventListener) mq.addEventListener("change", followSystem);
  else if (mq.addListener) mq.addListener(followSystem); // older WebView2
}

/* ---------- remote sessions (D12 follow-up) ----------
 * A serve reachable from another machine answers 401 until it holds proof.
 * The token is typed once, exchanged for a session id, and then dropped: the
 * browser sends the id in a header for changes and the server's HttpOnly
 * cookie carries it for media URLs (<video>, thumbnails, downloads), which a
 * page cannot give a header. That is why the token never lands in
 * localStorage — only the session id does, and it cannot read or change
 * anything on its own over a GET. */
let sessionId = "";
try { sessionId = sessionStorage.getItem("xcut-session") || ""; } catch (_) { /* storage off */ }

function authed(opts) {
  opts = opts || {};
  if (sessionId) {
    opts.headers = Object.assign({}, opts.headers, { "X-Cut-Session": sessionId });
  }
  return opts;
}

function setSession(id) {
  sessionId = id || "";
  try {
    if (sessionId) sessionStorage.setItem("xcut-session", sessionId);
    else sessionStorage.removeItem("xcut-session");
  } catch (_) { /* storage off — the session lives for this page only */ }
  const btn = $("sign-out");
  if (btn) btn.hidden = !sessionId;
}

let signInOpen = null; // one prompt at a time: parallel 401s must not stack

// askSignIn shows the token panel and resolves true once a session exists,
// false if the caller should give up. Multiple concurrent 401s share one
// prompt — a modal per in-flight request would be unwinnable.
function askSignIn() {
  if (signInOpen) return signInOpen;
  const modal = $("login-modal");
  if (!modal) return Promise.resolve(false);
  const input = $("login-token"), err = $("login-error"), btn = $("login-submit");
  modal.hidden = false;
  err.hidden = true;
  input.value = "";
  setTimeout(() => input.focus(), 0);

  signInOpen = new Promise((resolve) => {
    const finish = (ok) => {
      modal.hidden = true;
      btn.removeEventListener("click", submit);
      input.removeEventListener("keydown", onKey);
      signInOpen = null;
      resolve(ok);
    };
    async function submit() {
      const token = input.value.trim();
      if (!token) return;
      btn.disabled = true;
      try {
        const resp = await fetch("/api/v1/session", {
          method: "POST",
          headers: { "Authorization": "Bearer " + token },
        });
        if (!resp.ok) {
          const body = await resp.json().catch(() => ({}));
          // A wrong token is a fact about the keystrokes, not a stack trace.
          err.textContent = body.error === "unauthorized"
            ? t("That token is not valid here.")
            : (body.message || resp.status + "");
          err.hidden = false;
          input.select();
        } else {
          const doc = await resp.json();
          setSession(doc.session || "");
          finish(true);
        }
      } catch (e) {
        err.textContent = t("Cannot reach this server.");
        err.hidden = false;
      }
      btn.disabled = false;
    }
    function onKey(ev) { if (ev.key === "Enter") submit(); }
    btn.addEventListener("click", submit);
    input.addEventListener("keydown", onKey);
  });
  return signInOpen;
}

async function signOut() {
  try {
    await fetch("/api/v1/session", { method: "DELETE", headers: sessionId ? { "X-Cut-Session": sessionId } : {} });
  } catch (_) { /* the local state is what the button promises */ }
  setSession("");
  refreshProjects();
}

async function api(path, opts) {
  let resp = await fetch(path, authed(opts));
  if (resp.status === 401) {
    if (!(await askSignIn())) {
      throw new Error("401: " + t("sign-in required"));
    }
    resp = await fetch(path, authed(opts)); // one retry, now with the session
  }
  let body = {};
  try { body = await resp.json(); } catch (_) { /* non-JSON */ }
  if (!resp.ok) {
    const msg = body.message || resp.statusText;
    throw new Error(`${resp.status}: ${msg}`);
  }
  return body;
}

async function post(path, body) {
  return api(path, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body || {}),
  });
}

function busy(on) {
  for (const id of ["btn-analyze", "btn-timeline", "btn-render", "btn-export", "btn-subtitles", "btn-subs-preview", "btn-subs-restyle"]) {
    $(id).disabled = on;
  }
}

// setText assigns only when the text differs. Re-assigning an identical
// string still replaces the text node and dirties layout, which the health
// line did every 15 s for as long as the page stayed open.
function setText(el, text) {
  if (el.textContent !== text) el.textContent = text;
}

function banner(msg) {
  const el = $("banner");
  if (!msg) { el.hidden = true; return; }
  el.textContent = msg;
  el.hidden = false;
  clearTimeout(banner._t);
  banner._t = setTimeout(() => { el.hidden = true; }, 6000);
}

/* ---------- health ---------- */
async function refreshHealth() {
  const el = $("health");
  const warn = $("syswarn");
  try {
    const h = await api("/api/v1/health");
    setText(el, `v${h.version} · ${t("online")}`);
    el.className = "health ok";
    // Setup guidance: a double-clicked exe usually means no PATH-managed
    // FFmpeg. Stay visible until the toolchain appears; the one-click
    // installer (pinned official source) sits in the same strip.
    warn.hidden = h.ffmpeg !== "missing";
    $("btn-setup-ffmpeg").hidden = h.ffmpeg === "ok" || installPoll !== null;
    if (warn.hidden) setText($("syswarn-text"), "");
    else setText($("syswarn-text"), t("FFmpeg not found — put ffmpeg and ffprobe next to the xcut executable (or in a bin folder beside it), or install them on PATH, then restart."));
  } catch (_) {
    setText(el, t("offline"));
    el.className = "health bad";
  }
}

/* ---------- FFmpeg one-click install (pinned official source) ---------- */
let installPoll = null;
$("btn-setup-ffmpeg").addEventListener("click", async () => {
  const btn = $("btn-setup-ffmpeg");
  const st = $("setup-status");
  btn.disabled = true;
  try {
    await post("/api/v1/setup/ffmpeg", {});
  } catch (e) {
    banner(tf("FFmpeg install failed: {msg}", { msg: e.message }));
    btn.disabled = false;
    return;
  }
  btn.hidden = true;
  installPoll = setInterval(async () => {
    let s;
    try { s = await api("/api/v1/setup/ffmpeg"); } catch (_) { return; }
    if (s.phase === "downloading") {
      st.textContent = tf("installing FFmpeg… {pct}%", { pct: Math.round(s.progress_pct) });
    } else if (s.phase === "extracting") {
      st.textContent = t("unpacking FFmpeg…");
    } else if (s.phase === "verifying") {
      st.textContent = t("verifying FFmpeg…");
    } else if (s.phase === "done") {
      clearInterval(installPoll);
      installPoll = null;
      st.textContent = "";
      btn.disabled = false;
      banner(t("FFmpeg installed — the pipeline is ready"));
      await refreshHealth();
    } else if (s.phase === "error" || s.phase === "unavailable") {
      clearInterval(installPoll);
      installPoll = null;
      st.textContent = "";
      btn.disabled = false;
      btn.hidden = false;
      banner(tf("FFmpeg install failed: {msg}", { msg: s.error || "installer unavailable" }));
    }
  }, 800);
});

/* ---------- projects ---------- */
async function refreshProjects() {
  const { projects } = await api("/api/v1/projects");
  const menu = $("project-list");
  menu.innerHTML = "";
  for (const p of projects) {
    const li = document.createElement("li");
    li.textContent = p.name;
    if (currentProject && p.id === currentProject.id) li.classList.add("active");
    const meta = document.createElement("span");
    meta.className = "meta";
    // created_at is a unix timestamp (seconds).
    const d = new Date(p.created_at * 1000);
    meta.textContent = isNaN(d) ? "" : d.toISOString().slice(0, 10);
    li.appendChild(meta);
    li.addEventListener("click", () => { closeProjMenu(); selectProject(p); });
    menu.appendChild(li);
  }
  renderProjButton();
  restoreRememberedProject(projects);
}

// The app comes back where the user left it: a reload (or a re-opened client)
// re-selects the remembered project instead of dumping the user on the empty
// state. A remembered id that no longer exists — deleted in another window —
// is forgotten silently; the picker is the honest answer. Attempted once per
// page load, so a deliberate deselect is not fought by the next list refresh.
let projectRestoreAttempted = false;
function restoreRememberedProject(projects) {
  if (currentProject || projectRestoreAttempted) return;
  projectRestoreAttempted = true;
  let id = "";
  try { id = localStorage.getItem("xcut_project") || ""; } catch (_) { /* private mode etc. */ }
  if (!id) return;
  const p = projects.find((o) => o.id === id);
  if (p) selectProject(p);
}

// The picker button is the only door into an existing project, and it used to
// be revealed by selectProject alone: after a reload — or after deleting the
// project that was open — the list had entries and no visible door, while the
// empty state still invited you to "select or create a project".
function renderProjButton() {
  const btn = $("proj-current");
  btn.hidden = !currentProject && $("project-list").children.length === 0;
  btn.innerHTML = "";
  btn.append(currentProject ? currentProject.name : t("no project"));
  const caret = document.createElement("span");
  caret.className = "caret";
  caret.textContent = " ▾";
  btn.append(caret);
}

function closeProjMenu() { $("project-list").classList.remove("open"); }

$("proj-current").addEventListener("click", () => {
  $("project-list").classList.toggle("open");
});
document.addEventListener("click", (e) => {
  if (!e.target.closest(".proj-picker")) closeProjMenu();
});

$("new-project").addEventListener("submit", async (e) => {
  e.preventDefault();
  try {
    await post("/api/v1/projects", { name: $("np-name").value });
    $("np-name").value = "";
    await refreshProjects();
  } catch (err) { banner(tf("Create failed: {msg}", { msg: err.message })); }
});

function selectProject(p) {
  // A changed working copy is the only copy of those trims until Save
  // succeeds: switching projects asks before it throws them away.
  if (isDirty() && !window.confirm(t("Discard unsaved timeline changes?"))) return;
  currentProject = p;
  try { localStorage.setItem("xcut_project", p.id); } catch (_) { /* private mode etc. */ }
  $("project-view").hidden = false;
  const ph = document.querySelector("#detail .placeholder");
  if (ph) ph.style.display = "none";
  renderProjButton();
  $("delete-project").hidden = false;
  // Reset the player: without this, switching from a project that has a
  // render shows the OLD project's video (and its download link) under the
  // new project until the new project renders something.
  $("player").removeAttribute("src");
  $("player").load();
  $("download").href = "#";
  $("btn-play").textContent = "▶";
  // Disarm the regeneration confirm across project switches.
  const tl = $("btn-timeline");
  tl.dataset.armed = "";
  tl.textContent = t("2 · Timeline");
  // The next poll must render the new project's rows and notice its finished
  // jobs afresh, not compare them against the previous project's.
  jobsSig = null;
  seenTerminal = new Set();
  refreshAssets();
  refreshJobs();
  refreshTimeline();
  refreshSubtitlesStatus();
  refreshROIStatus();
}

async function deleteProject() {
  if (!currentProject) return;
  // Two-step confirm without confirm(): the button asks once more.
  const btn = $("delete-project");
  if (btn.dataset.armed !== "1") {
    btn.dataset.armed = "1";
    btn.title = tf('really delete "{name}"? click again', { name: currentProject.name });
    setTimeout(() => { btn.dataset.armed = ""; btn.title = t("delete this project"); }, 4000);
    return;
  }
  btn.dataset.armed = "";
  btn.title = t("delete this project");
  try {
    await api(`/api/v1/projects/${currentProject.id}`, { method: "DELETE" });
    currentProject = null;
    try { localStorage.removeItem("xcut_project"); } catch (_) { /* private mode etc. */ }
    $("project-view").hidden = true;
    const ph = document.querySelector("#detail .placeholder");
    if (ph) ph.style.display = "";
    btn.hidden = true;
    $("player").removeAttribute("src");
    await refreshProjects(); // re-renders the picker: other projects may remain
  } catch (e) { banner(tf("Delete failed: {msg}", { msg: e.message })); }
}

/* ---------- media pool ---------- */
// Stale-response guard: every project-scoped refresh captures the project id
// when the request starts and discards the response if the user has since
// switched projects — otherwise a slow response from A lands after B was
// selected and renders A's rows (or worse, A's timeline document) under B.
function projectChangedSince(pid) {
  return !currentProject || currentProject.id !== pid;
}

/* ---------- file / drag-drop upload ---------- */
/* Browsers cannot reveal a local path, so picked or dropped files go to
 * the server as content: POST assets/upload lands a copy under the
 * workspace imports/ dir and runs the standard probe+import there. The
 * user's original file is never touched. */
function uploadFile(pid, file, onProgress) {
  return new Promise((resolve, reject) => {
    const xhr = new XMLHttpRequest();
    xhr.open("POST", `/api/v1/projects/${pid}/assets/upload?filename=` +
      encodeURIComponent(file.name));
    // Uploads are mutations, so the session id has to ride in the header; a
    // cookie alone would be refused by design.
    if (sessionId) xhr.setRequestHeader("X-Cut-Session", sessionId);
    xhr.responseType = "json";
    xhr.upload.addEventListener("progress", (e) => {
      if (e.lengthComputable && onProgress) {
        onProgress(Math.round((e.loaded / e.total) * 100));
      }
    });
    xhr.onload = () => {
      if (xhr.status === 201) resolve(xhr.response.asset);
      else reject(new Error(`${xhr.status}: ${(xhr.response && xhr.response.message) || xhr.statusText}`));
    };
    xhr.onerror = () => reject(new Error("network error"));
    xhr.send(file);
  });
}

async function uploadFiles(files) {
  if (!currentProject || !files || !files.length) return;
  const pid = currentProject.id;
  const status = $("upload-status");
  let ok = 0;
  for (const f of files) {
    try {
      await uploadFile(pid, f, (pct) => {
        status.textContent = tf("uploading {name}… {pct}%", { name: f.name, pct });
      });
      ok++;
    } catch (e) {
      banner(tf("Upload failed: {msg}", { msg: e.message }));
    }
  }
  status.textContent = "";
  if (ok) {
    banner(tf("Imported {n} file(s) from upload", { n: ok }));
    await refreshAssets();
  }
}

$("btn-pick-files").addEventListener("click", () => $("import-file").click());
$("import-file").addEventListener("change", (e) => {
  const files = [...e.target.files];
  e.target.value = "";
  uploadFiles(files);
});
{
  const panel = $("panel-media");
  panel.addEventListener("dragover", (e) => { e.preventDefault(); });
  panel.addEventListener("drop", (e) => {
    e.preventDefault();
    uploadFiles([...e.dataTransfer.files]);
  });
}

// The path form sits beside pick/drop for files that already live on this
// machine (pick/drop cannot see a local path — the browser hides it). Without
// this handler the submit button performs a native form submission: the page
// reloads, the selected project is lost, and nothing is imported — a
// regression the workspace redesign shipped and no id-existence test can see.
$("import-form").addEventListener("submit", async (e) => {
  e.preventDefault();
  if (!currentProject) return;
  const path = $("import-path").value.trim();
  if (!path) return;
  try {
    await trigger("/assets", { path });
    $("import-path").value = "";
  } catch (err) { banner(tf("Import failed: {msg}", { msg: err.message })); busy(false); }
});

function fmtDur(s) {
  return `${Math.floor(s / 60)}:${String(Math.round(s % 60)).padStart(2, "0")}`;
}

// thumbCache: asset id → dataURL, captured once by the media pool's
// client-side frame grab and reused by the timeline strip blocks.
const thumbCache = new Map();

// Capturing a frame means pulling real media bytes through a hidden <video>
// and spinning up a decoder — per asset, per reload. Since serve can be
// reached from another machine (D14) those bytes cross a network, so the
// result is kept between loads, keyed by asset id and invalidated by the
// content fingerprint a re-imported file changes.
const THUMB_PREFIX = "xcut-thumb:";
const THUMB_MAX = 400; // ~4 KB each; the cap bounds localStorage growth

function cachedThumb(a) {
  try {
    const raw = localStorage.getItem(THUMB_PREFIX + a.id);
    if (!raw) return "";
    const t = JSON.parse(raw);
    return (t && t.fp === a.fingerprint) ? t.url : "";
  } catch (_) { return ""; } // storage off or a torn write: re-capture
}

function storeThumb(a, url) {
  try {
    localStorage.setItem(THUMB_PREFIX + a.id, JSON.stringify({ fp: a.fingerprint, url }));
    const keys = [];
    for (let i = 0; i < localStorage.length; i++) {
      const k = localStorage.key(i);
      if (k && k.startsWith(THUMB_PREFIX)) keys.push(k);
    }
    for (const k of keys.slice(0, Math.max(0, keys.length - THUMB_MAX))) {
      localStorage.removeItem(k);
    }
  } catch (_) {
    // Out of quota: thumbnails are decoration, so drop the whole set rather
    // than let a full localStorage break the media panel.
    try {
      const keys = [];
      for (let i = 0; i < localStorage.length; i++) {
        const k = localStorage.key(i);
        if (k && k.startsWith(THUMB_PREFIX)) keys.push(k);
      }
      for (const k of keys) localStorage.removeItem(k);
    } catch (__) { /* nothing left to do */ }
  }
}

function paintThumb(el, url) {
  const img = document.createElement("img");
  img.src = url;
  img.alt = "";
  el.appendChild(img);
}

// The localStorage copy is capped (THUMB_MAX); the in-memory map was not, and
// a long session across many projects grew it one data URL per asset. Maps
// iterate in insertion order, so the first key is the oldest capture.
function rememberThumb(id, url) {
  thumbCache.set(id, url);
  if (thumbCache.size > THUMB_MAX) thumbCache.delete(thumbCache.keys().next().value);
}

// Thumbnail captures in flight. The <video> elements are detached from the
// grid (display:none) and each holds a decoder until its frame lands; a
// refresh that rebuilds the grid while captures are pending used to leave
// them alive with no way to fire, one decoder per pending asset per refresh.
let assetVideos = [];
function forgetAssetVideo(v) {
  v.removeAttribute("src");
  v.load(); // the documented way to hand the decoder back
  const i = assetVideos.indexOf(v);
  if (i >= 0) assetVideos.splice(i, 1);
}
function releaseAssetVideos() {
  for (const v of assetVideos.slice()) forgetAssetVideo(v);
}

// The asset list is compared before it is rendered: the poll asks for it
// often, and an unchanged list must cost nothing — rebuilding meant tearing
// down every card and, per uncached thumbnail, a fresh <video> and a decoder.
// The signature is the list itself; anything that would render differently
// does, anything that would not, does not.
let assetsSig = null;
function assetSignature(pid, assets) {
  return pid + "\n" + JSON.stringify(assets);
}

// One repaint per batch: with N assets each landing at its own time, an
// unguarded renderTimeline() meant up to N full timeline redraws per refresh.
let thumbRepaintTimer = null;
function scheduleThumbRepaint() {
  if (!timelineDoc) return;
  clearTimeout(thumbRepaintTimer);
  thumbRepaintTimer = setTimeout(() => { renderTimeline(); }, 120);
}

async function refreshAssets() {
  if (!currentProject) return;
  const pid = currentProject.id;
  const { assets } = await api(`/api/v1/projects/${pid}`);
  if (projectChangedSince(pid)) return;
  const sig = assetSignature(pid, assets);
  if (sig !== assetsSig) {
    assetsSig = sig;
    releaseAssetVideos();
    const grid = $("asset-grid");
    grid.innerHTML = "";
    for (const a of assets) {
      const mb = (a.size_bytes / 1048576).toFixed(1) + " MB";
      const card = document.createElement("div");
      card.className = "asset-card";
      const thumb = document.createElement("div");
      thumb.className = "asset-thumb";
      const meta = document.createElement("div");
      meta.className = "asset-meta";
      // Untrusted by policy: filenames are user input, textContent only.
      const name = document.createElement("div");
      name.className = "asset-name";
      name.textContent = a.filename;
      name.title = a.filename;
      const sub = document.createElement("div");
      sub.className = "asset-sub";
      sub.textContent = `${fmtDur(a.duration_s)} · ${mb} · ${a.video_codec}${a.has_audio ? " + " + a.audio_codec : ""}`;
      meta.append(name, sub);
      card.append(thumb, meta);
      grid.appendChild(card);
      const held = cachedThumb(a);
      if (held) {
        rememberThumb(a.id, held);
        paintThumb(thumb, held);
        continue; // no media fetch, no decoder
      }
      // Real thumbnail: seek a client-side video to 1s and paint a frame.
      const v = document.createElement("video");
      v.muted = true;
      v.preload = "metadata";
      v.style.display = "none";
      v.src = `/api/v1/projects/${pid}/assets/${encodeURIComponent(a.id)}/file#t=1`;
      assetVideos.push(v);
      v.addEventListener("loadeddata", () => {
        try {
          const c = document.createElement("canvas");
          c.width = 184; c.height = 104;
          c.getContext("2d").drawImage(v, 0, 0, c.width, c.height);
          thumb.appendChild(c);
          const url = c.toDataURL("image/jpeg", 0.6);
          rememberThumb(a.id, url);
          storeThumb(a, url);
          forgetAssetVideo(v); // release the decoder
          // The timeline may have rendered before this capture landed (its
          // blocks read the same cache); repaint once so blocks are not dark.
          scheduleThumbRepaint();
        } catch (_) { forgetAssetVideo(v); /* frame capture is best-effort */ }
      }, { once: true });
      // An asset that will not decode must not keep its element — and its
      // retrying loader — alive either.
      v.addEventListener("error", () => forgetAssetVideo(v), { once: true });
      grid.appendChild(v);
    }
    // The transcribe/ROI picker mirrors the asset list (first = default).
    // Rebuilding it invalidates whatever the ROI status line was showing,
    // so refresh that too — after a project switch the status would
    // otherwise stay blank until the user touches the picker by hand.
    const sel = $("subs-asset");
    sel.innerHTML = "";
    for (const a of assets) {
      const o = document.createElement("option");
      o.value = a.id;
      o.textContent = a.filename;
      sel.appendChild(o);
    }
  }
  refreshROIStatus();
}

/* ---------- jobs ---------- */
// Polling must survive transient failures (serve restart, laptop sleep):
// one unhandled rejection used to stop rescheduling forever, silently
// freezing the job panel and leaving busy() buttons stuck.
let pollFailures = 0;

function renderJobs(shown) {
  const ul = $("jobs");
  ul.innerHTML = "";
  for (const j of shown) {
    const li = document.createElement("li");
    li.className = j.status;
    const pct = j.status === "running" ? ` ${Math.round((j.progress || 0) * 100)}%` : "";
    // error_message may echo hostile input (e.g. filenames): textContent only.
    const status = document.createElement("span");
    status.className = "status";
    status.textContent = `${j.status}${pct}`;
    const type = document.createElement("span");
    type.className = "type";
    type.textContent = j.type;
    const meta = document.createElement("span");
    meta.className = "meta";
    meta.textContent = j.error_message || j.id;
    li.append(status, type, meta);
    if (j.status === "running" || j.status === "queued") {
      const cancel = document.createElement("button");
      cancel.className = "cancel";
      cancel.textContent = t("Cancel");
      cancel.addEventListener("click", () => cancelJob(j.id));
      li.append(cancel);
    }
    ul.appendChild(li);
  }
}

async function refreshJobs() {
  if (!currentProject) {
    // Keep the loop alive: a deleted project must not kill polling
    // permanently (the next selection reuses this timer).
    schedulePoll(2500);
    return;
  }
  const pid = currentProject.id;
  try {
    // The server keeps every active row plus the newest finished ones up to
    // the limit (default 50); twelve are shown, and the rest of the window
    // is what lets a batch that finished between ticks still be noticed.
    const { jobs } = await api(`/api/v1/projects/${pid}/jobs?limit=20`);
    pollFailures = 0;
    if (projectChangedSince(pid)) { schedulePoll(2500); return; }
    const shown = jobs.slice(0, 12);
    // Only a visible change re-renders: ids, statuses, whole-percent progress,
    // messages. An idle poll now changes nothing on screen and touches no DOM.
    const sig = shown.map((j) => `${j.id}|${j.type}|${j.status}|${j.status === "running" ? Math.round((j.progress || 0) * 100) : ""}|${j.error_message || ""}`).join("\n");
    if (sig !== jobsSig) {
      jobsSig = sig;
      renderJobs(shown);
      // A subtitles job in the list (started anywhere — CLI, another tab)
      // means the artifacts may have just changed: refresh the panel. Once
      // per visible change, not per tick: a finished subtitles job used to
      // cost a status request on every idle poll for as long as it stayed
      // in the window.
      if (shown.some((j) => j.type === "subtitles")) refreshSubtitlesStatus();
    }
    const running = shown.some((j) => j.status === "running" || j.status === "queued");
    busy(running);
    // Assets change when work finishes — here, from the CLI, in another tab —
    // and every path that changes them leaves a job row that turned terminal.
    // A finished row the previous tick did not know is that signal; an idle
    // poll sees none and refreshes nothing (it used to refresh the asset
    // grid on every idle tick).
    if (shown.some((j) => TERMINAL.has(j.status) && !seenTerminal.has(j.id))) refreshAssetsSoon();
    seenTerminal = new Set(shown.filter((j) => TERMINAL.has(j.status)).map((j) => j.id));
    schedulePoll(running ? 800 : 2500);
  } catch (e) {
    pollFailures++;
    if (pollFailures === 5) banner(t("Lost contact with the server — retrying…"));
    schedulePoll(Math.min(2500 * pollFailures, 15000));
  }
}

async function cancelJob(jobID) {
  try {
    await post(`/api/v1/jobs/${jobID}/cancel`, {});
  } catch (e) {
    banner(tf("Cancel failed: {msg}", { msg: e.message }));
  }
  refreshJobs();
}

let assetsTimer = null;
function refreshAssetsSoon() {
  if (assetsTimer) return;
  assetsTimer = setTimeout(() => { assetsTimer = null; refreshAssets(); }, 400);
}

function schedulePoll(ms) {
  clearTimeout(pollTimer);
  // A hidden tab does not poll. The user cannot see the panel, and a laptop
  // left on a background tab used to hit serve every 2.5 s — every 800 ms
  // during a job — for nothing. Coming back visible restarts the loop with an
  // immediate refresh, so nothing shown is stale for more than a tick.
  if (document.hidden) { pollTimer = null; return; }
  pollTimer = setTimeout(refreshJobs, ms);
}

document.addEventListener("visibilitychange", () => {
  if (document.hidden) {
    clearTimeout(pollTimer);
    pollTimer = null;
    return;
  }
  refreshJobs();
  refreshHealth();
});

/* ---------- actions ---------- */
async function trigger(path, body) {
  busy(true);
  try {
    const { job_id } = await post(`/api/v1/projects/${currentProject.id}${path}`, body);
    await refreshJobs();
    watchUntilDone(jobIdOf(job_id));
  } catch (e) {
    busy(false);
    throw e; // caller renders the banner
  }
}

function jobIdOf(id) { return id; }

async function watchUntilDone(jobID) {
  // refreshJobs polls anyway; this re-enables once nothing is running.
  // A job row that is gone for good (pruned, or serve restarted mid-job)
  // must not keep this timer polling a 404 at 1Hz forever.
  const pid = currentProject && currentProject.id;
  let misses = 0;
  const timer = setInterval(async () => {
    // Same rule as the poll: a hidden tab watches nothing. The job keeps
    // running on the server; the first tick after the tab is visible sees
    // its outcome.
    if (document.hidden) return;
    let job;
    try {
      job = (await api(`/api/v1/jobs/${jobID}`)).job;
      misses = 0;
    } catch (_) {
      if (++misses < 5) return; // transient — the poll loop also retries
      clearInterval(timer);
      busy(false);
      refreshJobs();
      return;
    }
    if (["succeeded", "failed", "cancelled"].includes(job.status)) {
      clearInterval(timer);
      if (projectChangedSince(pid)) return; // A's job ending must not touch B's editor
      if (job.status === "succeeded" && job.type === "timeline") await refreshTimeline();
      if (job.status === "succeeded" && job.type === "render") showPlayer();
      if (job.status === "succeeded" && job.type === "export") await followExportRender(pid);
      if (job.type === "subtitles") await refreshSubtitlesStatus();
    }
  }, 1000);
}

// The tap's render is a row of its own — the export job queues it and
// returns, so the export row going terminal is not the reel. Follow the
// render row the tap just queued: prefer one still in flight (the child
// always is when the export row turns terminal), falling back to the first
// listed render (the endpoint is newest-first) in case it finished before we
// looked. Its success is what a player refresh means. Without this the
// player kept showing the pre-export reel — or nothing at all — while the
// jobs list already said done, which is a wrong reel a user could publish.
async function followExportRender(pid) {
  try {
    const { jobs } = await api(`/api/v1/projects/${pid}/jobs`);
    if (projectChangedSince(pid)) return;
    const render = jobs.find((j) => j.type === "render" && !["succeeded", "failed", "cancelled"].includes(j.status))
      || jobs.find((j) => j.type === "render");
    if (render) watchUntilDone(render.id);
  } catch (_) {
    // The jobs poller keeps the loop (and the busy state) alive.
  }
}

function showPlayer() {
  if (!currentProject) return;
  $("player").src = `/api/v1/projects/${currentProject.id}/render?t=${Date.now()}`;
  $("download").href = `/api/v1/projects/${currentProject.id}/render`;
}

/* ---------- preview transport ---------- */
$("btn-play").addEventListener("click", togglePlay);
function togglePlay() {
  const p = $("player");
  if (!p.src) return;
  if (p.paused) p.play().catch(() => {});
  else p.pause();
}
function fmtClock(s) {
  if (!isFinite(s)) return "0:00";
  const m = Math.floor(s / 60);
  return `${m}:${String(Math.floor(s % 60)).padStart(2, "0")}`;
}
$("player").addEventListener("timeupdate", () => {
  const p = $("player");
  $("player-time").textContent = `${fmtClock(p.currentTime)} / ${fmtClock(p.duration)}`;
});
$("player").addEventListener("play", () => { $("btn-play").textContent = "⏸"; });
$("player").addEventListener("pause", () => { $("btn-play").textContent = "▶"; });

/* ---------- timeline editing ---------- */
let timelineDoc = null;   // last fetched timeline JSON
let clipEdits = null;     // working copy of timelineDoc.tracks[0].clips
let dragIndex = -1;       // clipEdits index being dragged (HTML5 DnD reorder)
let selectedIndex = -1;   // clip open in the inspector
let timelineBeat = null;  // derived `beat` from the envelope; null = the document states no grid

// Editing history and the dirty flag. The working copy is the user's only
// copy of a trim until "Save changes" succeeds — before this the page could
// not tell a changed document from a loaded one: Save was enabled on every
// loaded timeline, switching projects dropped edits without a word, and a
// closed tab lost them. savedSig is the JSON of clipEdits as last loaded
// from the server (or saved to it); isDirty() compares against it. The undo
// stack holds pre-edit snapshots (capped), the redo stack the ones undone
// since. Both reset whenever a document is (re)loaded from the server, so
// undo never crosses a save, a refresh or a project switch.
const UNDO_LIMIT = 50;
let savedSig = null;
let undoStack = [];
let redoStack = [];

function clipSig() { return clipEdits ? JSON.stringify(clipEdits) : null; }
function isDirty() { return clipEdits !== null && savedSig !== null && clipSig() !== savedSig; }
function markSaved() { savedSig = clipEdits ? JSON.stringify(clipEdits) : null; }
function resetHistory() { savedSig = null; undoStack = []; redoStack = []; }

// rememberUndo records the state a mutation is about to replace. Pass a
// snapshot when the mutation began earlier (a drag trims on every pointermove
// and commits once on pointerup, so it captures before the first move).
function rememberUndo(snapshot) {
  const snap = snapshot !== undefined ? snapshot : clipSig();
  if (snap === null) return;
  undoStack.push(snap);
  if (undoStack.length > UNDO_LIMIT) undoStack.shift();
  redoStack = [];
}

function restoreSnapshot(snap) {
  if (snap === null) return;
  clipEdits = JSON.parse(snap);
  selectedIndex = -1;
  relayoutClips(clipEdits);
  renderTimeline();
}

function undoEdit() {
  if (!clipEdits) return;
  const cur = clipSig();
  while (undoStack.length) {
    const prev = undoStack.pop();
    if (prev === cur) continue;
    redoStack.push(cur);
    restoreSnapshot(prev);
    return;
  }
}

function redoEdit() {
  if (!clipEdits || redoStack.length === 0) return;
  const cur = clipSig();
  const next = redoStack.pop();
  undoStack.push(cur);
  restoreSnapshot(next);
}

async function refreshTimeline() {
  timelineDoc = null;
  clipEdits = null;
  dragIndex = -1;
  selectedIndex = -1;
  timelineBeat = null;
  resetHistory();
  const prev = $("clip-preview");
  if (prev) { prev.hidden = true; prev.removeAttribute("src"); prev.load(); }
  renderInspector();
  renderTimeline();
  renderFootageNote();
  renderBedNote();
  renderStyleNote();
  renderPacing(null);
  if (!currentProject) return;
  const pid = currentProject.id;
  let pacing = null;
  try {
    const env = await api(`/api/v1/projects/${pid}/timeline`);
    if (projectChangedSince(pid)) return; // stale: A's document must not become B's editing state
    timelineDoc = env.timeline;
    clipEdits = JSON.parse(JSON.stringify(timelineDoc.tracks[0].clips));
    markSaved();
    $("btn-tl-restore").hidden = !env.has_backup;
    pacing = env.pacing || null;
    timelineBeat = env.beat || null;
  } catch (_) { /* no timeline yet — expected before first generation */ }
  renderTimeline();
  renderFootageNote();
  renderBedNote();
  renderStyleNote();
  renderPacing(pacing);
}

const EPS = 1e-6;
const playDur = (c) => (c.source_end - c.source_start) / (c.speed > 0 ? c.speed : 1);

function totalDuration(clips) {
  const list = clips || clipEdits;
  if (!list || list.length === 0) return 0;
  // The reel's length is the furthest clip end, not the last row's end: the
  // working copy is reordered by drag before it is saved, and reading the
  // last row's timeline_start collapsed the ruler to that clip alone.
  let end = 0;
  for (const c of list) {
    if (c._removed) continue;
    const e = c.timeline_start + playDur(c);
    if (e > end) end = e;
  }
  return end;
}

// xfadeOverlap is the join rule in one place: an xfade shares the previous
// clip's tail with this clip's head only when the window fits both; every
// other join is back-to-back. The strip's preview and the save's layout
// must not be able to disagree about where a clip starts.
function xfadeOverlap(prev, cur) {
  const t = prev && prev.transition;
  if (!t || t.type !== "xfade") return 0;
  const d = Number(t.duration) || 0;
  if (d <= 0 || d > playDur(prev) + 1e-9 || d > playDur(cur) + 1e-9) return 0;
  return d;
}

// relayoutClips recomputes timeline_start over the kept clips, in array
// order — the same layout saveTimeline writes. Every editing mutation
// (drag reorder, trim, apply, remove) runs it, so the strip previews the
// document the save will produce. A transition whose window no longer
// fits keeps its badge until the save drops it and says so.
function relayoutClips(list) {
  if (!Array.isArray(list)) return;
  let prevEnd = 0;
  let prev = null;
  for (const c of list) {
    if (c._removed) continue;
    c.timeline_start = prev === null ? 0 : prevEnd - xfadeOverlap(prev, c);
    prevEnd = c.timeline_start + playDur(c);
    prev = c;
  }
}

// renderFootageNote tells apart the two reasons a reel came out short: the
// selector ran out of candidate rallies while seconds were still allotted
// (candidate_limit === "true"), or the budget stopped it early. The first one
// is a fact about the user's footage and has a fix they can act on; reading it
// as the second one sends them to the wrong control. Numbers come from the
// generated document, not the working copy, so manual trims cannot make the
// note claim the selector held back.
function renderFootageNote() {
  const el = $("tl-footage-note");
  if (!el) return;
  const md = (timelineDoc && timelineDoc.metadata) || {};
  const first = ((timelineDoc || {}).tracks || [])[0] || {};
  const clips = Array.isArray(first.clips) ? first.clips : [];
  const n = clips.length;
  const got = totalDuration(clips);
  const asked = Number(md.target_duration);
  if (md.candidate_limit !== "true" || !(asked > 0) || asked - got < 1 || n === 0) {
    el.hidden = true;
    el.textContent = "";
    return;
  }
  el.hidden = false;
  // One candidate and eighteen need different sentences, not just different numbers:
  // with one, "worked through every candidate it found" describes a search that never
  // happened, and the truth — there was nothing else to cut — is the useful half.
  el.textContent = String(md.candidate_events) === "1"
    ? tf("this footage offered one candidate rally and the cut took it — {got}s of the {asked}s asked for. Filling the rest needs more sources: the selector found nothing else to cut.", {
      got: got.toFixed(1), asked: Math.round(asked),
    })
    : tf("this footage offered {n} candidate rallies and the cut took {clips} of them — {got}s of the {asked}s asked for. Filling the rest needs more sources: the selector has worked through every candidate it found.", {
      n: md.candidate_events, clips: n, got: got.toFixed(1), asked: Math.round(asked),
    });
}

// renderPacing shows the shape of the reel — how many shots it is made of and how
// long they run. Selection accuracy says nothing about that: the same picks read
// identically whether they land as one long stretch or as many short cuts, and
// short-form practice lives or dies by the difference. The numbers come from the
// server's measurement of the stored document (the same function the CLI line
// uses), so this chip and that line cannot tell two stories about one reel. It
// describes what is saved, not the unsaved trims in the strip above it.
function renderPacing(p) {
  const el = $("tl-pacing");
  if (!el) return;
  const shots = Number(p && p.shots) || 0;
  if (shots < 1) {
    el.hidden = true;
    el.textContent = "";
    return;
  }
  const args = {
    shots,
    mean: (Number(p.mean_seconds) || 0).toFixed(1),
    median: (Number(p.median_seconds) || 0).toFixed(1),
    longest: (Number(p.longest_seconds) || 0).toFixed(1),
  };
  if (Number(p.scored_shots) > 0) {
    args.hook = (Number(p.hook_seconds) || 0).toFixed(1);
    el.textContent = tf("{shots} shots · mean {mean}s · median {median}s · longest {longest}s · best shot starts at {hook}s", args);
  } else {
    // A hand-edited document has no scores in it, so there is no "best shot" to
    // place — reporting one at 0.0s would be an invention. The sentence says so
    // rather than quietly going short, which would read as the same claim.
    el.textContent = tf("{shots} shots · mean {mean}s · median {median}s · longest {longest}s · no shot is scored in this document", args);
  }
  el.hidden = false;
}

// renderStyleNote names the preset that shaped the saved reel — and, when the
// one-tap export's degeneracy fallback fired, which style's work it replaced.
// Both facts come from the saved document (metadata.style / metadata.style_fallback),
// not from anything this page asked for: a reel built by the CLI, or rebuilt
// under another preset, says so here because the document is what says it.
// No style key means nothing can be claimed — the note stays hidden rather
// than guessing from the picker's current selection.
function renderStyleNote() {
  const el = $("tl-style");
  if (!el) return;
  const md = (timelineDoc && timelineDoc.metadata) || {};
  const style = md.style;
  if (!style) {
    el.hidden = true;
    el.textContent = "";
    return;
  }
  const from = md.style_fallback;
  if (from) {
    el.textContent = tf("the default style ({from}) cut a degenerate reel — rebuilt with {style}", { from, style });
  } else {
    el.textContent = tf("reel built by the {style} style", { style });
  }
  el.hidden = false;
}

// renderBedNote states what the saved document actually chose for music, in four
// distinguishable situations rather than one: a bed whose beat the cuts followed, a
// bed whose beat was measured and still moved nothing (every end was already
// pinned — a scoreboard, a length rule), a bed whose audio held no grid the
// estimator would believe, and no bed at all with snapping that came from the
// source's own pulse. Collapsing those into "music: on" is how a user learns the
// wrong lesson about their own footage.
function renderBedNote() {
  const el = $("tl-bed");
  if (!el) return;
  const md = (timelineDoc && timelineDoc.metadata) || {};
  const first = ((timelineDoc || {}).tracks || [])[0] || {};
  const clips = Array.isArray(first.clips) ? first.clips : [];
  const snapped = clips.filter(c => c.metadata && c.metadata.beat).length;
  const total = clips.length;
  const args = { n: snapped, total };
  if (md.music) {
    args.name = String(md.music).split(/[\\/]/).pop();
    args.bpm = (Number(md.music_bpm) || 0).toFixed(2);
    if (snapped > 0) {
      el.textContent = tf("music bed “{name}” at {bpm} BPM · {n} of {total} cuts landed on its beat", args);
    } else if (Number(md.music_bpm) > 0) {
      el.textContent = tf("music bed “{name}” at {bpm} BPM · its beat was measured, and no cut needed to move to it", args);
    } else {
      el.textContent = tf("music bed “{name}” plays under the reel · its audio had no beat a grid could be believed in", args);
    }
    el.hidden = false;
    return;
  }
  if (snapped > 0) {
    el.textContent = tf("{n} of {total} cuts landed on the source audio's own beat", args);
    el.hidden = false;
    return;
  }
  el.hidden = true;
  el.textContent = "";
}

// renderTimeline draws the visual strip: a time ruler, one block per clip
// (width ∝ timeline duration), a transition badge on every join, and the
// playhead. Click selects (→ inspector), drag reorders, edge handles trim.
function renderTimeline() {
  const strip = $("tl-strip");
  strip.innerHTML = "";
  const has = Array.isArray(clipEdits) && clipEdits.length > 0;
  // Save wakes only for a changed document (a freshly loaded timeline has
  // nothing to save), and the status beside the buttons says so in words —
  // the dirty state has to be visible before the user loses it.
  const dirty = isDirty();
  $("btn-tl-save").disabled = !clipEdits || !dirty;
  $("btn-tl-reset").disabled = !clipEdits;
  $("tl-status").textContent = dirty ? t("unsaved changes — Ctrl+Z to undo") : "";
  if (!has) $("btn-tl-restore").hidden = true;
  if (!has) {
    const empty = document.createElement("div");
    empty.className = "tl-empty";
    empty.textContent = timelineDoc === null ? t("generate a timeline (step 2) to start editing") : t("every clip removed — save to empty it, or Reset");
    strip.appendChild(empty);
    renderInspector();
    return;
  }

  const total = Math.max(totalDuration(), 0.001);
  const w = strip.clientWidth || 800;
  const px = (t) => (t / total) * (w - 4) + 2;

  const ruler = document.createElement("div");
  ruler.className = "tl-ruler";
  const tickStep = niceTick(total);
  for (let t = 0; t <= total; t += tickStep) {
    const tick = document.createElement("div");
    tick.className = "tick";
    tick.style.left = px(t) + "px";
    tick.textContent = fmtClock(t);
    tick.addEventListener("click", (e) => { e.stopPropagation(); seekPreviewTo(t); });
    ruler.appendChild(tick);
  }
  // Beat ticks: the grid the saved document states it was cut against, already
  // mapped into output time by the server (timelineBeat.ticks) — the page draws
  // the numbers it was served and never re-derives a grid from the BPM, so the
  // marks cannot drift from the cut the document actually made. They describe
  // the saved document, like the pacing chip: an unsaved trim moves the clips,
  // not the grid that was cut against.
  if (timelineBeat && Array.isArray(timelineBeat.ticks)) {
    for (const at of timelineBeat.ticks) {
      const b = document.createElement("div");
      b.className = "tl-beat";
      b.style.left = px(at) + "px";
      b.title = tf("beat at {t}", { t: fmtClock(at) });
      b.addEventListener("click", (e) => { e.stopPropagation(); seekPreviewTo(at); });
      ruler.appendChild(b);
    }
  }
  strip.appendChild(ruler);

  const track = document.createElement("div");
  track.className = "tl-track";
  strip.appendChild(track);

  clipEdits.forEach((c, i) => {
    if (c._removed) return;
    const startX = px(c.timeline_start);
    const endX = px(c.timeline_start + playDur(c));
    const block = document.createElement("div");
    block.className = "tl-clip" + (i === selectedIndex ? " selected" : "");
    block.style.left = startX + "px";
    block.style.width = Math.max(endX - startX, 24) + "px";
    block.draggable = true;

    const thumb = document.createElement("div");
    thumb.className = "thumb";
    if (thumbCache.has(c.asset_id)) {
      thumb.style.backgroundImage = `url(${thumbCache.get(c.asset_id)})`;
    }
    const lbl = document.createElement("div");
    lbl.className = "lbl";
    const asset = (timelineDoc.tracks[0].clips.find((o) => o.asset_id === c.asset_id) || {});
    const nm = document.createElement("div");
    nm.className = "name";
    nm.textContent = asset.source || tf("clip {n}", { n: i + 1 });
    const sub = document.createElement("div");
    sub.className = "sub";
    sub.textContent = `${fmtClock(c.source_start)}–${fmtClock(c.source_end)} @${c.speed}x`;
    lbl.append(nm, sub);
    block.append(thumb, lbl);

    const hL = document.createElement("div");
    hL.className = "trimL";
    hL.title = t("drag to trim the head");
    const hR = document.createElement("div");
    hR.className = "trimR";
    hR.title = t("drag to trim the tail");
    block.append(hL, hR);

    block.addEventListener("click", (e) => {
      if (e.target.classList.contains("trimL") || e.target.classList.contains("trimR")) return;
      selectClip(i);
    });
    block.addEventListener("dragstart", (e) => {
      dragIndex = i;
      block.classList.add("dragging");
      e.dataTransfer.effectAllowed = "move";
      try { e.dataTransfer.setData("text/plain", String(i)); } catch (_) { /* IE-style targets */ }
    });
    block.addEventListener("dragend", () => block.classList.remove("dragging"));
    block.addEventListener("dragover", (e) => {
      e.preventDefault();
      e.dataTransfer.dropEffect = "move";
      block.classList.toggle("tl-drop-hint", dragIndex >= 0 && dragIndex !== i);
    });
    block.addEventListener("dragleave", () => block.classList.remove("tl-drop-hint"));
    block.addEventListener("drop", (e) => {
      e.preventDefault();
      block.classList.remove("tl-drop-hint");
      if (dragIndex < 0 || dragIndex === i) return;
      rememberUndo();
      const [moved] = clipEdits.splice(dragIndex, 1);
      clipEdits.splice(i, 0, moved);
      if (selectedIndex === dragIndex) selectedIndex = i;
      else if (dragIndex < selectedIndex && selectedIndex <= i) selectedIndex--;
      else if (i <= selectedIndex && selectedIndex < dragIndex) selectedIndex++;
      dragIndex = -1;
      relayoutClips(clipEdits);
      renderTimeline();
    });
    attachTrim(block, hL, hR, i, -1, px, total);
    attachTrim(block, hR, hL, i, +1, px, total);
    track.appendChild(block);
  });

  // Transition badges on every join (the join belongs to the LEFT clip).
  for (let i = 1; i < clipEdits.length; i++) {
    const prev = clipEdits[i - 1];
    if (prev._removed) continue;
    // `tr` not `t`: the global translator is t(); this loop's transition
    // must not shadow it (the old name collided when i18n landed).
    const tr = prev.transition;
    const kind = tr && tr.type !== "cut" ? tr.type : "cut";
    const badge = document.createElement("div");
    badge.className = "tl-join";
    badge.style.left = px(clipEdits[i].timeline_start) + "px";
    const k = document.createElement("span");
    k.className = "k";
    k.textContent = { xfade: "⤬", fade: "◐" }[kind] || "|";
    const lbl = document.createElement("span");
    lbl.textContent = kind === "xfade" ? `${(tr.duration || 0).toFixed(1)}s` : t(kind);
    badge.append(k, lbl);
    badge.title = tf("{kind} join — select the previous clip to edit it", { kind });
    badge.addEventListener("click", (e) => { e.stopPropagation(); selectClip(i - 1); });
    track.appendChild(badge);
  }

  const playhead = document.createElement("div");
  playhead.className = "tl-playhead";
  playhead.id = "tl-playhead";
  track.appendChild(playhead);
  renderInspector();
}

// niceTick picks a human ruler step so ~6-12 ticks fit any duration.
function niceTick(total) {
  const steps = [0.5, 1, 2, 5, 10, 15, 30, 60, 120, 300, 600];
  for (const s of steps) if (total / s <= 12) return s;
  return 900;
}

// attachTrim wires one edge handle: dragging adjusts the clip's source
// range (in/out). dir −1 = head (source_start), +1 = tail (source_end).
function attachTrim(block, handle, other, i, dir, px, total) {
  handle.addEventListener("pointerdown", (e) => {
    e.preventDefault();
    e.stopPropagation();
    const strip = $("tl-strip");
    const startX = e.clientX;
    const clip = clipEdits[i];
    const orig = dir < 0 ? clip.source_start : clip.source_end;
    const before = clipSig();
    const secsPerPx = total / Math.max(strip.clientWidth, 1);
    // One render per frame, not per pointer event: a drag delivers several
    // pointermoves per frame and each one rebuilt the whole strip.
    let frame = null;
    const move = (ev) => {
      const dt = (ev.clientX - startX) * secsPerPx * (clip.speed > 0 ? clip.speed : 1);
      let v = orig + dir * dt;
      if (dir < 0) {
        v = Math.max(0, Math.min(v, clip.source_end - 0.1));
        clip.source_start = v;
      } else {
        v = Math.max(clip.source_start + 0.1, v);
        clip.source_end = v;
      }
      if (frame === null) frame = requestAnimationFrame(() => { frame = null; renderTimeline(); });
    };
    const up = () => {
      window.removeEventListener("pointermove", move);
      window.removeEventListener("pointerup", up);
      if (frame !== null) { cancelAnimationFrame(frame); frame = null; }
      relayoutClips(clipEdits);
      if (clipSig() !== before) rememberUndo(before);
      renderTimeline();
    };
    window.addEventListener("pointermove", move);
    window.addEventListener("pointerup", up);
  });
}

function selectClip(i) {
  selectedIndex = i;
  renderTimeline();
}

function seekPreviewTo(t) {
  // Find the clip covering timeline position t and play its source there.
  for (let i = 0; i < (clipEdits || []).length; i++) {
    const c = clipEdits[i];
    if (c._removed) continue;
    const end = c.timeline_start + playDur(c);
    if (t >= c.timeline_start - EPS && t <= end + EPS) {
      selectClip(i);
      playClipAt(c, c.source_start + (t - c.timeline_start) * (c.speed > 0 ? c.speed : 1));
      return;
    }
  }
}

// previewClip plays the clip's source media from its start offset in the
// editor preview player. The media URL is the project-scoped asset endpoint
// (DB-registered path only — no client-supplied paths).
function previewClip(c) { playClipAt(c, c.source_start); }

function playClipAt(c, sourceAt) {
  const video = $("clip-preview");
  if (!video || !currentProject || !c.asset_id) return;
  video.hidden = false;
  // Play the preview at the clip's speed: the strip's playhead multiplies
  // currentTime by speed, and a preview stuck at 1× drifted from it on every
  // retimed clip. HTMLMediaElement rejects rates outside its supported range,
  // so clamp to the spec's safe band and keep the exception local.
  const rate = c.speed > 0 ? c.speed : 1;
  try { video.playbackRate = Math.min(Math.max(rate, 0.0625), 16); } catch (_) { /* unsupported rate */ }
  if (!video.src.includes(`/assets/${encodeURIComponent(c.asset_id)}/`)) {
    video.src = `/api/v1/projects/${currentProject.id}/assets/${encodeURIComponent(c.asset_id)}/file`;
  }
  const seek = () => {
    if (isFinite(sourceAt) && sourceAt > 0) {
      try { video.currentTime = sourceAt; } catch (_) { /* not seekable yet */ }
    }
    video.play().catch(() => { /* autoplay policies — user can press play */ });
  };
  if (video.readyState >= 1) seek();
  else video.addEventListener("loadedmetadata", seek, { once: true });
}

// The playhead mirrors the per-clip preview's position over the strip, and
// the preview stops at the clip's out point: the element plays the source
// file, which runs past source_end into footage the reel cuts away — stopping
// there is what makes the trim preview the clip that will actually render.
$("clip-preview").addEventListener("timeupdate", () => {
  const video = $("clip-preview");
  if (!clipEdits || selectedIndex < 0) return;
  const c = clipEdits[selectedIndex];
  if (!c) return;
  if (c.source_end > 0 && video.currentTime >= c.source_end) {
    video.pause();
  }
  const ph = document.getElementById("tl-playhead");
  if (!ph) return;
  const strip = document.getElementById("tl-strip");
  const total = Math.max(totalDuration(), 0.001);
  const shown = c.source_end > 0 ? Math.min(video.currentTime, c.source_end) : video.currentTime;
  const p = c.timeline_start + shown * (c.speed > 0 ? c.speed : 1);
  ph.style.left = (p / total) * (strip.clientWidth - 4) + 2 + "px";
});

/* ---------- inspector ---------- */
function renderInspector() {
  const empty = $("insp-empty");
  const box = $("insp-clip");
  if (selectedIndex < 0 || !clipEdits || !clipEdits[selectedIndex]) {
    box.innerHTML = "";
    box.hidden = true;
    empty.hidden = false;
    return;
  }
  empty.hidden = true;
  box.hidden = false;
  const c = clipEdits[selectedIndex];
  box.innerHTML = "";

  const name = document.createElement("h3");
  name.textContent = tf("Clip {n}", { n: selectedIndex + 1 });
  box.appendChild(name);

  const stat = (k, v) => {
    const row = document.createElement("div");
    row.className = "insp-stat";
    const key = document.createElement("span");
    key.textContent = k;
    const val = document.createElement("b");
    val.textContent = v;
    row.append(key, val);
    return row;
  };
  box.appendChild(stat(t("timeline in"), fmtClock(c.timeline_start)));
  box.appendChild(stat(t("duration"), playDur(c).toFixed(1) + "s"));
  if (c.metadata && c.metadata.score !== undefined) {
    box.appendChild(stat(t("score"), String(c.metadata.score)));
    if (c.metadata.reason) box.appendChild(stat(t("why"), String(c.metadata.reason)));
    // Only present when a scoreboard boundary shaped this clip's end; the
    // absence is as informative as the presence.
    if (c.metadata.point_end) box.appendChild(stat(t("ends at point"), String(c.metadata.point_end)));
  }
  // Only present when an roi window could not hold the region (builder or hand
  // pick alike — both store the same claim); the absence says the framing
  // fitted or never promised to.
  if (c.metadata && c.metadata.framing_fit) {
    box.appendChild(stat(t("framing fit"), String(c.metadata.framing_fit)));
  }

  const grid = document.createElement("div");
  grid.className = "insp-grid";
  const field = (label, type, value, attrs) => {
    const l = document.createElement("label");
    const s = document.createElement("span");
    s.textContent = label;
    const input = document.createElement("input");
    input.type = type;
    input.value = value;
    Object.assign(input, attrs || {});
    l.append(s, input);
    grid.appendChild(l);
    return input;
  };
  const inTrim = field(t("trim in (s)"), "number", c.source_start.toFixed(2), { step: "0.1", min: "0" });
  const outTrim = field(t("trim out (s)"), "number", c.source_end.toFixed(2), { step: "0.1" });
  const speed = field(t("speed (×)"), "number", String(c.speed), { step: "0.05", min: "0.1", max: "4" });
  const volume = field(t("volume (0–1)"), "number", String(c.volume), { step: "0.05", min: "0", max: "1" });
  box.appendChild(grid);

  // Transition editor: applies to the join AFTER this clip (server side the
  // transition rides the left clip). cut | fade | xfade + duration.
  // `tr` not `t` — the global translator owns the name t().
  const tr = c.transition || { type: "cut", duration: 0 };
  const trow = document.createElement("label");
  trow.className = "field";
  const tspan = document.createElement("span");
  tspan.textContent = t("transition to next clip");
  const tsel = document.createElement("select");
  for (const [v, label] of [["cut", t("cut (hard join)")], ["fade", t("fade (through black)")], ["xfade", t("crossfade (xfade)")]]) {
    const o = document.createElement("option");
    o.value = v; o.textContent = label;
    if (tr.type === v) o.selected = true;
    tsel.appendChild(o);
  }
  trow.append(tspan, tsel);
  const tdur = field(t("xfade duration (s)"), "number", (tr.duration || 0).toFixed(2), { step: "0.1", min: "0" });
  box.appendChild(trow);
  // field() hangs the input inside a label in the grid; moving the bare input
  // would strand that text as decoration — the label travels with its control,
  // styled like the transition row above it.
  const tdurLabel = tdur.parentElement;
  tdurLabel.className = "field";
  box.appendChild(tdurLabel);

  // Camera motion (运镜) for this one clip. The page names the mode and stores what
  // comes back; the arithmetic stays on the server, because the reel builder and the
  // picker must not hold two versions of what "drift" means.
  const mrow = document.createElement("label");
  mrow.className = "field";
  const mspan = document.createElement("span");
  mspan.textContent = t("camera motion");
  const msel = document.createElement("select");
  const clipFraming = (c.metadata && c.metadata.framing) || "none";
  for (const [v, label] of [["none", t("still (whole frame)")],
                            ["punch_in", t("punch in")],
                            ["drift", t("drift across the frame")],
                            ["roi", t("follow the region")]]) {
    const o = document.createElement("option");
    o.value = v; o.textContent = label;
    if (clipFraming === v) o.selected = true;
    msel.appendChild(o);
  }
  mrow.append(mspan, msel);
  box.appendChild(mrow);

  const apply = document.createElement("div");
  apply.className = "insp-row";
  const btnApply = document.createElement("button");
  btnApply.textContent = t("Apply");
  btnApply.className = "primary";
  btnApply.addEventListener("click", async () => {
    const ns = parseFloat(inTrim.value), ne = parseFloat(outTrim.value);
    if (!isFinite(ns) || !isFinite(ne) || ns < 0 || ne <= ns) {
      banner(t("Trim rejected: out must be after in"));
      return;
    }
    rememberUndo();
    c.source_start = ns;
    c.source_end = ne;
    const sp = parseFloat(speed.value);
    if (isFinite(sp) && sp >= 0.1 && sp <= 4) c.speed = sp;
    const vol = parseFloat(volume.value);
    if (isFinite(vol) && vol >= 0 && vol <= 1) c.volume = vol;
    const tt = tsel.value;
    const td = parseFloat(tdur.value) || 0;
    if (tt === "cut") delete c.transition;
    else c.transition = { type: tt, duration: tt === "xfade" ? td : (td || 0) };
    const mode = msel.value;
    if (mode !== clipFraming) {
      // Geometry and its claim travel together: a clip that carries a window
      // without saying so, or the word without one, is the mismatch the style
      // layer's own tests refuse to produce.
      try {
        const res = await post(`/api/v1/projects/${currentProject.id}/motion/plan`,
          { mode, asset: c.asset_id, ordinal: selectedIndex });
        if (res.motion) {
          c.motion = res.motion;
          c.metadata = Object.assign({}, c.metadata, { framing: res.framing });
          // The fit claim travels with the pick, exactly as the builder's
          // framing_fit does: present only when the window could not hold the
          // region, gone the moment a pick manages it or the window is gone.
          // The note is the server's sentence, passed through like every other
          // server-written reason on this page.
          const rest = Object.assign({}, c.metadata);
          if (res.fit && res.fit.fitted === false && res.fit.note) {
            rest.framing_fit = res.fit.note;
          } else {
            delete rest.framing_fit;
          }
          c.metadata = rest;
        } else {
          delete c.motion;
          if (c.metadata) {
            const rest = Object.assign({}, c.metadata);
            delete rest.framing;
            delete rest.framing_fit;
            c.metadata = rest;
          }
        }
      } catch (e) {
        banner(tf("The motion pick failed: {msg}", { msg: e.message }));
        return;
      }
    }
    relayoutClips(clipEdits);
    renderTimeline();
  });
  const btnPreview = document.createElement("button");
  btnPreview.textContent = t("▶ preview");
  btnPreview.addEventListener("click", () => previewClip(c));
  const btnRemove = document.createElement("button");
  btnRemove.textContent = c._removed ? t("undo remove") : t("remove");
  btnRemove.className = "danger";
  btnRemove.addEventListener("click", () => {
    rememberUndo();
    c._removed = !c._removed;
    selectedIndex = -1;
    relayoutClips(clipEdits);
    renderTimeline();
  });
  apply.append(btnApply, btnPreview, btnRemove);
  box.appendChild(apply);

  const note = document.createElement("div");
  note.className = "insp-note";
  note.textContent = t("applies to the working copy — “Save changes” writes it to the server (revision-checked).");
  box.appendChild(note);
}

async function restoreBackup() {
  if (!currentProject) return;
  try {
    await api(`/api/v1/projects/${currentProject.id}/timeline/restore-backup`, { method: "POST" });
    banner(t("Timeline backup restored (the regenerated version is now the backup)"));
    await refreshTimeline();
  } catch (e) { banner(tf("Restore failed: {msg}", { msg: e.message })); }
}

async function saveTimeline() {
  if (!currentProject || !timelineDoc) return;
  const kept = clipEdits.filter(c => !c._removed);
  if (kept.length === 0) { banner(t("Cannot save: every clip is removed")); return; }
  const doc = JSON.parse(JSON.stringify(timelineDoc));
  // Optimistic concurrency: send the revision we read; a mismatch (another
  // tab saved, or the timeline was regenerated) is refused with 409.
  doc.revision = timelineDoc.revision || 0;
  // The document carries the layout the strip already previews — relayoutClips
  // is the same rule every editing mutation runs, so the save cannot disagree
  // with what the user saw when they decided to save.
  relayoutClips(kept);
  const outs = kept.map((c, i) => {
    const copy = { ...c };
    delete copy._removed;
    copy.id = `clip_${i + 1}`;
    return copy;
  });
  // The join between kept[i-1] and kept[i] is described by the PREVIOUS
  // clip's transition. An xfade whose blend window no longer fits both clips
  // (reordering can change the neighbors) is degraded loudly — counted and
  // named in the banner — instead of silently stripping every transition.
  // A trailing xfade has nothing to blend with (the renderer would refuse
  // the save) — degraded too.
  let dropped = 0;
  outs.forEach((copy, i) => {
    const t = copy.transition;
    if (!t || t.type !== "xfade") return;
    if (i === outs.length - 1 || xfadeOverlap(copy, outs[i + 1]) === 0) {
      dropped++;
      delete copy.transition;
    }
  });
  doc.tracks[0].clips = outs;
  try {
    const resp = await fetch(`/api/v1/projects/${currentProject.id}/timeline`, authed({
      method: "PUT",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(doc),
    }));
    const body = await resp.json();
    if (!resp.ok) {
      // A 409 has two causes — the saved document moved under this window, or the
      // document being sent never carried a revision at all — and the server is the
      // one that knows which. Quote it; what only the UI can add is the name of the
      // button that recovers.
      banner(resp.status === 409
        ? tf("Save rejected: {msg} — in this window, press Reset to start again from the saved document", { msg: body.message || resp.statusText })
        : tf("Save rejected: {msg}", { msg: body.message || resp.statusText }));
      return;
    }
    timelineDoc.revision = body.revision;
    const droppedMsg = dropped
      ? tf(" — {n} transition(s) dropped (their joins no longer fit)", { n: dropped })
      : "";
    banner(tf("Timeline saved ({n} clips)", { n: body.clips }) + droppedMsg);
    await refreshTimeline();
  } catch (e) { banner(tf("Save failed: {msg}", { msg: e.message })); }
}

$("btn-tl-save").addEventListener("click", saveTimeline);
$("btn-tl-restore").addEventListener("click", restoreBackup);
$("btn-tl-reset").addEventListener("click", refreshTimeline);

/* ---------- keyboard ---------- */
document.addEventListener("keydown", (e) => {
  const typing = /^(input|select|textarea)$/i.test(e.target.tagName);
  if (e.key === "Escape") { closeProjMenu(); return; }
  if (typing) return;
  if (e.key === " ") { e.preventDefault(); togglePlay(); return; }
  if ((e.key === "Delete" || e.key === "Backspace") && selectedIndex >= 0 && clipEdits) {
    e.preventDefault();
    const c = clipEdits[selectedIndex];
    if (c) { rememberUndo(); c._removed = !c._removed; }
    selectedIndex = -1;
    renderTimeline();
    return;
  }
  if ((e.ctrlKey || e.metaKey) && !e.altKey && e.key.toLowerCase() === "z") {
    e.preventDefault();
    if (e.shiftKey) redoEdit(); else undoEdit();
    return;
  }
  if ((e.ctrlKey || e.metaKey) && !e.altKey && e.key.toLowerCase() === "y") {
    e.preventDefault();
    redoEdit();
    return;
  }
  if ((e.ctrlKey || e.metaKey) && e.key.toLowerCase() === "s") {
    e.preventDefault();
    if (!$("btn-tl-save").disabled) saveTimeline();
  }
});

// Leaving the page with unsaved trims asks first — the browser's own dialog
// is the only one that can still stop a close.
window.addEventListener("beforeunload", (e) => {
  if (!isDirty()) return;
  e.preventDefault();
  e.returnValue = "";
});

/* ---------- wiring ---------- */
$("delete-project").addEventListener("click", deleteProject);

/* ---------- subtitles (AI sidecar) ---------- */
async function refreshSubtitlesStatus() {
  const status = $("subs-status");
  const links = $("subs-links");
  const previewBtn = $("btn-subs-preview");
  const restyleBtn = $("btn-subs-restyle");
  const transcript = $("subs-transcript");
  const hideTranscript = () => { transcript.hidden = true; transcript.textContent = ""; };
  if (!currentProject) {
    status.textContent = ""; links.innerHTML = "";
    previewBtn.hidden = true; restyleBtn.hidden = true; hideTranscript();
    return;
  }
  const pid = currentProject.id;
  try {
    const st = await api(`/api/v1/projects/${pid}/subtitles`);
    if (projectChangedSince(pid)) return; // stale: panel belongs to the new project now
    if (!st.srt && !st.ass) {
      status.textContent = t("none yet — transcribe to create");
      links.innerHTML = "";
      previewBtn.hidden = true; restyleBtn.hidden = true; hideTranscript();
      checkAISidecar(status);
      return;
    }
    // The frame the styled file was laid out for is a fact the server now reports,
    // and a caption box sized for another shape is a defect the user should see
    // before the render, not after. The button appears only when the words are still
    // on disk to be laid out again: without them there is nothing to offer but a
    // transcription, which is the Transcribe button's job.
    restyleBtn.hidden = !(st.mismatch && st.transcript);
    if (st.media_stale) {
      // The frame may match and the words still be from another clip: nothing here can
      // fix that, so the panel says who can. What it does *not* do is take the download
      // links away — the early return this replaced left a user looking at a stale
      // transcript with no way to fetch the files they could still read.
      status.textContent = t("captions were transcribed from other media — transcribe again");
    } else {
      status.textContent = st.mismatch
        ? tf("captions styled for {styled}, reel is {reel}", { styled: st.styled_frame, reel: st.reel_frame })
        : (st.ass
          ? (st.karaoke ? t("srt + karaoke ass ready") : t("srt + styled ass ready"))
          : t("srt ready"));
    }
    const base = `/api/v1/projects/${currentProject.id}/subtitles/file?format=`;
    links.innerHTML = "";
    for (const [fmt, ok] of [["srt", st.srt], ["ass", st.ass]]) {
      if (!ok) continue;
      const a = document.createElement("a");
      a.href = base + fmt;
      a.download = "";
      a.textContent = tf("download .{fmt}", { fmt });
      links.appendChild(a);
    }
    previewBtn.hidden = !st.srt;
    if (!st.srt) hideTranscript();
  } catch (_) { status.textContent = t("status unavailable"); }
}

// checkAISidecar appends the configured-sidecar state to a status line:
// health reports only whether a sidecar binary resolves (LookPath, no
// process spawn) — the user-facing hint for "you need to configure AI".
async function checkAISidecar(statusEl) {
  try {
    const h = await api("/api/v1/health");
    if (h.ai_sidecar === "missing" && statusEl) {
      statusEl.textContent += " · " + t("no AI sidecar — set workers.ai_bin or install xcut-ai on PATH");
    }
  } catch (_) { /* health already handled elsewhere */ }
}

$("btn-subs-preview").addEventListener("click", async () => {
  const transcript = $("subs-transcript");
  if (!transcript.hidden) { transcript.hidden = true; return; }
  if (!currentProject) return;
  const pid = currentProject.id;
  try {
    const resp = await fetch(`/api/v1/projects/${pid}/subtitles/file?format=srt`);
    if (projectChangedSince(pid)) return; // stale: do not render A's transcript under B
    if (!resp.ok) throw new Error(`${resp.status}: ${resp.statusText}`);
    transcript.textContent = srtToText(await resp.text()); // untrusted: textContent only
    transcript.hidden = false;
  } catch (e) { banner(tf("Preview failed: {msg}", { msg: e.message })); }
});

function srtToText(srt) {
  return srt.replace(/\r/g, "")
    .split("\n\n")
    .map((b) => b.split("\n")
      .filter((l) => l.trim() && !/^\d+$/.test(l.trim()) && !l.includes("-->"))
      .join(" "))
    .filter(Boolean)
    .join("\n");
}

$("btn-subs-restyle").addEventListener("click", async () => {
  if (!currentProject) return;
  const pid = currentProject.id;
  busy(true);
  try {
    await api(`/api/v1/projects/${pid}/subtitles/restyle`, { method: "POST" });
    if (projectChangedSince(pid)) return; // the answer belongs to a project no longer shown
    // A queued job, not the new frame: the re-lay writes the same file a transcription
    // does, so it goes through the queue that keeps those two apart. The job poller
    // already refreshes this panel when a subtitles job ends, which is where the
    // after-the-write sentence comes from.
    $("subs-status").textContent = t("captions re-lay queued");
    $("btn-subs-restyle").hidden = true;
  } catch (e) {
    banner(tf("Re-lay failed: {msg}", { msg: e.message }));
  } finally { busy(false); }
});

$("btn-subtitles").addEventListener("click", async () => {
  try {
    await trigger("/subtitles", { asset: $("subs-asset").value || undefined });
    banner(t("Transcription queued — status updates when the job finishes"));
  } catch (e) { banner(tf("Transcribe failed: {msg}", { msg: e.message })); busy(false); }
});

/* ---------- region editor (court ROI / scoreboard) ---------- */
/* Two normalized rects (0..1) stored per SOURCE:
 *   assets.motion_roi  — the court area, which part of the frame the motion
 *                        signal should look at (overrides the style's rect);
 *   assets.score_crop  — the score overlay, whose changes mark finished points.
 * The court rect is read by the timeline directly; the scoreboard rect is only
 * an intent — measuring it runs the AI sidecar, which belongs to the analyze
 * job, so saving here reports "region stored" and the boundaries show up after
 * the next analyze run. */
let roiRect = null;      // {x,y,w,h} drawn but not yet saved
let roiAssetId = null;   // asset whose frame is on display

function roiStyleName() { return $("style").value; }
function roiAsset() { return $("subs-asset").selectedOptions[0] || null; }
// "roi" (court) or "score" (scoreboard): the same picker, the same drag code,
// two endpoints that take the same rectangle shape.
function roiTarget() {
  const v = $("roi-target").value;
  return v === "score" || v === "spot" ? v : "roi";
}
function roiIsScore() { return roiTarget() === "score"; }
function roiIsSpot() { return roiTarget() === "spot"; }
function roiUrl(assetValue) {
  // The spot endpoint is spelled player-spot; roi and score name themselves.
  const t = roiTarget();
  return `/api/v1/projects/${currentProject.id}/assets/${assetValue}/${t === "spot" ? "player-spot" : t}`;
}

function fmtROI(label, roi) {
  return tf(label, { x: roi.x.toFixed(2), y: roi.y.toFixed(2), w: roi.w.toFixed(2), h: roi.h.toFixed(2) });
}

function fmtCrop(crop) {
  return crop.map((v) => v.toFixed(2)).join(", ");
}

async function refreshROIStatus() {
  const status = $("roi-status");
  const clearBtn = $("btn-roi-clear");
  const asset = roiAsset();
  const target = roiTarget();
  const assetValue = asset.value;
  // The branches are separate requests, so whichever resolves last wins the
  // label — wrong when the user switched target OR asset in between (a
  // target switch and an asset switch each fire this function again).
  const stale = () => target !== roiTarget() || assetValue !== roiAsset().value;
  const tgt = roiTarget();
  $("roi-hint-court").hidden = tgt !== "roi";
  $("roi-hint-score").hidden = tgt !== "score";
  $("roi-hint-spot").hidden = tgt !== "spot";
  $("roi-tag-motion").hidden = tgt !== "roi";
  $("roi-tag-score").hidden = tgt !== "score";
  $("roi-tag-spot").hidden = tgt !== "spot";
  $("btn-roi-label-court").hidden = tgt !== "roi";
  $("btn-roi-label-score").hidden = tgt !== "score";
  $("btn-roi-label-spot").hidden = tgt !== "spot";
  if (!currentProject || !asset) { status.textContent = ""; clearBtn.hidden = true; return; }
  const pid = currentProject.id;
  try {
    if (roiIsSpot()) {
      const own = await api(`/api/v1/projects/${pid}/assets/${asset.value}/player-spot`);
      if (projectChangedSince(pid) || stale()) return;
      const spot = own.spot;
      clearBtn.hidden = !spot;
      if (spot && spot.bins && spot.bins.length > 0) {
        status.textContent = tf("player spot {crop} at {at}s — your signature is measured",
          { crop: fmtCrop(spot.rect), at: Number(spot.at).toFixed(1) });
      } else if (spot) {
        status.textContent = tf("player spot {crop} at {at}s stored — run analyze to measure your signature",
          { crop: fmtCrop(spot.rect), at: Number(spot.at).toFixed(1) });
      } else {
        status.textContent = t("no player spot");
      }
      return;
    }
    if (target === "score") {
      const own = await api(`/api/v1/projects/${pid}/assets/${asset.value}/score`);
      if (projectChangedSince(pid) || stale()) return;
      clearBtn.hidden = !own.crop;
      if (own.marks > 0 && own.stale) {
        status.textContent = tf("{n} boundaries from an older region ({crop}) — analyze again to re-measure",
          { n: own.marks, crop: fmtCrop(own.crop) });
      } else if (own.marks > 0) {
        status.textContent = tf("{n} point boundaries measured at {crop}",
          { n: own.marks, crop: fmtCrop(own.crop) });
      } else if (own.crop) {
        status.textContent = tf("region {crop} stored — run analyze to measure it", { crop: fmtCrop(own.crop) });
      } else {
        status.textContent = t("no scoreboard region");
      }
      return;
    }
    const [own, preset] = await Promise.all([
      api(`/api/v1/projects/${pid}/assets/${asset.value}/roi`),
      roiStyleName()
        ? api(`/api/v1/styles/${encodeURIComponent(roiStyleName())}/roi`)
        : Promise.resolve({ roi: null }),
    ]);
    if (projectChangedSince(pid) || stale()) return;
    if (own.roi) {
      status.textContent = fmtROI("per-source ROI x={x} y={y} w={w} h={h} (overrides the style)", own.roi);
      clearBtn.hidden = false;
    } else if (preset.roi) {
      status.textContent = fmtROI("style ROI x={x} y={y} w={w} h={h} (fallback for this asset)", preset.roi);
      clearBtn.hidden = true;
    } else {
      status.textContent = t("full frame (no ROI)");
      clearBtn.hidden = true;
    }
  } catch (_) { status.textContent = t("roi status unavailable"); }
}

function drawROIOverlay() {
  const canvas = $("roi-canvas");
  // In photo mode the rect is drawn over the <img>; otherwise the <video>.
  const stage = roiPhotoFile ? $("roi-photo") : $("roi-video");
  canvas.width = stage.clientWidth || 320;
  canvas.height = stage.clientHeight || 240;
  const ctx = canvas.getContext("2d");
  ctx.clearRect(0, 0, canvas.width, canvas.height);
  if (!roiRect) return;
  ctx.strokeStyle = "#3dd68c";
  ctx.lineWidth = 2;
  ctx.setLineDash([6, 4]);
  ctx.strokeRect(roiRect.x * canvas.width, roiRect.y * canvas.height,
    roiRect.w * canvas.width, roiRect.h * canvas.height);
}

// Photo-reference seeding (the web half of the CLI's --photo): the rect is
// drawn ON the photo, the photo content goes up, and the server measures
// both models from that one image — the spot row lands complete, so the
// next analyze never re-measures it from the video.
let roiPhotoFile = null;
let roiPhotoURL = "";

function leavePhotoMode() {
  if (roiPhotoURL) { URL.revokeObjectURL(roiPhotoURL); roiPhotoURL = ""; }
  roiPhotoFile = null;
  $("roi-photo").hidden = true;
  $("roi-photo").removeAttribute("src");
  $("roi-video").hidden = false;
  $("roi-hint-photo").hidden = true;
}

async function openROIEditor() {
  if (!currentProject) return;
  const opt = roiAsset();
  if (!opt) { banner(t("Import an asset first — the ROI editor draws over its first frame")); return; }
  roiAssetId = opt.value;
  roiRect = null;
  $("btn-roi-save").disabled = true;
  leavePhotoMode();
  // Seeding from a photo is a person-filter move; the court and scoreboard
  // regions are measured from the source itself.
  $("btn-roi-photo").hidden = !roiIsSpot();
  $("roi-editor").hidden = false;
  const video = $("roi-video");
  video.src = `/api/v1/projects/${currentProject.id}/assets/${roiAssetId}/file#t=1`;
  video.currentTime = 1;
  video.pause();
  drawROIOverlay();
}

function closeROIEditor() {
  $("roi-editor").hidden = true;
  leavePhotoMode();
  const video = $("roi-video");
  video.removeAttribute("src");
  video.load();
}

$("btn-roi").addEventListener("click", openROIEditor);
$("btn-roi-cancel").addEventListener("click", closeROIEditor);
// Switching assets closes the editor: the rect on screen was drawn against
// the asset the editor opened with — letting the dropdown move underneath it
// would invite saving one source's region onto another's row (the save pins
// to the opened asset too; the close is the visible half of that rule).
$("subs-asset").addEventListener("change", () => { closeROIEditor(); refreshROIStatus(); });
$("roi-target").addEventListener("change", () => { closeROIEditor(); refreshROIStatus(); });
$("btn-roi-clear").addEventListener("click", async () => {
  const asset = roiAsset();
  if (!currentProject || !asset) return;
  try {
    await api(roiUrl(asset.value), { method: "DELETE" });
    banner(roiIsSpot() ? t("Player spot cleared")
      : roiIsScore() ? t("Scoreboard region cleared") : t("Per-source ROI cleared — this asset falls back to the style's region"));
    refreshROIStatus();
  } catch (e) { banner(tf("Clear failed: {msg}", { msg: e.message })); }
});
$("btn-roi-save").addEventListener("click", async () => {
  if (!roiRect || !currentProject) return;
  // The editor drew against the asset it opened with (roiAssetId); the save
  // targets that asset even if the dropdown moved while the editor sat open —
  // a rect drawn over one source's frame must never land on another's row.
  if (!roiAssetId) return;
  try {
    if (roiPhotoFile) {
      // Photo seed: the rect travels in the query (x,y,w,h normalized to the
      // photo), the photo content is the body, and the server answers with
      // the completed spot — the signature is measured the moment this
      // returns.
      const rect = [roiRect.x, roiRect.y, roiRect.w, roiRect.h].map((v) => v.toFixed(6)).join(",");
      const url = roiUrl(roiAssetId) + "/photo?filename=" +
        encodeURIComponent(roiPhotoFile.name) + "&rect=" + rect;
      const body = await roiPhotoFile.arrayBuffer();
      await api(url, {
        method: "POST",
        headers: { "Content-Type": "application/octet-stream" },
        body,
      });
      banner(t("Player spot seeded from the photo — your signature is measured now"));
      closeROIEditor();
      refreshROIStatus();
      return;
    }
    // The spot's wire shape carries the rect as an array and the frame the
    // user drew it against; roi and score posts stay bare rects.
    const body = roiIsSpot()
      ? { rect: [roiRect.x, roiRect.y, roiRect.w, roiRect.h], at: $("roi-video").currentTime || 1 }
      : roiRect;
    await api(roiUrl(roiAssetId), {
      method: "PUT",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(body),
    });
    banner(roiIsSpot()
      ? t("Player spot saved — the color signature is measured on the next analyze run")
      : roiIsScore()
      ? t("Scoreboard region saved — the point boundaries are measured on the next analyze run")
      : t("Court ROI saved for this asset — it overrides the style's region"));
    closeROIEditor();
    refreshROIStatus();
  } catch (e) { banner(tf("Save failed: {msg}", { msg: e.message })); }
});
$("btn-roi-photo").addEventListener("click", () => $("roi-photo-file").click());
$("roi-photo-file").addEventListener("change", (e) => {
  const file = e.target.files && e.target.files[0];
  e.target.value = "";
  if (!file) return;
  leavePhotoMode();
  roiPhotoFile = file;
  roiPhotoURL = URL.createObjectURL(file);
  roiRect = null;
  $("btn-roi-save").disabled = true;
  $("roi-video").hidden = true;
  const img = $("roi-photo");
  img.src = roiPhotoURL;
  img.hidden = false;
  $("roi-hint-photo").hidden = false;
  img.addEventListener("load", drawROIOverlay, { once: true });
});
$("style").addEventListener("change", refreshROIStatus);

(() => {
  const video = $("roi-video");
  const canvas = $("roi-canvas");
  let dragStart = null;
  const norm = (e) => {
    const r = canvas.getBoundingClientRect();
    return {
      x: Math.min(Math.max((e.clientX - r.left) / r.width, 0), 1),
      y: Math.min(Math.max((e.clientY - r.top) / r.height, 0), 1),
    };
  };
  canvas.addEventListener("pointerdown", (e) => {
    dragStart = norm(e);
    canvas.setPointerCapture(e.pointerId);
  });
  canvas.addEventListener("pointermove", (e) => {
    if (!dragStart) return;
    const p = norm(e);
    roiRect = {
      x: Math.min(dragStart.x, p.x),
      y: Math.min(dragStart.y, p.y),
      w: Math.abs(p.x - dragStart.x),
      h: Math.abs(p.y - dragStart.y),
    };
    drawROIOverlay();
    $("btn-roi-save").disabled = roiRect.w < 0.02 || roiRect.h < 0.02;
  });
  canvas.addEventListener("pointerup", () => { dragStart = null; });
  video.addEventListener("loadedmetadata", drawROIOverlay);
  window.addEventListener("resize", () => { if (!$("roi-editor").hidden) drawROIOverlay(); });
})();

/* ---------- pipeline steps ---------- */
$("btn-analyze").addEventListener("click", async () => {
  try { await trigger("/analyze", {}); }
  catch (e) { banner(tf("Analyze failed: {msg}", { msg: e.message })); }
});

$("btn-timeline").addEventListener("click", async (e) => {
  const btn = e.currentTarget;
  // Two-step confirm: regenerating overwrites manual edits (the backup
  // keeps one level of undo). The confirm disarms itself after 4s.
  if (timelineDoc && btn.dataset.armed !== "1") {
    btn.dataset.armed = "1";
    btn.textContent = t("overwrite edits?");
    setTimeout(() => { btn.dataset.armed = ""; btn.textContent = t("2 · Timeline"); }, 4000);
    return;
  }
  btn.dataset.armed = "";
  btn.textContent = t("2 · Timeline");
  try { await trigger("/timeline", timelineRequest()); }
  catch (err) { banner(tf("Timeline failed: {msg}", { msg: err.message })); }
});

// timelineRequest carries the style plus an optional reel length. An empty or
// out-of-range field means "ask the style", which is what the placeholder says.
// The input's min/max mirror the server's accepted range, and the server still
// owns the verdict: values the browser's validity UI would flag are dropped
// here rather than round-tripped as a 400.
function timelineRequest() {
  const req = { style: $("style").value };
  const raw = $("tl-duration").value.trim();
  const secs = Number(raw);
  if (raw !== "" && Number.isFinite(secs) && secs >= 1) req.duration = secs;
  const bed = $("tl-music").value.trim();
  if (bed !== "") req.music = bed;
  // Empty means "whatever the style says"; -1 is how a client forces the snap off.
  // The two must not collapse into the same request, or "off" would silently mean
  // "on, at the style's tolerance".
  const snap = $("tl-snap").value;
  if (snap !== "") req.beat_snap = Number(snap);
  return req;
}

$("btn-render").addEventListener("click", async () => {
  try { await trigger("/render", { subs: $("burn-subs").checked }); showPlayerSoon(); }
  catch (e) { banner(tf("Render failed: {msg}", { msg: e.message })); }
});

// The one tap sends the knobs that are on screen (style, length, bed, snap) and
// always asks for captions — a reel without them is not the shape the button
// promises. What the server answers with is a plan: which stages it will run,
// which it found already done, and which it cannot do, said out loud.
$("btn-export").addEventListener("click", async () => {
  const req = Object.assign(timelineRequest(), { subs: true });
  try {
    busy(true);
    const res = await post(`/api/v1/projects/${currentProject.id}/export`, req);
    renderExportSteps(res.steps);
    await refreshJobs();
    watchUntilDone(jobIdOf(res.job_id));
    // No showPlayerSoon here: the reel the player would load is the OLD one
    // (or a 404) until the tap's child render finishes — the watcher above
    // follows that render and calls showPlayer when the real reel exists.
  } catch (e) {
    busy(false);
    banner(tf("The one-tap export failed: {msg}", { msg: e.message }));
  }
});

function renderExportSteps(steps) {
  const el = $("export-note");
  if (!el) return;
  if (!Array.isArray(steps) || steps.length === 0) {
    el.hidden = true;
    el.textContent = "";
    return;
  }
  // The server writes its reasons in English; the client owns the sentence shape
  // and passes an unknown action or reason through as it arrived, because a stage
  // it cannot name is still a stage the user needs to see.
  el.textContent = steps.map((s) => {
    const name = { timeline: t("reel"), subtitles: t("captions"), render: t("render") }[s.step] || s.step;
    const did = { reuse: t("reused"), create: t("built"), restyle: t("relaid"), skip: t("skipped") }[s.action] || s.action;
    return s.reason ? `${name}: ${did} (${s.reason})` : `${name}: ${did}`;
  }).join(" · ");
  el.hidden = false;
}

let playerTimer = null;
function showPlayerSoon() {
  clearTimeout(playerTimer);
  playerTimer = setTimeout(showPlayer, 1500);
}

async function loadStyles() {
  try {
    const { styles } = await api("/api/v1/styles");
    const sel = $("style");
    sel.innerHTML = "";
    for (const s of styles) {
      const o = document.createElement("option");
      o.value = s; o.textContent = s;
      sel.appendChild(o);
    }
    refreshROIStatus();
  } catch (_) { /* non-fatal */ }
}

refreshHealth();
// The health line is a liveness hint for a page someone is looking at: a
// hidden tab does not need it (the visibilitychange handler refreshes it on
// the way back).
setInterval(() => { if (!document.hidden) refreshHealth(); }, 15000);
$("lang").addEventListener("change", (e) => setLang(e.target.value));
$("sign-out").addEventListener("click", signOut);
// A session restored from sessionStorage means the sign-out affordance has to
// appear on this page load, not only after the next successful sign-in.
setSession(sessionId);
applyI18n();
refreshProjects();
loadStyles();
refreshJobs();
