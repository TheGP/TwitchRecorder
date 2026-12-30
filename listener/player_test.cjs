const test = require("node:test");
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const vm = require("node:vm");
const { parseHTML } = require("linkedom");

const web = (name) => fs.readFileSync(path.join(__dirname, "web", name), "utf8");
const tick = () => new Promise(setImmediate);

async function player(options = {}) {
  const { document, Element, Event } = parseHTML(web("index.html"));
  const recording = { name: "testdj-2026-11-16.ts", size: 1000, modified: "2026-11-16", has_chat: true, bookmarks: [], ...options.recording };
  const requests = [];
  const storage = options.storage || new Map();
  const windowEvents = new Map();
  for (const media of document.querySelectorAll("audio, video")) {
    media.currentTime = 0;
    media.paused = true;
    media.pause = () => { media.paused = true; };
    media.load = () => { media.currentTime = 0; media.ended = false; media.error = null; };
    media.play = async () => {
      if (media.ended) media.currentTime = 0;
      media.ended = false;
      media.paused = false;
      media.dispatchEvent(new Event("playing"));
    };
    Object.defineProperty(media, "src", { get: () => media.getAttribute("src"), set: (value) => media.setAttribute("src", value) });
  }
  const fetch = async (url, request = {}) => {
    requests.push({ url, ...request });
    let value = {};
    if (url === "/api/recordings") value = { folder: "/test", recordings: [structuredClone(recording)], ...options.library?.() };
    else if (url.endsWith("/info")) value = { kind: "audio", duration: 120 };
    else if (url === "/api/progress") {
      const update = JSON.parse(request.body);
      recording.progress = update.seconds;
      recording.progress_stamp = {...update.stamp, revision: (recording.progress_stamp?.revision || 0) + 1};
      value = {seconds: update.seconds, stamp: recording.progress_stamp};
    }
    else if (url.includes("/bookmarks")) {
      if (request.method === "POST") {
        const { live, seconds, label } = JSON.parse(request.body);
        recording.bookmarks.push({ id: "saved-bookmark", seconds: live ? 90 : seconds, label });
      }
      if (request.method === "DELETE") recording.bookmarks = [];
      value = { bookmarks: structuredClone(recording.bookmarks) };
    }
    return { ok: true, json: async () => value, text: async () => JSON.stringify(value) };
  };
  const context = vm.createContext({
    document, Element, Event, console, URL, AbortController, setTimeout, clearTimeout, crypto: require("node:crypto").webcrypto,
    setInterval: () => 0, window: { addEventListener: (event, handler) => windowEvents.set(event, handler) }, Image: class {},
    localStorage: { getItem: (key) => storage.get(key) ?? null, setItem: (key, value) => storage.set(key, value) }, fetch
  });
  vm.runInContext(web("chat-emotes.js"), context);
  vm.runInContext(web("app.js"), context);
  await tick();
  const run = (code) => vm.runInContext(code, context);
  if (!options.initializeOnly) await run(`openRecording(${JSON.stringify(recording.name)}, { shouldPlay: false, start: 10 })`);
  return { document, run, requests, context, recording, Event, storage, windowEvents };
}

test("an early end resumes the interrupted stream without clearing its position", async () => {
  const { run, storage } = await player();
  run(`view.playing = true; view.requestedPlay = true;
    view.media.currentTime = 45; view.media.dispatchEvent(new Event('timeupdate'));
    view.media.paused = true; view.media.ended = true;
    view.media.dispatchEvent(new Event('ended'));`);
  await tick();
  assert.equal(run("currentPosition()"), 55);
  assert.match(run("view.media.src"), /start=55\.000$/);
  assert.equal(JSON.parse(storage.get("twitch-listener-player-v1")).position, 55);
  assert.equal(run("view.recordings[0].watched"), undefined);
});

test("decoder clock resets and failed retries retain the last listening position", async () => {
  const { run, requests, storage } = await player();
  run(`view.playing = true; view.requestedPlay = true;
    view.media.currentTime = 45; view.media.dispatchEvent(new Event('timeupdate'));
    view.media.currentTime = 0; view.media.dispatchEvent(new Event('timeupdate'));
    view.media.error = {code: 2}; view.media.dispatchEvent(new Event('error'));`);
  await tick();
  assert.match(run("view.media.src"), /start=55\.000$/);
  run(`view.media.error = {code: 2}; view.media.dispatchEvent(new Event('error'));
    view.media.paused = true; view.media.dispatchEvent(new Event('pause'));`);
  assert.equal(run("view.media.getAttribute('src')"), null);
  run("togglePlayback()");
  await tick();
  assert.equal(run("currentPosition()"), 55);
  assert.match(run("view.media.src"), /start=55\.000$/);
  assert.equal(JSON.parse(storage.get("twitch-listener-player-v1")).position, 55);
  assert.ok(requests.filter((r) => r.url === "/api/progress").every((r) => JSON.parse(r.body).seconds >= 55));
});

test("Play on an ended stream reloads at its checkpoint instead of replaying from zero", async () => {
  const { run } = await player();
  run(`view.media.currentTime = 45; view.media.dispatchEvent(new Event('timeupdate'));
    view.media.paused = true; view.media.ended = true; togglePlayback();`);
  await tick();
  assert.equal(run("currentPosition()"), 55);
  assert.match(run("view.media.src"), /start=55\.000$/);
});

