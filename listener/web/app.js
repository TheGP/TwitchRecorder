const el = Object.fromEntries([
  "folder", "downloads", "live-shortcut", "total-count", "unwatched-count", "watched-count", "refresh",
  "search", "sort", "select-visible", "selection-count", "mark-selected",
  "unmark-selected", "mark-all", "list", "list-empty",
  "player-panel", "artwork", "avatar", "avatar-fallback", "player-body", "video", "audio", "player-title", "player-subtitle",
  "seek", "elapsed", "duration", "play", "volume", "previous", "next",
  "fullscreen", "player-watched", "player-favorite", "notice", "chat-toggle", "chat-panel",
  "chat-messages", "chat-empty", "chat-status", "skip-back", "skip-forward",
  "bookmarks-panel", "bookmark-note", "add-bookmark", "bookmark-markers", "bookmark-list"
].map((id) => [id, document.getElementById(id)]));

const localStateKey = "twitch-listener-player-v1";
const localPositionsKey = "twitch-listener-positions-v1";
const storedPositions = readLocalState(localPositionsKey);
const localPositions = storedPositions && typeof storedPositions === "object" && !Array.isArray(storedPositions) ? storedPositions : {};
const progressSaves = new Map();
let savedPlayback;
let latestRefresh;
let pendingFavorites;
const progressClient = Array.from(crypto.getRandomValues(new Uint32Array(4)), (part) => part.toString(16).padStart(8, "0")).join("");
let progressSequence = 0;
let videoClickTimer;
let seekReleaseTimer;
let avatarRetryTimer;
let inspection;
const view = {
  recordings: [], selected: new Set(), favoritePending: new Set(), downloadPending: new Set(), filter: "all", current: null,
  info: null, media: null, start: 0, position: 0, seeking: false, loading: false,
  playing: false, requestedPlay: false, retryCount: 0, streamVersion: 0,
  leaving: false, lastProgressSave: 0, lastLocalSave: 0,
  chat: [], chatName: null, chatVisible: false, chatIndex: -1, chatEmotes: new Map(),
  bookmarkPending: new Set()
};

async function api(path, options = {}) {
  const response = await fetch(path, options);
  if (!response.ok) {
    const message = (await response.text()).trim();
    const error = new Error(message || `Request failed (${response.status})`);
    error.status = response.status;
    throw error;
  }
  return response.json();
}

function notify(message) { el.notice.textContent = message || ""; }

function readLocalState(key = localStateKey) {
  try {
    return JSON.parse(localStorage.getItem(key));
  } catch {
    return null;
  }
}

function saveLocalState(force = false, seconds = currentPosition()) {
  if (!force && Date.now() - view.lastLocalSave < 1000) return;
  view.lastLocalSave = Date.now();
  try {
    if (view.current && view.info && !view.info.live && Number.isFinite(seconds)) {
      const file = view.recordings.find((item) => item.name === view.current);
      const state = progressSaves.get(view.current);
      localPositions[view.current] = {
        seconds, revision: state?.revision ?? file?.progress_stamp?.revision ?? 0,
        client: progressClient, sequence: state?.sequence ?? 0,
        dirty: Boolean(state?.pending) || Math.abs((file?.progress ?? 0) - seconds) >= 0.5
      };
    }
    localStorage.setItem(localPositionsKey, JSON.stringify(localPositions));
    localStorage.setItem(localStateKey, JSON.stringify({
      name: savedPlayback?.name ?? view.current,
      position: savedPlayback?.position ?? (Number.isFinite(seconds) ? seconds : 0),
      playing: savedPlayback?.playing ?? view.playing,
      volume: Number(el.volume.value),
      search: el.search.value, sort: el.sort.value, filter: view.filter
    }));
  } catch {
    // Playback still works when browser storage is unavailable.
  }
}

function formatTime(value) {
  if (!Number.isFinite(value) || value < 0) return "0:00";
  const seconds = Math.floor(value);
  const hours = Math.floor(seconds / 3600);
  const minutes = Math.floor((seconds % 3600) / 60);
  const rest = String(seconds % 60).padStart(2, "0");
  return hours ? `${hours}:${String(minutes).padStart(2, "0")}:${rest}` : `${minutes}:${rest}`;
}

function formatSize(bytes) {
  if (bytes >= 1024 ** 3) return `${(bytes / 1024 ** 3).toFixed(1)} GB`;
  return `${(bytes / 1024 ** 2).toFixed(0)} MB`;
}

function recordingParts(name) {
  const match = name.match(/^(.*)-(\d{4}-\d{2}-\d{2}|\d{2}-\d{2}-\d{4})(?:-(\d+))?\.ts$/i);
  return match
    ? { channel: match[1], date: match[2] }
    : { channel: name.replace(/\.ts$/i, ""), date: "" };
}

function formatRecordingDate(date) {
  const [first, month, last] = date.split("-");
  return first.length === 4 ? `${last}.${month}.${first}` : `${first}.${month}.${last}`;
}

function visibleRecordings(includeCurrent = false) {
  const query = el.search.value.trim().toLowerCase();
  const files = view.recordings.filter((file) => {
    if (file.live) return false;
    if (view.filter === "watched" && !file.watched) return false;
    if (view.filter === "unwatched" && file.watched && !(includeCurrent && file.name === view.current)) return false;
    if (view.filter === "favorites" && !file.favorite) return false;
    return file.name.toLowerCase().includes(query);
  });
  if (el.sort.value === "name") {
    files.sort((a, b) => a.name.localeCompare(b.name));
  } else {
    files.sort((a, b) => new Date(a.modified) - new Date(b.modified));
    if (el.sort.value === "newest") files.reverse();
  }
  return [...view.recordings.filter((file) => file.live), ...files];
}

function renderStats() {
  const live = view.recordings.filter((file) => file.live).length;
  const archived = view.recordings.length - live;
  const watched = view.recordings.filter((file) => !file.live && file.watched).length;
  el["total-count"].textContent = archived;
  el["watched-count"].textContent = watched;
  el["unwatched-count"].textContent = archived - watched;
  el["live-shortcut"].hidden = live === 0;
  el["live-shortcut"].textContent = `${live} Live`;
}