test("backgrounding and closing the page save the checkpoint after the media clock resets", async () => {
  const { run, document, Event, windowEvents, requests, storage } = await player();
  run(`view.media.currentTime = 45; view.media.dispatchEvent(new Event('timeupdate'));
    view.media.currentTime = 0;`);
  document.hidden = true;
  document.dispatchEvent(new Event("visibilitychange"));
  windowEvents.get("pagehide")();
  await tick();
  assert.equal(JSON.parse(storage.get("twitch-listener-player-v1")).position, 55);
  assert.ok(requests.filter((r) => r.url === "/api/progress").every((r) => JSON.parse(r.body).seconds === 55));
});

test("reopening watched recordings and positions near the end never selects zero", async () => {
  const { run, recording } = await player({ recording: { watched: true, progress: 119.8 }, initializeOnly: true });
  await run(`openRecording(${JSON.stringify(recording.name)}, {shouldPlay: false})`);
  assert.equal(run("view.start"), 119.5);
  assert.match(run("view.media.src"), /start=119\.500$/);
});

test("a zero left by the old player cannot override positive server progress on reload", async () => {
  const name = "testdj-2026-11-16.ts";
  const storage = new Map([["twitch-listener-player-v1", JSON.stringify({name, position: 0})]]);
  const { run } = await player({ storage, recording: {progress: 55}, initializeOnly: true });
  await tick();
  assert.equal(run("view.start"), 55);
});

test("close dispatches immediately and older responses cannot overwrite the latest progress", async () => {
  const { run, context, windowEvents } = await player();
  const writes = [];
  const replies = [];
  context.fetch = async (url, options) => {
    assert.equal(url, "/api/progress");
    const update = JSON.parse(options.body);
    writes.push(update.seconds);
    await new Promise((resolve) => replies.push(resolve));
    return {ok: true, json: async () => ({seconds: update.seconds, stamp: {...update.stamp, revision: update.stamp.sequence}})};
  };
  run("view.media.currentTime = 45; saveProgress(true)");
  run("view.media.currentTime = 65");
  windowEvents.get("pagehide")();
  assert.deepEqual(writes, [55, 75]);
  replies[1]();
  await tick();
  replies[0]();
  await tick();
  assert.equal(run("view.recordings[0].progress"), 75);
  run("seekTo(0)");
  assert.deepEqual(writes, [55, 75, 0]);
  replies[2]();
  await tick();
  assert.equal(run("currentPosition()"), 0);
  assert.equal(run("view.recordings[0].progress"), 0);
});

test("stale local backups and the old open-player position cannot override newer server progress", async () => {
  const name = "testdj-2026-11-16.ts";
  for (const backup of [20, {seconds: 20, revision: 1, client: "old", sequence: 3, dirty: true},
    {seconds: 20, revision: 5, client: "other", sequence: 3, dirty: false}]) {
    const storage = new Map([
      ["twitch-listener-positions-v1", JSON.stringify({[name]: backup})],
      ["twitch-listener-player-v1", JSON.stringify({name, position: 20})]
    ]);
    const {run, recording} = await player({storage, initializeOnly: true,
      recording: {progress: 90, progress_stamp: {revision: 5, client: "other", sequence: 4}}});
    await tick();
    assert.equal(run("currentPosition()"), 90);
    run("saveProgress(true)");
    await tick();
    assert.equal(recording.progress, 90);
  }
});

test("unsaved local positions recover only against their base version or their own earlier save", async () => {
  const name = "testdj-2026-11-16.ts";
  for (const stamp of [{revision: 1, client: "other", sequence: 1}, {revision: 2, client: "old", sequence: 2}]) {
    const storage = new Map([["twitch-listener-positions-v1", JSON.stringify({[name]: {
      seconds: 75, revision: 1, client: "old", sequence: 3, dirty: true
    }})]]);
    const {run} = await player({storage, initializeOnly: true, recording: {progress: 55, progress_stamp: stamp}});
    await run(`openRecording(${JSON.stringify(name)}, {shouldPlay: false})`);
    assert.equal(run("currentPosition()"), 75);
  }
});

test("a stale-device conflict prevents subsequent automatic saves from that tab", async () => {
  const {run, context} = await player();
  let attempts = 0;
  context.fetch = async () => { attempts++; return {ok: false, status: 409, text: async () => "newer progress saved; reload"}; };
  run("view.media.currentTime = 45; saveProgress(true)");
  await tick();
  run("view.media.currentTime = 65; saveProgress(true)");
  assert.equal(attempts, 1);
  assert.equal(run("progressSaves.get(view.current).conflict"), true);
});

test("completion keeps the final position locally, including on browser reload", async () => {
  const { run, storage, recording } = await player();
  run(`view.media.currentTime = 110; view.media.paused = true; view.media.ended = true;
    view.media.dispatchEvent(new Event('ended'));`);
  await tick();
  assert.equal(JSON.parse(storage.get("twitch-listener-player-v1")).position, 120);
  const reloaded = await player({ storage, recording, initializeOnly: true });
  await tick();
  assert.equal(reloaded.run("view.start"), 119.5);
});

test("failed progress writes are retried and local progress survives reopening a different recording", async () => {
  const { run, context, storage, recording } = await player();
  let attempts = 0;
  const fetch = context.fetch;
  context.fetch = async (url, options) => {
    if (url === "/api/progress") { attempts++; throw new Error("offline"); }
    return fetch(url, options);
  };
  run(`view.media.currentTime = 45; saveLocalState(true); saveProgress(true);`);
  await tick();
  run("saveProgress(true)");
  await tick();
  assert.equal(attempts, 2);
  await run(`openRecording('otherdj-2026-11-16.ts', {shouldPlay: false})`);
  const reloaded = await player({ storage, initializeOnly: true });
  await tick();
  await reloaded.run(`openRecording(${JSON.stringify(recording.name)}, {shouldPlay: false})`);
  assert.equal(reloaded.run("view.start"), 55);
});

test("30-second buttons clamp to the recording and preserve paused/playing state", async () => {
  const { document, run } = await player();
  assert.equal(document.getElementById("skip-forward").disabled, false);
  document.getElementById("skip-back").click();
  assert.equal(run("view.start"), 0);
  assert.equal(run("view.media.paused"), true);
  document.getElementById("skip-forward").click();
  assert.equal(run("view.start"), 30);
  assert.equal(run("view.media.paused"), true);
  run("view.media.paused = false; view.media.currentTime = 85");
  document.getElementById("skip-forward").click();
  await tick();
  assert.equal(run("view.start"), 119.5);
  assert.equal(run("view.media.paused"), false);
});

test("bookmark button saves the absolute time and note; dots jump and removal updates both views", async () => {
  const { document, run, requests } = await player();
  run("view.start = 10; view.media.currentTime = 15");
  document.getElementById("bookmark-note").value = "Great song 🎵 <script>";
  document.getElementById("add-bookmark").click();
  await tick();
  const request = requests.find((r) => r.method === "POST" && r.url.endsWith("/bookmarks"));
  assert.deepEqual(JSON.parse(request.body), { seconds: 25, label: "Great song 🎵 <script>" });
  assert.equal(document.querySelectorAll(".bookmark-marker").length, 1);
  assert.match(document.querySelector(".bookmark-jump").textContent, /0:25 · Great song/);
  assert.equal(document.querySelectorAll("#bookmark-list script").length, 0);
  assert.equal(document.getElementById("bookmark-note").value, "");
  document.querySelector(".bookmark-marker").click();
  assert.equal(run("view.start"), 25);
  assert.equal(run("view.media.paused"), true);
  await run("refresh()");
  assert.equal(document.querySelectorAll(".bookmark-marker").length, 1);
  document.querySelector(".bookmark-remove").click();
  await tick();
  assert.equal(document.querySelectorAll(".bookmark-marker").length, 0);
  assert.equal(document.querySelectorAll("#bookmark-list li").length, 0);
});