function adjacentRecording(direction, files = visibleRecordings(true)) {
  const current = files.findIndex(file => file.name === view.current);
  if (current < 0) return;
  for (let i = current + direction; i >= 0 && i < files.length; i += direction) {
    if (!files[i].live && !files[i].watched) return files[i].name;
  }
}

function stepRecording(direction) {
  const name = adjacentRecording(direction);
  if (name) return openRecording(name);
}

let activeRow;

function updateRowPlayback(target = activeRow) {
  if (!target) return;
  const { row, icon, file } = target;
  const playing = view.current === file.name && view.media && !view.media.paused && !view.media.ended;
  icon.textContent = playing ? "Ⅱ" : "▶";
  row.setAttribute("aria-label", `${playing ? "Pause" : "Play"} ${file.name}, ${file.live ? "live" : file.watched ? "watched" : "unwatched"}${file.remote ? ", stored on Google Drive" : ""}`);
}

function renderList() {
  // Keep the current position in the order even after Mark watched hides its row.
  const order = visibleRecordings(true);
  el.previous.disabled = !adjacentRecording(-1, order);
  el.next.disabled = !adjacentRecording(1, order);
  const files = view.filter === "unwatched" ? order.filter(file => file.live || !file.watched) : order;
  activeRow = null;
  el.list.replaceChildren();
  el["list-empty"].hidden = files.length !== 0;
  for (const file of files) {
    const { channel, date } = recordingParts(file.name);
    const row = document.createElement("div");
    row.dataset.name = file.name;
    row.className = "recording-row" + (file.live ? " row-live" : "") + (view.current === file.name ? " active" : "") + (file.watched ? " watched" : "");
    row.setAttribute("role", "button");
    row.setAttribute("tabindex", "0");
    const checkbox = document.createElement("input");
    checkbox.type = "checkbox";
    checkbox.className = "row-check";
    checkbox.checked = view.selected.has(file.name);
    checkbox.disabled = Boolean(file.live);
    checkbox.setAttribute("aria-label", `Select ${file.name}`);
    checkbox.addEventListener("click", (event) => event.stopPropagation());
    checkbox.addEventListener("change", () => {
      if (checkbox.checked) view.selected.add(file.name);
      else view.selected.delete(file.name);
      renderSelection();
    });
    const icon = document.createElement("div");
    icon.className = "row-play";
    icon.setAttribute("aria-hidden", "true");
    const main = document.createElement("div");
    main.className = "row-main";
    const title = document.createElement("div");
    title.className = "row-title";
    title.title = file.name;
    if (file.remote) {
      const cloud = document.createElement("span");
      cloud.className = "row-cloud";
      cloud.title = "Stored on Google Drive";
      cloud.innerHTML = '<svg viewBox="0 0 24 24" fill="currentColor" aria-hidden="true"><path d="M19.35 10.04A7.5 7.5 0 0 0 5.26 8.08 6 6 0 0 0 6 20h13a5 5 0 0 0 .35-9.96Z"/></svg>';
      title.append(cloud);
    }
    const titleText = document.createElement("span");
    titleText.className = "row-title-text";
    titleText.textContent = channel;
    title.prepend(titleText);
    const meta = document.createElement("div");
    meta.className = "row-meta";
    meta.textContent = file.live ? file.name : `${file.name} · ${formatSize(file.size)}${file.has_chat ? " · chat" : ""}`;
    meta.title = file.name;
    main.append(title, meta);
    const recordingDate = document.createElement("span");
    recordingDate.className = "row-date";
    recordingDate.textContent = file.live ? "Live" : date;
    recordingDate.classList.toggle("is-live", Boolean(file.live));
    const dot = document.createElement("span");
    dot.className = "unwatched-dot" + (file.watched || file.live ? " is-invisible" : "");
    dot.title = file.watched ? "" : "Unwatched";
    dot.setAttribute("aria-hidden", "true");
    row.append(dot, checkbox, icon, main, recordingDate);
    const target = { row, icon, file };
    if (view.current === file.name) activeRow = target;
    updateRowPlayback(target);
    const favoriteButton = document.createElement("button");
    favoriteButton.type = "button";
    favoriteButton.className = "favorite-button row-favorite";
    favoriteButton.addEventListener("click", (event) => {
      event.stopPropagation();
      setFavorite(file.name, !file.favorite);
    });
    const actions = document.createElement("div");
    actions.className = "row-actions";
    actions.append(favoriteButton);
    if (file.remote) {
      const download = document.createElement("button");
      download.type = "button";
      download.className = "row-download";
      download.disabled = view.downloadPending.has(file.name);
      download.title = download.disabled ? "Downloading…" : "Download recording and chat";
      download.setAttribute("aria-label", download.disabled ? `Downloading ${file.name}` : `Download ${file.name}`);
      download.innerHTML = '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M12 3v12m-4-4 4 4 4-4M4 16v4h16v-4"/></svg>';
      download.addEventListener("click", (event) => {
        event.stopPropagation();
        downloadRecording(file.name);
      });
      actions.prepend(download);
    } else {
      const deleteButton = document.createElement("button");
      deleteButton.type = "button";
      deleteButton.setAttribute("aria-label", `Delete ${file.name}`);
      deleteButton.innerHTML = '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M4 7h16M10 4h4M6 7l1 13h10l1-13M10 11v6M14 11v6"/></svg>';
      deleteButton.className = "row-delete";
      deleteButton.addEventListener("click", async (event) => {
        event.stopPropagation();
        deleteButton.disabled = true;
        try {
          await deleteRecording(file.name);
        } finally {
          updateRowFavorite(file, row);
        }
      });
      actions.append(deleteButton);
    }
    row.append(actions);
    updateRowFavorite(file, row);
    row.addEventListener("click", () => openRecording(file.name));
    row.addEventListener("keydown", (event) => {
      if (event.target === row && (event.key === "Enter" || event.key === " ")) {
        event.preventDefault();
        openRecording(file.name);
      }
    });
    el.list.append(row);
  }
  renderSelection(files);
}

function renderSelection(files = visibleRecordings()) {
  const visible = files.filter((file) => !file.live);
  const chosen = visible.filter((file) => view.selected.has(file.name)).length;
  el["selection-count"].textContent = `${view.selected.size} selected`;
  el["mark-selected"].disabled = view.selected.size === 0;
  el["unmark-selected"].disabled = view.selected.size === 0;
  el["mark-all"].disabled = !view.recordings.some((file) => !file.live);
  el["select-visible"].checked = visible.length > 0 && chosen === visible.length;
  el["select-visible"].indeterminate = chosen > 0 && chosen < visible.length;
}

function refresh() {
  pendingFavorites = new Map();
  latestRefresh = loadLibrary(pendingFavorites);
  return latestRefresh;
}

async function loadLibrary(favorites) {
  // Superseded callers (including live playback) need the newest result too.
  try {
    const result = await api("/api/recordings");
    if (favorites !== pendingFavorites) return latestRefresh;
    if (favorites.size) {
      for (const file of result.recordings) {
        if (favorites.has(file.name)) file.favorite = favorites.get(file.name);
      }
    }
    view.recordings = result.recordings;
    // A phone may have advanced (or reset) a recording left paused here.
    // Never jump an active stream or race a seek or an outstanding save.
    const current = view.recordings.find(file => file.name === view.current);
    const stamp = current?.progress_stamp;
    const state = progressSaves.get(view.current);
    if (stamp?.client === "drive" && state && stamp.revision > state.revision && !state.pending &&
        view.media?.paused && !view.info?.live && !view.playing && !view.loading && !view.seeking) {
      state.revision = stamp.revision;
      state.conflict = false;
      void playAt(current.progress ?? 0, false, false);
    }
    view.archiveUnavailable = Boolean(result.archive_unavailable);
    el.folder.textContent = result.folder;
    el.folder.title = result.folder;
    const names = new Set(view.recordings.filter((file) => !file.live).map((file) => file.name));
    for (const selected of view.selected) if (!names.has(selected)) view.selected.delete(selected);
    renderStats();
    renderList();
    updateWatchedButton();
    updateFavoriteButton();
    updateChatButton();
    renderBookmarks();
    const notices = [];
    if (result.live_unavailable) notices.push("Live recordings unavailable. Check the recorder connection.");
    if (result.archive_unavailable) notices.push("Google Drive archive unavailable.");
    notify(notices.join(" "));
    if (savedPlayback && view.recordings.some(file => file.name === savedPlayback.name)) {
      if (!inspection) void openRecording(savedPlayback.name, { restore: true, shouldPlay: savedPlayback.playing === true });
    } else if (!result.archive_unavailable && !result.live_unavailable) {
      savedPlayback = null;
    }
    return result;
  } catch (error) {
    if (favorites !== pendingFavorites) return latestRefresh;
    notify(`Library unavailable: ${error.message}`);
  } finally {
    if (favorites === pendingFavorites) pendingFavorites = null;
  }
}

async function setWatched(names, watched, all = false) {
  try {
    await api("/api/watched", {
      method: "PATCH",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ names, watched, all })
    });
    view.selected.clear();
    await refresh();
  } catch (error) {
    notify(`Could not save watched status: ${error.message}`);
  }
}

function updateRowFavorite(file, row) {
  const favoriteButton = row.querySelector(".row-favorite");
  favoriteButton.textContent = file.favorite ? "★" : "☆";
  favoriteButton.title = file.favorite ? "Favorite: protected from deletion. Click to remove star." : "Add favorite and protect from deletion";
  favoriteButton.setAttribute("aria-label", `${file.favorite ? "Remove" : "Add"} favorite ${file.name}`);
  favoriteButton.setAttribute("aria-pressed", String(Boolean(file.favorite)));
  favoriteButton.disabled = Boolean(file.live) || view.favoritePending.has(file.name);
  const deleteButton = row.querySelector(".row-delete");
  if (deleteButton) {
    const unavailable = view.archiveUnavailable && !file.archived;
    deleteButton.title = unavailable ? "Waiting for Google Drive listing" : file.favorite ? "Remove the favorite star before deleting" : `Delete ${file.name}`;
    deleteButton.disabled = Boolean(file.live || file.favorite || unavailable) || view.favoritePending.has(file.name);
  }
}

function updateFavoriteControls(name) {
  const file = view.recordings.find((item) => item.name === name);
  const row = el.list.querySelector(`[data-name="${name}"]`);
  if (file && row) updateRowFavorite(file, row);
  updateFavoriteButton();
}

async function setFavorite(name, favorite) {
  if (view.favoritePending.has(name)) return;
  view.favoritePending.add(name);
  updateFavoriteControls(name);
  try {
    await api("/api/favorites", {
      method: "PATCH",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ name, favorite })
    });
    const file = view.recordings.find((item) => item.name === name);
    pendingFavorites?.set(name, favorite);
    if (file) file.favorite = favorite;
    if (view.filter === "favorites") renderList();
  } catch (error) {
    notify(`Could not save favorite: ${error.message}`);
  } finally {
    view.favoritePending.delete(name);
    updateFavoriteControls(name);
  }
}

let transferRevision;
let checkingDownloads = false;

function renderDownloads(transfers) {
  const lines = [];
  for (const [name, bytes] of Object.entries(transfers)) {
    lines.push(`Downloading from server · ${name} · ${formatSize(bytes)}`);
  }
  el.downloads.hidden = !lines.length;
  el.downloads.textContent = lines.join("\n");
}

async function checkDownloads() {
  if (document.hidden || checkingDownloads) return;
  checkingDownloads = true;
  try {
    const result = await api("/api/downloads");
    if (!result.active) return;
    renderDownloads(result.active);
    if (transferRevision && transferRevision !== result.revision && !await refresh()) return;
    transferRevision = result.revision;
  } catch {
    // The regular library refresh still runs if the status endpoint is unavailable.
  } finally {
    checkingDownloads = false;
  }
}

async function downloadRecording(name) {
  if (view.downloadPending.has(name)) return;
  view.downloadPending.add(name);
  renderList();
  try {
    await api(`/api/recordings/${encodeURIComponent(name)}/download`, { method: "POST" });
    await refresh();
    notify(`Downloaded ${name} to the local library`);
  } catch (error) {
    notify(`Could not download ${name}: ${error.message}`);
  } finally {
    view.downloadPending.delete(name);
    renderList();
  }
}