test("chat emotes preserve Unicode, remain safe text, and do not restart earlier images for new messages", async () => {
  const { document, run } = await player();
  run(`view.chatVisible = true; view.chatName = view.current;
    view.chat = [
      {offset_seconds: 1, username: 'viewer', message: '🎵 Kappa', emotes: '25:2-6'},
      {offset_seconds: 2, username: 'viewer', message: '<img src=x onerror=alert(1)>'}
    ]; syncChat(1);`);
  const first = document.querySelector(".chat-message");
  const image = first.querySelector("img");
  assert.equal(image.alt, "Kappa");
  assert.match(image.src, /emoticons\/v2\/25\//);
  assert.match(first.textContent, /🎵/u);
  run("syncChat(2)");
  assert.equal(document.querySelector(".chat-message"), first);
  assert.equal(document.querySelectorAll(".chat-messages img").length, 1);
  assert.match(document.querySelectorAll(".chat-text")[1].textContent, /<img src=x/);
  run("syncChat(0)");
  assert.equal(document.querySelectorAll(".chat-message").length, 0);
  run(`view.chat = Array.from({length: 250}, (_, i) => ({offset_seconds: i, username: 'viewer', message: 'hi'})); syncChat(249);`);
  assert.equal(document.querySelectorAll(".chat-message").length, 200);
});

test("emote catalogs include native and plugin emotes, resolve unregistered FFZ channels, and are cached", async () => {
  const { context, run } = await player();
  const calls = [];
  context.fetch = async (url) => {
    calls.push(url);
    let value = null;
    if (url.includes("sets?set_id=0")) value = [{ emoteList: [{ id: "25", code: "Kappa" }] }];
    else if (url.includes("emotes/channel/")) value = { subProducts: [{ emotes: [{ id: "emotesv2_abc", code: "djDance" }] }] };
    else if (url.includes("user?login=")) value = [{ id: "123" }];
    else if (url.endsWith("cached/emotes/global")) value = [{ id: "global", code: "Dance" }];
    else if (url.includes("betterttv.net/3/cached/users/")) value = { sharedEmotes: [{ id: "channel", code: "Dance" }] };
    else if (url.endsWith("set/global")) value = { default_sets: [1], sets: { 1: { emoticons: [{ name: "FFZ", urls: { 2: "//cdn.frankerfacez.com/emoticon/1/2" } }] } } };
    else if (url.endsWith("emote-sets/global")) value = { emotes: [{ name: "Seven", data: { host: { url: "//cdn.7tv.app/emote/abc", files: [{ name: "2x.webp" }] } } }] };
    return { ok: value !== null, status: value !== null ? 200 : 404, text: async () => JSON.stringify(value) };
  };
  const map = await run("ChatEmotes.load('testdj')");
  assert.equal(map.get("Kappa").provider, "Twitch");
  assert.equal(map.get("djDance").provider, "Twitch");
  assert.equal(map.get("Dance").url, "https://cdn.betterttv.net/emote/channel/2x");
  assert.equal(map.get("FFZ").provider, "FrankerFaceZ");
  assert.equal(map.get("Seven").provider, "7TV");
  const callsBefore = calls.length;
  assert.deepEqual([...(await run("ChatEmotes.load('testdj')"))], [...map]);
  assert.equal(calls.length, callsBefore);
  assert.equal(calls.filter((url) => url.includes("user?login=")).length, 1);
  assert.equal(run("ChatEmotes.imageURL('javascript:alert(1)')"), null);
  assert.equal(run("ChatEmotes.imageURL('https://attacker.example/image.png')"), null);
  assert.equal(run("ChatEmotes.imageURL('https://user@cdn.7tv.app/image.png')"), null);
  context.fetch = async () => { throw new Error("offline"); };
  assert.equal((await run("ChatEmotes.load('offlinechannel')")).get("Kappa").provider, "Twitch");
  const parts = run("ChatEmotes.parts({message: '🎵 Kappa hi', emotes: '25:2-6/invalid:999-1000'})");
  assert.equal(parts.find((part) => part.url)?.text, "Kappa");
  assert.equal(parts.map((part) => part.text).join(""), "🎵 Kappa hi");
});

test("failed global and channel emote lookups retry after connectivity returns", async () => {
  const { context, run } = await player();
  let online = false;
  const calls = [];
  context.fetch = async (url) => {
    calls.push(url);
    if (!online) throw new Error("offline");
    const value = url.includes("emotes/channel/")
      ? { emotes: [{ id: "emotesv2_dance", code: "djDance" }] }
      : [{ emoteList: [{ id: "25", code: "Kappa" }] }];
    return { ok: true, status: 200, text: async () => JSON.stringify(value) };
  };
  assert.equal((await run("ChatEmotes.load('testdj', '123')")).size, 0);
  const callsWhileOffline = calls.length;
  online = true;
  const recovered = await run("ChatEmotes.load('testdj', '123')");
  assert.equal(recovered.get("Kappa").provider, "Twitch");
  assert.equal(recovered.get("djDance").provider, "Twitch");
  assert.ok(calls.length > callsWhileOffline);
});

test("a failing emote provider retries without refetching healthy providers or missing channels", async () => {
  const { context, run } = await player();
  const calls = new Map();
  let recovered = false;
  const failing = "https://api.betterttv.net/3/cached/emotes/global";
  const healthy = "https://api.ivr.fi/v2/twitch/emotes/sets?set_id=0";
  const missing = "https://api.frankerfacez.com/v1/room/testdj";
  context.fetch = async (url) => {
    calls.set(url, (calls.get(url) || 0) + 1);
    if (url === failing && !recovered) return { ok: false, status: 503 };
    let value = null;
    if (url === healthy) value = [{ emoteList: [{ id: "25", code: "Kappa" }] }];
    if (url === failing) value = [{ id: "dance", code: "Dance" }];
    return { ok: value !== null, status: value !== null ? 200 : 404, text: async () => JSON.stringify(value) };
  };
  const first = await run("ChatEmotes.load('testdj', '123')");
  assert.equal(first.get("Kappa").provider, "Twitch");
  assert.equal(first.has("Dance"), false);
  recovered = true;
  const second = await run("ChatEmotes.load('testdj', '123')");
  assert.equal(second.get("Dance").provider, "BetterTTV");
  assert.equal(calls.get(failing), 2);
  assert.equal(calls.get(healthy), 1);
  assert.equal(calls.get(missing), 1);
});

test("a live recording plays in the usual player without writing archive progress", async () => {
  const { document, run, recording, requests, storage } = await player({
    recording: { live: true, has_chat: false }, initializeOnly: true
  });
  assert.equal(document.querySelector(".row-date").textContent, "Live");
  assert.equal(document.querySelector(".row-delete").disabled, true);
  await run(`openRecording(${JSON.stringify(recording.name)})`);
  assert.match(run("view.media.src"), /^\/api\/live\/.+\/stream$/);
  assert.equal(document.getElementById("seek").disabled, true);
  assert.equal(document.getElementById("bookmarks-panel").hidden, false);
  document.getElementById("bookmark-note").value = "Live highlight";
  document.getElementById("add-bookmark").click();
  await tick();
  const saved = requests.find(({ method, url }) => method === "POST" && url.endsWith("/bookmarks"));
  assert.deepEqual(JSON.parse(saved.body), { live: true, label: "Live highlight" });
  assert.match(document.querySelector(".bookmark-label").textContent, /1:30 · Live highlight/);
  assert.equal(document.querySelector(".bookmark-marker"), null);
  run("view.media.currentTime = 30; view.media.dispatchEvent(new Event('timeupdate')); togglePlayback()");
  assert.equal(run("view.media.getAttribute('src')"), null);
  run("togglePlayback()");
  assert.match(run("view.media.src"), /^\/api\/live\/.+\/stream$/);
  run("view.media.ended = true; view.media.dispatchEvent(new Event('ended'))");
  await tick();
  assert.equal(requests.some(({ url }) => url === "/api/progress" || url === "/api/watched"), false);
  assert.equal(JSON.parse(storage.get("twitch-listener-positions-v1"))[recording.name], undefined);

  recording.live = false;
  document.getElementById("bookmark-note").value = "Draft note";
  await run("refresh()");
  assert.equal(document.getElementById("add-bookmark").disabled, true);
  await run("changeBookmark()");
  assert.equal(requests.filter(({ method, url }) => method === "POST" && url.endsWith("/bookmarks")).length, 1);
  run("view.media.paused = true;");
  await run("togglePlayback()");
  assert.match(run("view.media.src"), /^\/api\/recordings\/.+\/stream\?start=0\.000$/);
  assert.equal(document.getElementById("seek").disabled, false);
  assert.equal(document.getElementById("add-bookmark").disabled, false);
  assert.equal(document.getElementById("bookmark-note").value, "Draft note");
  assert.match(document.querySelector(".bookmark-jump").textContent, /1:30 · Live highlight/);
  document.querySelector(".bookmark-jump").click();
  assert.match(run("view.media.src"), /start=90\.000$/);
});

test("a live bookmark miss refreshes the library and keeps the note through finalization", async () => {
  let library = {};
  const { document, run, recording, requests, context } = await player({
    recording: { live: true }, initializeOnly: true, library: () => library
  });
  await run(`openRecording(${JSON.stringify(recording.name)})`);
  const fetch = context.fetch;
  context.fetch = (url, options) => url.endsWith("/bookmarks") && options?.method === "POST" && recording.live
    ? Promise.resolve({ ok: false, status: 404, text: async () => "404 page not found" })
    : fetch(url, options);
  const note = document.getElementById("bookmark-note");
  note.value = "Keep this highlight";
  library = { recordings: [] };
  const listRequests = requests.filter(({ url }) => url === "/api/recordings").length;
  await run("changeBookmark()");
  assert.equal(requests.filter(({ url }) => url === "/api/recordings").length, listRequests + 1);
  assert.match(document.getElementById("notice").textContent, /still be reaching the library/);
  assert.equal(note.value, "Keep this highlight");

  recording.live = false;
  library = {};
  await run("refresh()");
  await run("openRecording(view.current, { shouldPlay: false })");
  assert.equal(note.value, "Keep this highlight");
  await run("changeBookmark()");
  assert.equal(recording.bookmarks[0].label, "Keep this highlight");
});

test("live bookmark recovery keeps availability warnings and the draft", async (t) => {
  for (const { status, library, warning } of [
    { status: 200, library: { recordings: [], live_unavailable: true }, warning: "Live recordings unavailable" },
    { status: 503, warning: "Library unavailable" }
  ]) {
    await t.test(warning, async () => {
      const { document, run, recording, context } = await player({
        recording: { live: true }, initializeOnly: true
      });
      await run(`openRecording(${JSON.stringify(recording.name)})`);
      const fetch = context.fetch;
      context.fetch = async (url, options) => {
        if (url === "/api/recordings") {
          return { ok: status === 200, status, json: async () => library, text: async () => "Service unavailable" };
        }
        if (url.endsWith("/bookmarks") && options?.method === "POST") {
          return { ok: false, status: 404, text: async () => "404 page not found" };
        }
        return fetch(url, options);
      };
      const note = document.getElementById("bookmark-note");
      note.value = "Keep this highlight";
      await run("changeBookmark()");
      assert.ok(document.getElementById("notice").textContent.startsWith(warning));
      assert.equal(note.value, "Keep this highlight");
    });
  }
});

test("a live interruption reconnects once and checks recorder availability before reporting an end", async () => {
  let library = {};
  const { document, run, recording } = await player({
    recording: { live: true }, initializeOnly: true, library: () => library
  });
  await run(`openRecording(${JSON.stringify(recording.name)})`);
  const end = () => run("view.media.paused = true; view.media.ended = true; view.media.dispatchEvent(new Event('ended'))");
  end();
  await tick();
  assert.equal(run("view.retryCount"), 1);
  assert.ok(run("view.media.src").startsWith("/api/live/"));
  end();
  await tick();
  assert.match(document.getElementById("notice").textContent, /interrupted/);

  run("togglePlayback()");
  library = { recordings: [], live_unavailable: true };
  end();
  await tick();
  assert.match(document.getElementById("notice").textContent, /unavailable/);

  library = {};
  await run("togglePlayback()");
  library = { recordings: [] };
  end();
  await tick();
  assert.equal(document.getElementById("notice").textContent, "Live audio ended.");
});

test("Play can find an archive that arrived after the live feed ended", async () => {
  let library = {};
  const { run, recording } = await player({
    recording: { live: true }, initializeOnly: true, library: () => library
  });
  await run(`openRecording(${JSON.stringify(recording.name)})`);
  library = { recordings: [] };
  run("view.media.paused = true; view.media.ended = true; view.media.dispatchEvent(new Event('ended'))");
  await tick();
  assert.equal(run("view.media.getAttribute('src')"), null);
  recording.live = false;
  library = {};
  await run("togglePlayback()");
  assert.match(run("view.media.src"), /^\/api\/recordings\/.+\/stream\?start=0\.000$/);
});


test("live recordings are pinned and visible with a saved archive filter and search", async () => {
  const saved = new Map([["twitch-listener-player-v1", JSON.stringify({
    filter: "favorites", sort: "name", search: "archive"
  })]]);
  const archive = { name: "archive-2026-11-16.ts", favorite: true, watched: true };
  const live = { name: "z-live-2026-11-16.ts", live: true };
  const { document, Event } = await player({
    initializeOnly: true, storage: saved, library: () => ({ recordings: [archive, live] })
  });
  const rows = [...document.querySelectorAll(".recording-row")];
  assert.equal(rows.length, 2);
  assert.ok(rows[0].classList.contains("row-live"));
  const button = document.getElementById("live-shortcut");
  assert.equal(button.hidden, false);
  assert.equal(button.textContent, "1 Live");
  let focused = false;
  rows[0].focus = () => { focused = true; };
  button.dispatchEvent(new Event("click"));
  assert.equal(focused, true);
});

test("Drive rows show a cloud and put icon-only download before the favorite", async () => {
  const remote = { name: "cloud-2026-12-01.ts", modified: "2026-12-01", size: 1000, remote: true, watched: true };
  const local = { name: "local-2026-12-02.ts", modified: "2026-12-02", size: 1000 };
  const { document, requests, Event } = await player({
    initializeOnly: true, library: () => ({ recordings: [local, remote] })
  });
  const download = document.querySelector(".row-download");
  const remoteRow = download.closest(".recording-row");
  const localRow = document.querySelector(".row-delete").closest(".recording-row");
  assert.ok(remoteRow.querySelector(".row-cloud svg"));
  assert.equal(download.textContent, "");
  assert.equal(download.getAttribute("aria-label"), `Download ${remote.name}`);
  assert.equal(download.nextElementSibling.className, "favorite-button row-favorite");
  assert.equal(localRow.querySelector(".row-favorite").nextElementSibling.className, "row-delete");
  download.dispatchEvent(new Event("click", { bubbles: true }));
  await tick();
  assert.ok(requests.some(({ url, method }) => url === `/api/recordings/${remote.name}/download` && method === "POST"));
});

test("a pending local removal cannot reset or reopen over another recording", async () => {
  for (const ok of [true, false]) {
    const { run, context, document } = await player({ recording: { archived: true } });
    context.window.confirm = () => true;
    const fetch = context.fetch;
    let finish;
    context.fetch = (url, options) => options?.method === "DELETE"
      ? new Promise(resolve => { finish = () => resolve({ ok, status: ok ? 200 : 409, json: async () => ({}), text: async () => "verification failed" }); })
      : fetch(url, options);
    run('view.recordings.push({name: "other.ts"})');
    const removal = run("deleteRecording(view.current)");
    await run('openRecording("other.ts", { start: 45 })');
    finish();
    await removal;
    assert.equal(run("view.current"), "other.ts");
    assert.equal(run("view.start"), 45);
    assert.equal(document.getElementById("play").disabled, false);
    assert.equal(document.getElementById("player-panel").classList.contains("is-empty"), false);
  }
});

test("changing recordings aborts the previous inspection", async () => {
  const { run, context, recording } = await player({ initializeOnly: true });
  const fetch = context.fetch;
  let signal;
  context.fetch = (url, options) => {
    if (!url.endsWith("/slow.ts/info")) return fetch(url, options);
    signal = options.signal;
    return new Promise((_, reject) => signal.addEventListener("abort", () => reject(signal.reason)));
  };
  const first = run('openRecording("slow.ts")');
  await run(`openRecording(${JSON.stringify(recording.name)})`);
  assert.equal(signal.aborted, true);
  await first;
  assert.equal(run("view.current"), recording.name);
  assert.equal(run("view.info.duration"), 120);
});

test("favoriting keeps the existing row and updates deletion protection", async () => {
  const { run, document, requests } = await player();
  const row = document.querySelector(".recording-row");
  await run("setFavorite(view.current, true)");
  assert.equal(document.querySelector(".recording-row"), row);
  assert.equal(row.querySelector(".row-favorite").getAttribute("aria-pressed"), "true");
  assert.equal(row.querySelector(".row-delete").disabled, true);
  assert.equal(requests.filter(r => r.url === "/api/recordings").length, 1);
  await run('view.filter = "favorites"; setFavorite(view.current, false)');
  assert.equal(document.querySelector(".recording-row"), null);
});

test("permanent delete is disabled until the archive listing is available", async () => {
  let unavailable = true;
  const { document, run } = await player({ library: () => ({ archive_unavailable: unavailable }) });
  assert.equal(document.querySelector(".row-delete").disabled, true);
  unavailable = false;
  await run("refresh()");
  assert.equal(document.querySelector(".row-delete").disabled, false);
});

test("a delayed refresh preserves a confirmed favorite and applies other updates", async () => {
  const { run, context, document, recording } = await player();
  const original = context.fetch;
  let finish;
  context.fetch = (url, options) => {
    if (url !== "/api/recordings") return original(url, options);
    const snapshot = { ...recording, favorite: false, watched: true };
    return new Promise(resolve => {
      finish = () => resolve({ ok: true, json: async () => ({ recordings: [snapshot] }) });
    });
  };
  const pending = run("refresh()");
  await run("setFavorite(view.current, true)");
  finish();
  await pending;
  assert.equal(run("view.recordings[0].watched"), true);
  assert.equal(document.querySelector(".row-favorite").getAttribute("aria-pressed"), "true");
  assert.equal(document.querySelector(".row-delete").disabled, true);
  context.fetch = original;
  await run("refresh()");
  assert.equal(document.querySelector(".row-delete").disabled, false);
});

test("overlapping refreshes return the newest library and ignore late responses", async () => {
  const { run, context, recording, document } = await player();
  const replies = [];
  const fetch = context.fetch;
  context.fetch = (url, options) => url === "/api/recordings"
    ? new Promise((resolve, reject) => replies.push({ resolve, reject }))
    : fetch(url, options);
  const oldest = run("refresh()");
  const older = run("refresh()");
  await run("setFavorite(view.current, true)");
  const latest = run("refresh()");
  const snapshot = { folder: "/new", archive_unavailable: true, recordings: [{ ...recording, favorite: false }] };
  replies[2].resolve({ ok: true, json: async () => snapshot });
  await latest;
  replies[1].resolve({ ok: true, json: async () => ({ folder: "/old", recordings: [recording] }) });
  replies[0].reject(new Error("stale failure"));
  assert.equal(await older, snapshot);
  assert.equal(await oldest, snapshot);
  assert.equal(run("view.recordings[0].favorite"), false);
  assert.equal(document.querySelector(".row-delete").disabled, true);
  assert.equal(document.getElementById("notice").textContent, "Google Drive archive unavailable.");
});

test("scheduled transfer shows bytes and refreshes only when the directory changes", async () => {
  const recordings = [];
  const { context, run, document, requests } = await player({ initializeOnly: true, library: () => ({ recordings: [...recordings] }) });
  const fetch = context.fetch;
  let status = { revision: "1", active: { "new.ts": 2097152 } };
  context.fetch = (url, options) => url.startsWith("/api/downloads")
    ? { ok: true, json: async () => status } : fetch(url, options);
  const count = () => requests.filter(r => r.url === "/api/recordings").length;
  const before = count();
  await run("checkDownloads()");
  assert.match(document.getElementById("downloads").textContent, /new.ts.*2 MB/);
  await run("checkDownloads()");
  assert.equal(count(), before);
  recordings.push({ name: "new.ts", size: 2097152, modified: "2026-12-30" });
  status = { revision: "2", active: {} };
  await run("checkDownloads()");
  assert.equal(count(), before + 1);
  assert.ok(document.querySelector('[data-name="new.ts"]'));
  assert.ok(document.getElementById("downloads").hidden);
});

test("previous and next follow the list, skip watched and live rows, and stop at the ends", async () => {
  const recordings = ["a", "b", "c", "d", "e"].map((id, i) => ({
    name: id + ".ts", modified: "2026-12-0" + (i + 1), watched: i % 2 === 1, remote: i === 4
  }));
  recordings.push({ name: "live.ts", live: true });
  const { document, run } = await player({ initializeOnly: true, library: () => ({ recordings }) });
  const previous = document.getElementById("previous");
  const next = document.getElementById("next");
  await run('el.sort.querySelector("option[value=oldest]").selected = true; openRecording("c.ts")');
  previous.click();
  await tick();
  assert.equal(run("view.current"), "a.ts");
  assert.ok(previous.disabled);
  next.click();
  await tick();
  assert.equal(run("view.current"), "c.ts");
  next.click();
  await tick();
  assert.equal(run("view.current"), "e.ts");
  assert.ok(next.disabled);
  run('el.sort.querySelector("option[value=newest]").selected = true; renderList()');
  assert.ok(previous.disabled);
  assert.equal(next.disabled, false);
  run('el.search.value = "e.ts"; renderList()');
  assert.ok(next.disabled);
});

test("marking the current recording watched keeps navigation in the unwatched filter", async () => {
  const recordings = ["a.ts", "b.ts", "c.ts"].map(name => ({ name }));
  const { document, run } = await player({ initializeOnly: true, library: () => ({ recordings }) });
  await run('view.filter = "unwatched"; el.sort.querySelector("option[value=name]").selected = true; openRecording("b.ts")');
  recordings[1].watched = true;
  await run("refresh()");
  assert.equal(document.querySelector('[data-name="b.ts"]'), null);
  assert.equal(run("adjacentRecording(-1)"), "a.ts");
  assert.equal(run("adjacentRecording(1)"), "c.ts");
});

test("delayed Drive startup restores saved playback once unless the user chose another recording", async () => {
  for (const manual of [false, true]) {
    const remote = { name: "saved.ts", remote: true, progress: 45 };
    const key = "twitch-listener-player-v1";
    const storage = new Map([[key, JSON.stringify({ name: remote.name, playing: false })]]);
    let ready = false;
    const { run, requests } = await player({
      initializeOnly: true, storage,
      library: () => ({ archive_unavailable: !ready, recordings: [
        { name: "local.ts" }, ...(ready ? [remote] : [])
      ] })
    });
    assert.equal(run("view.current"), null);
    run("saveLocalState(true)");
    assert.equal(JSON.parse(storage.get(key)).name, remote.name);
    if (manual) await run('openRecording("local.ts", { shouldPlay: false })');
    ready = true;
    await run("refresh()");
    await tick();
    await run("refresh()");
    assert.equal(run("view.current"), manual ? "local.ts" : remote.name);
    assert.equal(run("view.media.paused"), true);
    if (!manual) assert.equal(run("currentPosition()"), 45);
    assert.equal(requests.filter(r => r.url.endsWith("/saved.ts/info")).length, manual ? 0 : 1);
  }
});

test("play and pause keep library rows and update the active icon and label", async () => {
  const { document, run } = await player();
  const row = document.querySelector(".recording-row.active");
  await run("view.media.play()");
  assert.equal(document.querySelector(".recording-row.active"), row);
  assert.equal(row.querySelector(".row-play").textContent, "Ⅱ");
  assert.match(row.getAttribute("aria-label"), /^Pause /);
  run('view.media.pause(); view.media.dispatchEvent(new Event("pause"))');
  assert.equal(document.querySelector(".recording-row.active"), row);
  assert.equal(row.querySelector(".row-play").textContent, "▶");
  assert.match(row.getAttribute("aria-label"), /^Play /);
});

test("saved Drive playback survives a failed inspection and retries once on refresh", async () => {
  const key = "twitch-listener-player-v1";
  const remote = { name: "saved.ts", remote: true, progress: 45 };
  const storage = new Map([[key, JSON.stringify({ name: remote.name, playing: true })]]);
  let ready = false;
  const { context, run } = await player({
    initializeOnly: true, storage,
    library: () => ({ archive_unavailable: !ready, recordings: ready ? [remote] : [] })
  });
  const fetch = context.fetch;
  let attempts = 0;
  let finish;
  context.fetch = async (url, options) => {
    if (url.endsWith("/info")) {
      if (++attempts === 1) throw new Error("timeout");
      await new Promise(resolve => { finish = resolve; });
    }
    return fetch(url, options);
  };
  ready = true;
  await run("refresh()");
  await tick();
  assert.equal(JSON.parse(storage.get(key)).name, remote.name);
  assert.equal(JSON.parse(storage.get(key)).playing, true);
  await run("refresh()");
  await run("refresh()");
  assert.equal(attempts, 2);
  finish();
  await tick();
  await run("refresh()");
  assert.equal(attempts, 2);
  assert.equal(run("currentPosition()"), 45);
  assert.equal(run("view.media.paused"), false);
});

test("removing a local copy cancels pending playback restoration", async () => {
  const key = "twitch-listener-player-v1";
  const file = { name: "saved.ts", archived: true };
  const storage = new Map([[key, JSON.stringify({ name: file.name, playing: true })]]);
  let ready = false;
  const { context, run } = await player({
    initializeOnly: true, storage,
    library: () => ({ archive_unavailable: !ready, recordings: ready ? [file] : [] })
  });
  context.window.confirm = () => true;
  const fetch = context.fetch;
  context.fetch = (url, options) => {
    if (url.endsWith("/info") && !file.remote) {
      return new Promise((_, reject) => options.signal.addEventListener("abort", () => reject(new Error("aborted"))));
    }
    if (options?.method === "DELETE") file.remote = true;
    return fetch(url, options);
  };
  ready = true;
  await run("refresh()");
  assert.equal(run("view.current"), file.name);
  await run("deleteRecording(view.current)");
  await tick();
  assert.equal(file.remote, true);
  assert.equal(run("view.current"), null);
  assert.equal(JSON.parse(storage.get(key)).name, null);
});

test("Drive progress refresh updates paused playback without interrupting a playing stream", async () => {
  const {run, recording, requests} = await player();
  recording.progress_stamp = {client: "drive", revision: 1, sequence: 1};
  recording.progress = 65;
  await run("refresh()");
  assert.equal(run("currentPosition()"), 65);
  assert.equal(run("view.playing"), false);
  assert.equal(run("progressSaves.get(view.current).revision"), 1);
  await run("view.media.play()");
  recording.progress_stamp.revision++;
  delete recording.progress;
  await run("refresh()");
  assert.equal(run("currentPosition()"), 65);
  assert.equal(run("view.playing"), true);
  assert.equal(requests.some(r => r.url === "/api/progress"), false);
});