async function deleteRecording(name) {
  const file = view.recordings.find((item) => item.name === name);
  if (file?.favorite || view.favoritePending.has(name)) {
    notify("Favorite recordings are protected. Remove the star before deleting.");
    return;
  }
  const message = file?.archived
    ? `Remove the local copy of ${name}? It will remain playable from Google Drive.`
    : `Permanently delete ${name} from ${el.folder.textContent}? Its chat and bookmarks will also be removed.`;
  if (!window.confirm(message)) return;
  if (view.current === name && document.fullscreenElement) await document.exitFullscreen();
  const wasCurrent = view.current === name;
  const position = currentPosition();
  if (wasCurrent) {
    savedPlayback = null;
    view.current = null;
    el.previous.disabled = el.next.disabled = true;
    view.info = null;
    view.playing = false;
    resetChat();
    stopMedia();
  }
  const version = view.streamVersion;
  try {
    await api(`/api/recordings/${encodeURIComponent(name)}${file?.archived ? "?local=1" : ""}`, { method: "DELETE" });
    if (!file?.archived) delete localPositions[name];
    saveLocalState(true);
    view.selected.delete(name);
    if (wasCurrent && version === view.streamVersion) {
      view.start = 0;
      view.loading = false;
      view.seeking = false;
      el["player-panel"].classList.add("is-empty");
      el["player-title"].textContent = "Pick a recording";
      el["player-subtitle"].textContent = "Select a file below to start listening or watching.";
      el.seek.value = "0";
      el.elapsed.textContent = "0:00";
      el.duration.textContent = "0:00";
      el.play.textContent = "▶";
      el.play.setAttribute("aria-label", "Play");
      el.fullscreen.hidden = true;
      for (const id of ["seek", "play", "skip-back", "skip-forward", "add-bookmark", "player-watched", "player-favorite", "chat-toggle"]) el[id].disabled = true;
      saveLocalState(true, 0);
    }
    await refresh();
    notify(file?.archived ? `Removed local copy of ${name}` : `Deleted ${name}`);
  } catch (error) {
    if (wasCurrent && version === view.streamVersion) await openRecording(name, { start: position, shouldPlay: false });
    notify(`Could not delete ${name}: ${error.message}`);
  }
}

function stopMedia() {
  inspection?.abort();
  inspection = null;
  clearTimeout(videoClickTimer);
  clearTimeout(avatarRetryTimer);
  view.streamVersion++;
  view.loading = false;
  view.media = null;
  el["bookmarks-panel"].hidden = true;
  el["bookmark-markers"].replaceChildren();
  el["bookmark-list"].replaceChildren();
  el["bookmark-note"].value = "";
  el.avatar.hidden = true;
  el.avatar.removeAttribute("src");
  el["avatar-fallback"].hidden = true;
  for (const media of [el.video, el.audio]) {
    media.pause();
    media.removeAttribute("src");
    media.load();
    media.hidden = true;
  }
  el.artwork.hidden = true;
  el["player-body"].classList.remove("video-mode", "audio-mode");
}

function resetChat() {
  view.chat = [];
  view.chatName = null;
  view.chatVisible = false;
  view.chatIndex = -1;
  view.chatEmotes = new Map();
  el["chat-panel"].hidden = true;
  el["chat-toggle"].setAttribute("aria-expanded", "false");
  el["chat-messages"].replaceChildren();
  el["chat-empty"].hidden = false;
  el["chat-status"].textContent = "";
}

function loadAvatar(channel, name, attempt = 0) {
  el["avatar-fallback"].hidden = false;
  const login = channel === "nyx" ? "n_y_x_official" : channel;
  const image = new Image();
  image.onload = () => {
    if (view.current !== name || view.info?.kind !== "audio") return;
    el.avatar.src = image.src;
    el.avatar.alt = `${channel} profile picture`;
    el.avatar.hidden = false;
    el["avatar-fallback"].hidden = true;
  };
  image.onerror = () => {
    if (view.current !== name || view.info?.kind !== "audio" || attempt >= 2) return;
    avatarRetryTimer = setTimeout(() => loadAvatar(channel, name, attempt + 1), attempt ? 15000 : 3000);
  };
  image.src = `/api/avatars/${encodeURIComponent(login)}?image=1`;
}

function streamURL(start) {
  if (view.info.live) return `/api/live/${encodeURIComponent(view.current)}/stream`;
  return `/api/recordings/${encodeURIComponent(view.current)}/stream?start=${start.toFixed(3)}`;
}

function saveProgress(force = false, seconds = currentPosition()) {
  if (!view.current || !view.info || view.info.live || !view.media) return;
  const file = view.recordings.find((item) => item.name === view.current);
  if (!file || !Number.isFinite(seconds)) return;
  const position = Math.max(0, Math.min(seconds, view.info.duration));
  if (!force && (position < 1 || Date.now() - view.lastProgressSave < 10_000)) return;
  const state = progressSaves.get(file.name);
  if (!state || state.conflict) return;
  const pending = state.pending;
  if (Math.abs((pending?.position ?? file.progress ?? 0) - position) < 0.5) return;
  view.lastProgressSave = Date.now();
  const save = { position, sequence: ++progressSequence };
  state.sequence = save.sequence;
  state.pending = save;
  // Dispatch now so pagehide cannot strand this save behind an earlier response.
  // The server rejects older sequences and writes based on stale device revisions.
  api("/api/progress", {
    method: "PATCH",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ name: file.name, seconds: position,
      stamp: {revision: state.revision, client: progressClient, sequence: save.sequence} }),
    keepalive: true
  }).then((result) => {
    if (progressSaves.get(file.name) !== state || result.stamp.revision < state.revision) return;
    state.revision = result.stamp.revision;
    const current = view.recordings.find((item) => item.name === file.name);
    if (current) { current.progress = result.seconds; current.progress_stamp = result.stamp; }
    const backup = localPositions[file.name];
    if (backup?.client === progressClient && backup.sequence <= save.sequence && backup.seconds === result.seconds) {
      backup.revision = result.stamp.revision;
      backup.dirty = false;
      try { localStorage.setItem(localPositionsKey, JSON.stringify(localPositions)); } catch {}
    }
  }).catch((error) => {
    if (progressSaves.get(file.name) !== state || state.sequence !== save.sequence) return;
    if (error.status === 409) state.conflict = true;
    notify(`Could not save progress: ${error.message}`);
  }).finally(() => {
    if (state.pending === save) state.pending = null;
  });
}

async function playAt(start, shouldPlay = true, savePosition = true, retry = false) {
  if (!view.current || !view.info || !view.media) return;
  const media = view.media;
  const version = ++view.streamVersion;
  if (!retry) view.retryCount = 0;
  view.start = view.info.live ? 0 : Math.max(0, Math.min(start, Math.max(0, view.info.duration - 0.5)));
  view.position = view.start;
  view.playing = shouldPlay;
  view.requestedPlay = shouldPlay;
  view.loading = true;
  media.src = streamURL(view.start);
  media.volume = Number(el.volume.value);
  media.load();
  updateTimeline();
  saveLocalState(true, view.start);
  if (savePosition) saveProgress(true, view.start);
  if (shouldPlay) {
    try {
      await media.play();
    } catch (error) {
      if (version === view.streamVersion && error.name !== "AbortError" && !media.error) {
        view.playing = false;
        view.requestedPlay = false;
        saveLocalState(true);
        notify(error.name === "NotAllowedError" ? "Press play to resume." : `Playback could not start: ${error.message}`);
      }
    }
  }
  if (version === view.streamVersion) {
    view.loading = false;
    if (media.error) recoverMediaError(media);
  }
}

function recoverMediaError(media) {
  if (media !== view.media || !view.info) return;
  if (view.info.live) {
    handleLiveInterruption(media);
    return;
  }
  const position = currentPosition();
  saveLocalState(true, position);
  saveProgress(true, position);
  if (view.requestedPlay && view.retryCount === 0 && position < view.info.duration - 0.5) {
    view.retryCount = 1;
    playAt(position, true, false, true);
    return;
  }
  view.streamVersion++;
  view.loading = true;
  view.start = position;
  view.playing = false;
  view.requestedPlay = false;
  media.removeAttribute("src");
  media.load();
  view.loading = false;
  updateTimeline();
  saveLocalState(true, position);
  el.play.textContent = "▶";
  el.play.setAttribute("aria-label", "Play");
  renderList();
  notify("Playback failed. Press play to retry, or select another recording.");
}

async function handleLiveInterruption(media) {
  if (!media.getAttribute("src")) return;
  const name = view.current;
  const version = ++view.streamVersion;
  const library = await refresh();
  if (version !== view.streamVersion) return;

  const file = library?.recordings.find((item) => item.name === name);
  if (file?.live && view.retryCount === 0) {
    view.retryCount = 1;
    await playAt(0, true, false, true);
    return;
  }

  view.loading = false;
  view.playing = false;
  view.requestedPlay = false;
  media.removeAttribute("src");
  media.load();
  saveLocalState(true);
  el.play.textContent = "▶";
  el.play.setAttribute("aria-label", "Play");
  renderList();
  if (file?.live) notify("Live audio interrupted. Press Play to reconnect.");
  else if (file) notify("Recording is ready. Press Play to listen.");
  else if (library && !library.live_unavailable) notify("Live audio ended.");
  else notify("Live audio unavailable. Press Play to retry.");
}

async function openRecording(name, options = {}) {
  if (!options.restore) savedPlayback = null;
  const file = view.recordings.find((item) => item.name === name);
  const isLive = Boolean(file?.live);
  if (view.current === name && view.info?.live === isLive) {
    togglePlayback();
    return;
  }
  const { channel, date } = recordingParts(name);
  const bookmarkNote = view.current === name ? el["bookmark-note"].value : "";
  saveLocalState(true);
  saveProgress(true);
  stopMedia();
  const version = view.streamVersion;
  resetChat();
  el["bookmark-note"].value = bookmarkNote;
  view.current = name;
  view.info = null;
  view.start = 0;
  view.position = 0;
  view.seeking = false;
  clearTimeout(seekReleaseTimer);
  view.playing = options.shouldPlay ?? true;
  view.requestedPlay = view.playing;
  view.retryCount = 0;
  view.lastProgressSave = 0;
  el["player-panel"].classList.remove("is-empty");
  for (const id of ["seek", "play", "skip-back", "skip-forward", "add-bookmark", "player-watched", "chat-toggle"]) el[id].disabled = true;
  notify("Inspecting recording…");
  el["player-title"].textContent = date
    ? `${channel.charAt(0).toUpperCase()}${channel.slice(1)} · ${formatRecordingDate(date)}`
    : name;
  el["player-subtitle"].textContent = date ? name : "Loading media details";
  renderList();
  updateFavoriteButton();
  try {
    if (!isLive) inspection = new AbortController();
    const info = isLive ? { kind: "audio", duration: Infinity, live: true }
      : { ...await api(`/api/recordings/${encodeURIComponent(name)}/info`, { signal: inspection.signal }), live: false };
    if (view.streamVersion !== version) return;
    inspection = null;
    savedPlayback = null;
    view.info = info;
    const hasVideo = info.kind === "video";
    view.media = hasVideo ? el.video : el.audio;
    el.video.hidden = !hasVideo;
    el.artwork.hidden = false;
    el["player-body"].classList.toggle("video-mode", hasVideo);
    el["player-body"].classList.toggle("audio-mode", !hasVideo);
    if (!hasVideo) loadAvatar(channel, name);
    if (isLive) el["player-subtitle"].textContent = `${name} · Live`;
    else if (!date) el["player-subtitle"].textContent = `${channel} · ${formatTime(info.duration)}`;
    el.duration.textContent = isLive ? "Live" : formatTime(info.duration);
    el.seek.max = isLive ? "0" : String(Math.floor(info.duration));
    el.play.disabled = false;
    for (const id of ["seek", "skip-back", "skip-forward", "player-watched"]) el[id].disabled = isLive;
    el.fullscreen.hidden = info.kind !== "video";
    updateWatchedButton();
    updateChatButton();
    renderBookmarks();
    notify("");
    if (isLive) {
      if (view.playing) await playAt(0);
      else updateTimeline();
      return;
    }
    const stamp = file?.progress_stamp || { revision: 0 };
    progressSaves.set(name, {revision: stamp.revision, sequence: 0, pending: null, conflict: false});
    const backup = localPositions[name];
    const recoverBackup = backup?.dirty === true && Number.isFinite(backup.seconds) && backup.seconds >= 0 &&
      (backup.revision === stamp.revision || (backup.client === stamp.client && backup.sequence >= stamp.sequence));
    const saved = options.start ?? (recoverBackup ? backup.seconds : file?.progress ?? 0);
    await playAt(Number.isFinite(saved) && saved >= 0 ? saved : (file?.progress || 0), view.playing, false);
  } catch (error) {
    if (view.streamVersion === version) {
      inspection = null;
      notify(`Cannot open recording: ${error.message}`);
    }
  }
}

function updateTimeline() {
  if (!view.info) return;
  const current = currentPosition();
  if (!view.info.live && !view.seeking) el.seek.value = String(Math.floor(current));
  el.elapsed.textContent = formatTime(current);
  syncChat(current);
}

function currentPosition() {
  // The decoder's clock can reset on failure or unloading. Only an explicit
  // seek (playAt) may move our checkpoint backwards.
  const elapsed = view.media?.currentTime;
  if (!view.loading && Number.isFinite(elapsed) && elapsed >= 0 && view.info) {
    view.position = Math.min(view.info.duration, Math.max(view.position, view.start + elapsed));
  }
  return view.position;
}

function seekTo(seconds) {
  if (!view.media || !view.info || view.info.live || !Number.isFinite(seconds)) return;
  clearTimeout(seekReleaseTimer);
  view.seeking = false;
  playAt(seconds, view.loading ? view.requestedPlay : !view.media.paused);
}

function renderBookmarks() {
  const file = view.recordings.find((item) => item.name === view.current);
  const available = Boolean(file && view.info);
  const live = Boolean(view.info?.live);
  const finished = live && file && !file.live;
  el["add-bookmark"].textContent = finished ? "Press Play to bookmark" : live ? "Bookmark live now" : "Bookmark this moment";
  el["bookmarks-panel"].hidden = !available;
  el["add-bookmark"].disabled = !available || finished || view.bookmarkPending.has(view.current);
  el["bookmark-markers"].replaceChildren();
  el["bookmark-list"].replaceChildren();
  if (!available) return;
  for (const bookmark of file.bookmarks || []) {
    const label = `${formatTime(bookmark.seconds)} · ${bookmark.label}`;
    if (!live) {
      const marker = document.createElement("button");
      marker.type = "button";
      marker.className = "bookmark-marker";
      marker.style.left = `${Math.max(0, Math.min(100, bookmark.seconds / view.info.duration * 100))}%`;
      marker.title = label;
      marker.setAttribute("aria-label", `Jump to bookmark ${label}`);
      marker.addEventListener("click", () => seekTo(bookmark.seconds));
      el["bookmark-markers"].append(marker);
    }
    const row = document.createElement("li");
    const entry = document.createElement(live ? "span" : "button");
    entry.textContent = label;
    entry.className = live ? "bookmark-label" : "bookmark-jump";
    if (!live) {
      entry.type = "button";
      entry.addEventListener("click", () => seekTo(bookmark.seconds));
    }
    const remove = document.createElement("button");
    remove.type = "button";
    remove.className = "bookmark-remove";
    remove.textContent = "×";
    remove.title = `Remove bookmark ${label}`;
    remove.setAttribute("aria-label", `Remove bookmark ${label}`);
    remove.disabled = view.bookmarkPending.has(view.current);
    remove.addEventListener("click", () => changeBookmark(bookmark.id));
    row.append(entry, remove);
    el["bookmark-list"].append(row);
  }
}

async function changeBookmark(removeID = null) {
  const name = view.current;
  if (!name || !view.info || view.bookmarkPending.has(name)) return;
  const live = Boolean(view.info.live);
  const file = view.recordings.find((item) => item.name === name);
  if (!file || (!removeID && live !== Boolean(file.live))) return;
  const seconds = live ? null : currentPosition();
  const label = el["bookmark-note"].value.trim();
  view.bookmarkPending.add(name);
  renderBookmarks();
  try {
    const result = await api(`/api/recordings/${encodeURIComponent(name)}/bookmarks${removeID ? `/${encodeURIComponent(removeID)}` : ""}`, {
      method: removeID ? "DELETE" : "POST",
      ...(removeID ? {} : { headers: { "Content-Type": "application/json" }, body: JSON.stringify(live ? { live: true, label } : { seconds, label }) })
    });
    const file = view.recordings.find((item) => item.name === name);
    if (file) file.bookmarks = result.bookmarks;
    if (view.current === name) {
      if (!removeID && el["bookmark-note"].value.trim() === label) el["bookmark-note"].value = "";
      notify(removeID ? "Bookmark removed." : live ? "Live moment bookmarked." : `Bookmarked ${formatTime(seconds)}.`);
    }
  } catch (error) {
    if (view.current !== name) return;
    let message = `Could not save bookmark: ${error.message}`;
    if (live && !removeID && (error.status === 404 || error.status === 409)) {
      const library = await refresh();
      if (view.current !== name || !library || library.live_unavailable) return;
      const updated = library.recordings.find((item) => item.name === name);
      if (updated && !updated.live) {
        message = "Recording is ready. Press Play to bookmark.";
      } else if (!updated) {
        message = "Live playback ended. The recording may still be reaching the library. Your note is still in the player.";
      }
    }
    notify(message);
  } finally {
    view.bookmarkPending.delete(name);
    renderBookmarks();
  }
}

function updateWatchedButton() {
  const file = view.recordings.find((item) => item.name === view.current);
  el["player-watched"].textContent = file?.watched ? "Mark unwatched" : "Mark watched";
}

function updateFavoriteButton() {
  const file = view.recordings.find((item) => item.name === view.current);
  const favorite = Boolean(file?.favorite);
  const button = el["player-favorite"];
  button.textContent = favorite ? "★" : "☆";
  button.setAttribute("aria-pressed", String(favorite));
  button.setAttribute("aria-label", favorite ? "Remove favorite" : "Add favorite");
  button.title = favorite ? "Favorite: protected from deletion. Click to remove star." : "Add favorite and protect from deletion";
  button.disabled = !file || Boolean(file.live || view.info?.live) || view.favoritePending.has(file.name);
}

function updateChatButton() {
  const file = view.recordings.find((item) => item.name === view.current);
  const available = Boolean(file?.has_chat && !view.info?.live);
  el["chat-toggle"].disabled = !available;
  el["chat-toggle"].title = available ? "Show synchronized Twitch chat" : "No chat was recorded for this file";
  if (!available && view.chatVisible) resetChat();
}

function syncChat(seconds) {
  if (!view.chatVisible || view.chatName !== view.current) return;
  let low = 0;
  let high = view.chat.length;
  while (low < high) {
    const middle = Math.floor((low + high) / 2);
    if (view.chat[middle].offset_seconds <= seconds) low = middle + 1;
    else high = middle;
  }
  if (low === view.chatIndex) return;
  const previous = view.chatIndex;
  view.chatIndex = low;
  const appendOnly = previous >= 0 && low > previous && low - previous <= 200;
  const rows = document.createDocumentFragment();
  for (const message of view.chat.slice(appendOnly ? previous : Math.max(0, low - 200), low)) {
    const row = document.createElement("div");
    row.className = "chat-message";
    const time = document.createElement("span");
    time.className = "chat-time";
    time.textContent = formatTime(message.offset_seconds);
    const author = document.createElement("span");
    author.className = "chat-author";
    author.textContent = message.display_name || message.username;
    if (/^#[0-9a-f]{6}$/i.test(message.color || "")) author.style.color = message.color;
    const text = document.createElement("span");
    text.className = "chat-text";
    ChatEmotes.render(text, message, view.chatEmotes);
    row.append(time, author, text);
    rows.append(row);
  }
  if (appendOnly) el["chat-messages"].append(rows);
  else el["chat-messages"].replaceChildren(rows);
  while (el["chat-messages"].childElementCount > 200) el["chat-messages"].firstElementChild.remove();
  el["chat-empty"].hidden = low !== 0;
  el["chat-status"].textContent = `${low} / ${view.chat.length}`;
  el["chat-messages"].scrollTop = el["chat-messages"].scrollHeight;
}

async function toggleChat() {
  if (view.chatVisible) {
    view.chatVisible = false;
    el["chat-panel"].hidden = true;
    el["chat-toggle"].setAttribute("aria-expanded", "false");
    return;
  }
  const name = view.current;
  const file = view.recordings.find((item) => item.name === name);
  if (!name || !file?.has_chat) return;
  el["chat-toggle"].disabled = true;
  try {
    if (view.chatName !== name) {
      const response = await fetch(`/api/recordings/${encodeURIComponent(name)}/chat`);
      if (!response.ok) throw new Error((await response.text()).trim() || `Request failed (${response.status})`);
      const messages = [];
      for (const line of (await response.text()).split("\n")) {
        if (!line.trim()) continue;
        const message = JSON.parse(line);
        if (!Number.isFinite(message.offset_seconds) || message.offset_seconds < 0 ||
            typeof message.username !== "string" || typeof message.message !== "string") continue;
        messages.push(message);
      }
      messages.sort((a, b) => a.offset_seconds - b.offset_seconds);
      if (view.current !== name) return;
      view.chat = messages;
      view.chatName = name;
    }
    view.chatVisible = true;
    view.chatIndex = -1;
    el["chat-panel"].hidden = false;
    el["chat-toggle"].setAttribute("aria-expanded", "true");
    syncChat(view.start + (view.media?.currentTime || 0));
    const channel = recordingParts(name).channel;
    ChatEmotes.load(channel, view.chat[0]?.channel_id).then((emotes) => {
      if (view.current !== name || view.chatName !== name) return;
      view.chatEmotes = emotes;
      view.chatIndex = -1;
      syncChat(currentPosition());
    });
  } catch (error) {
    notify(`Cannot open chat: ${error.message}`);
  } finally {
    updateChatButton();
  }
}

for (const media of [el.video, el.audio]) {
  media.addEventListener("timeupdate", () => {
    if (media === view.media) {
      if (view.retryCount && media.currentTime > 10) view.retryCount = 0;
      updateTimeline();
      if (!view.loading) {
        saveProgress();
        saveLocalState();
      }
    }
  });
  media.addEventListener("playing", () => {
    if (media === view.media) {
      view.playing = true;
      el.play.textContent = "Ⅱ";
      el.play.setAttribute("aria-label", "Pause");
      saveLocalState(true);
      updateRowPlayback();
      notify("");
    }
  });
  media.addEventListener("pause", () => {
    if (media === view.media) {
      el.play.textContent = "▶";
      el.play.setAttribute("aria-label", "Play");
      if (!view.loading && !view.leaving && !document.hidden) {
        view.playing = false;
        saveProgress(true);
        saveLocalState(true);
      }
      updateRowPlayback();
    }
  });
  media.addEventListener("ended", async () => {
    if (media === view.media && media.ended) {
      const name = view.current;
      if (view.info.live) {
        await handleLiveInterruption(media);
        return;
      }
      const reachedEnd = currentPosition() >= view.info.duration - 2;
      if (!reachedEnd) {
        recoverMediaError(media);
        return;
      }
      view.playing = false;
      view.requestedPlay = false;
      saveLocalState(true);
      saveProgress(true);
      updateTimeline();
      updateRowPlayback();
      const file = view.recordings.find((item) => item.name === name);
      if (file && !file.watched && reachedEnd) {
        await setWatched([name], true);
      }
      if (view.current === name && !view.playing) await stepRecording(1);
    }
  });
  media.addEventListener("error", () => {
    if (!view.loading && media.error) recoverMediaError(media);
  });
}

el.refresh.addEventListener("click", refresh);
el["live-shortcut"].addEventListener("click", () => el.list.querySelector(".row-live")?.focus());
el.search.addEventListener("input", () => { renderList(); saveLocalState(true); });
el.sort.addEventListener("change", () => { renderList(); saveLocalState(true); });
document.querySelectorAll(".filter").forEach((button) => {
  button.addEventListener("click", () => {
    view.filter = button.dataset.filter;
    document.querySelectorAll(".filter").forEach((other) => {
      other.classList.toggle("active", other === button);
      other.setAttribute("aria-pressed", other === button ? "true" : "false");
    });
    renderList();
    saveLocalState(true);
  });
});
el["select-visible"].addEventListener("change", (event) => {
  for (const file of visibleRecordings()) {
    if (file.live) continue;
    if (event.target.checked) view.selected.add(file.name);
    else view.selected.delete(file.name);
  }
  renderList();
});
el["mark-selected"].addEventListener("click", () => setWatched([...view.selected], true));
el["unmark-selected"].addEventListener("click", () => setWatched([...view.selected], false));
el["mark-all"].addEventListener("click", () => setWatched([], true, true));
el["player-watched"].addEventListener("click", () => {
  const file = view.recordings.find((item) => item.name === view.current);
  if (file) setWatched([file.name], !file.watched);
});
el["chat-toggle"].addEventListener("click", toggleChat);
el["player-favorite"].addEventListener("click", () => {
  const file = view.recordings.find((item) => item.name === view.current);
  if (file) setFavorite(file.name, !file.favorite);
});
async function resumeLivePlayback() {
  const name = view.current;
  let file = view.recordings.find((item) => item.name === name);
  if (!file) {
    const version = view.streamVersion;
    const library = await refresh();
    if (version !== view.streamVersion) return;
    file = library?.recordings.find((item) => item.name === name);
    if (!file) {
      notify(library && !library.live_unavailable ? "Live audio ended." : "Live audio unavailable. Press Play to retry.");
      return;
    }
  }
  return file.live ? playAt(0) : openRecording(file.name);
}

function togglePlayback() {
  const media = view.media;
  if (!media) return;
  const position = currentPosition();
  const resume = media.paused || media.ended || media.error || !media.getAttribute("src");
  if (resume && view.info.live) return resumeLivePlayback();
  view.playing = Boolean(resume);
  view.requestedPlay = Boolean(resume);
  saveLocalState(true);
  if (view.info.live) {
    view.streamVersion++;
    view.loading = false;
    media.pause();
    media.removeAttribute("src");
    media.load();
    return;
  }
  if (resume && (media.ended || media.error || !media.getAttribute("src") || position > view.start + (media.currentTime || 0) + 0.5)) {
    playAt(position);
  } else if (resume) {
    const version = view.streamVersion;
    media.play().catch((error) => {
      if (version !== view.streamVersion || error.name === "AbortError") return;
      view.playing = false;
      view.requestedPlay = false;
      saveLocalState(true);
      notify(error.message);
    });
  } else media.pause();
}

async function toggleFullscreen() {
  try {
    if (document.fullscreenElement === el.video) await document.exitFullscreen();
    else await el.video.requestFullscreen();
  } catch (error) {
    notify(`Fullscreen failed: ${error.message}`);
  }
}

el.play.addEventListener("click", togglePlayback);
el.previous.addEventListener("click", () => stepRecording(-1));
el.next.addEventListener("click", () => stepRecording(1));
el["skip-back"].addEventListener("click", () => seekTo(currentPosition() - 30));
el["skip-forward"].addEventListener("click", () => seekTo(currentPosition() + 30));
el["add-bookmark"].addEventListener("click", () => changeBookmark());
el["bookmark-note"].addEventListener("keydown", (event) => {
  if (event.key === "Enter") { event.preventDefault(); changeBookmark(); }
});
document.addEventListener("keydown", (event) => {
  if (event.key !== " " || event.repeat || event.altKey || event.ctrlKey || event.metaKey || !view.media) return;
  const target = event.target;
  if (target instanceof Element && (target.isContentEditable || target.closest("button, input, select, textarea, a, summary, [role='button']"))) return;
  event.preventDefault();
  togglePlayback();
});
el.video.addEventListener("click", () => {
  clearTimeout(videoClickTimer);
  const name = view.current;
  videoClickTimer = setTimeout(() => {
    if (view.current === name && view.media === el.video) togglePlayback();
  }, 300);
});
el.video.addEventListener("dblclick", () => {
  clearTimeout(videoClickTimer);
  toggleFullscreen();
});
function commitSeek() {
  clearTimeout(seekReleaseTimer);
  if (!view.media || !view.info) return;
  seekTo(Number(el.seek.value));
}

function finishSeekAfterRelease() {
  if (!view.seeking) return;
  clearTimeout(seekReleaseTimer);
  // A normal change event commits first. Recover if the browser drops it.
  seekReleaseTimer = setTimeout(() => {
    if (view.seeking) commitSeek();
  }, 50);
}

el.seek.addEventListener("input", () => {
  view.seeking = true;
  const position = Number(el.seek.value);
  el.elapsed.textContent = formatTime(position);
  syncChat(position);
});
el.seek.addEventListener("change", commitSeek);
el.seek.addEventListener("keyup", finishSeekAfterRelease);
window.addEventListener("pointerup", finishSeekAfterRelease);
window.addEventListener("pointercancel", finishSeekAfterRelease);
window.addEventListener("blur", finishSeekAfterRelease);
el.volume.addEventListener("input", () => {
  for (const media of [el.video, el.audio]) media.volume = Number(el.volume.value);
  saveLocalState(true);
});
el.fullscreen.addEventListener("click", toggleFullscreen);
window.addEventListener("pagehide", () => {
  view.leaving = true;
  saveLocalState(true);
  saveProgress(true);
});
window.addEventListener("pageshow", () => { view.leaving = false; });
document.addEventListener("visibilitychange", () => {
  if (!document.hidden) return checkDownloads();
  saveLocalState(true);
  saveProgress(true);
});

async function initialize() {
  const saved = readLocalState();
  if (saved && typeof saved === "object") {
    if (Number.isFinite(saved.volume) && saved.volume >= 0 && saved.volume <= 1) el.volume.value = saved.volume;
    if (typeof saved.search === "string") el.search.value = saved.search;
    if ([...el.sort.options].some((option) => option.value === saved.sort)) el.sort.value = saved.sort;
    if (["all", "watched", "unwatched", "favorites"].includes(saved.filter)) {
      view.filter = saved.filter;
      document.querySelectorAll(".filter").forEach((button) => {
        button.classList.toggle("active", button.dataset.filter === view.filter);
        button.setAttribute("aria-pressed", String(button.dataset.filter === view.filter));
      });
    }
  }
  if (typeof saved?.name === "string") savedPlayback = saved;
  await refresh();
}

checkDownloads();
initialize();
setInterval(checkDownloads, 4000);
setInterval(refresh, 60_000);
