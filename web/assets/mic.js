"use strict";

/*
 * Browser speech-to-text for Intellexor: parakeet.js (onnxruntime-web) in a
 * dedicated module Worker + NVIDIA Parakeet TDT 0.6B v2. The model is a hard
 * requirement: Parakeet, not Whisper. Everything runs client-side — audio
 * never leaves the browser.
 *
 * Pure record → transcribe: click the mic to record, click again to stop;
 * the whole recording is decoded once and appended to the composer. No
 * real-time / partial transcription.
 *
 * The engine ships embedded with the app and is served from /stt/ (see
 * stt-worker.js for the layout and why parakeet.js replaced transformers.js).
 * Inference runs on WebGPU when the browser exposes it (fp32 encoder), with
 * an automatic fallback to CPU wasm (int8). The model is downloaded once
 * from the Hugging Face hub on first use — with a live progress bar — and
 * cached in IndexedDB; later sessions load instantly from cache.
 */

(function () {
  const TARGET_RATE = 16000;

  const S = {
    state: "idle", // idle | loading | ready | recording | decoding
    progress: { loaded: 0, total: 0 },
    device: "", // "webgpu" | "wasm" — reported by the worker after load
    recordingSince: 0,
    error: "",
    decode: null, // {done, total} — chunked decode progress
    targetSid: null, // composer the dictation targets (data-sid of its region)
  };

  let worker = null, client = null, loaded = false, loadPromise = null;
  let mediaStream = null, audioCtx = null, sourceNode = null, procNode = null, workletNode = null, sinkNode = null;
  let chunks = [], totalSamples = 0, tickTimer = null;
  // onUpdate/onText receive the target session id so the app can rebuild the
  // right composer and insert the transcript there (tiles have one composer
  // each; dictation belongs to the tile whose mic was clicked).
  const hooks = { onUpdate: () => {}, onText: () => {}, toast: () => {} };

  const el = (tag, cls, html) => {
    const e = document.createElement(tag);
    if (cls) e.className = cls;
    if (html !== undefined) e.innerHTML = html;
    return e;
  };
  const fmtMB = (n) => (n / 1048576).toFixed(1) + " MB";
  // fp32 encoder (GPU) ~2.5 GB with the int8 decoder; int8 everything (CPU) ~0.7 GB
  const modelSize = () => (S.device === "wasm" ? "~0.7 GB" : "~2.5 GB");
  const upd = () => hooks.onUpdate(S.targetSid);
  const recSecs = () => Math.max(0, Math.round((Date.now() - S.recordingSince) / 1000));

  // The composer rebuilds on every update — never do it more than ~5x/s.
  // More importantly, a rebuild wipes the DOM, so a tick landing between
  // pointerdown and click replaces the mic button under the cursor and
  // swallows the press that should stop the dictation. Live numbers
  // (recording timer, download/transcribe progress) are therefore patched
  // in place; the composer is only rebuilt on real state changes.
  let lastUpd = 0;
  const updThrottled = () => {
    const now = Date.now();
    if (now - lastUpd > 200) { lastUpd = now; upd(); }
  };
  // The dictation target's composer region. Only the current session's
  // region carries the #composer-region id; tiled panes are found by sid.
  const regionEl = (sid) => {
    if (sid == null) return document.querySelector("#composer-region");
    const v = window.CSS && CSS.escape ? CSS.escape(String(sid)) : String(sid).replace(/"/g, '\\"');
    return document.querySelector('.composer-region[data-sid="' + v + '"]');
  };
  const patch = (sel, fn) => {
    const region = regionEl(S.targetSid);
    if (!region) return;
    const t = region.querySelector(sel);
    if (t) fn(t);
    else updThrottled(); // dock missing — rebuild to restore it
  };
  const patchRecSecs = () =>
    patch(".mic-rec-secs", (t) => { t.textContent = String(recSecs()); });
  const patchDownload = () => {
    const { loaded: done, total } = S.progress;
    const pct = total > 0 ? Math.min(100, (done / total) * 100) : 0;
    patch(".mic-dl-pct", (t) => { t.textContent = pct.toFixed(0) + "%"; });
    patch(".mic-dl-fill", (t) => { t.style.width = pct.toFixed(1) + "%"; });
    patch(".mic-dl-sub", (t) => {
      t.innerHTML = total > 0
        ? `${fmtMB(done)} of ${fmtMB(total)} — downloaded once, cached in your browser`
        : "preparing download — cached in your browser after the first run";
    });
  };
  const decodeProg = () =>
    S.decode && S.decode.total > 1 ? ` — segment ${S.decode.done}/${S.decode.total}` : "";
  const patchDecode = () => patch(".mic-decode-prog", (t) => { t.textContent = decodeProg(); });

  // ---- worker plumbing (mirrors the worker's task protocol) ----

  class TaskClient {
    constructor(w) {
      this.tasks = new Map();
      this.counter = 0;
      w.addEventListener("message", (e) => {
        const msg = e.data || {};
        if (msg.type === "progress") {
          S.progress = { loaded: msg.loaded || 0, total: msg.total || 0 };
          patchDownload();
          return;
        }
        if (msg.type === "fallback") {
          S.device = "wasm";
          hooks.toast("WebGPU unavailable — speech-to-text falling back to CPU", true);
          upd();
          return;
        }
        if (msg.type === "decode-progress") {
          S.decode = { done: msg.done || 0, total: msg.total || 0 };
          patchDecode();
          return;
        }
        const { id, dir, data, error } = msg;
        if (id === undefined || dir !== "sender") return;
        const t = this.tasks.get(id);
        if (!t) return;
        this.tasks.delete(id);
        error ? t.reject(new Error(error)) : t.resolve(data);
      });
    }
    post(type, payload, transfer) {
      return new Promise((resolve, reject) => {
        const id = ++this.counter;
        this.tasks.set(id, { resolve, reject });
        worker.postMessage({ id, type, dir: "receiver", payload }, transfer || []);
      });
    }
  }

  async function ensureWorker() {
    if (worker) return;
    // A module worker (needed for the ESM imports) — served straight from
    // the app so relative imports resolve against the origin.
    worker = new Worker("/stt-worker.js", { type: "module" });
    client = new TaskClient(worker);
    await new Promise((resolve, reject) => {
      const to = setTimeout(() => {
        worker.removeEventListener("message", onMsg);
        reject(new Error("engine init timeout"));
      }, 60000);
      const onMsg = (e) => {
        if (e.data && e.data.type === "intellexor-ready") {
          clearTimeout(to);
          worker.removeEventListener("message", onMsg);
          resolve();
        }
      };
      worker.addEventListener("message", onMsg);
    });
  }

  // Idempotent: concurrent callers share one in-flight load.
  function ensureModel() {
    if (loaded) return Promise.resolve(true);
    if (!loadPromise) {
      S.state = "loading"; S.error = ""; S.progress = { loaded: 0, total: 0 }; upd();
      loadPromise = (async () => {
        try {
          await ensureWorker();
          // provisional — the worker confirms (or falls back to wasm)
          S.device = navigator.gpu ? "webgpu" : "wasm";
          const res = await client.post("load", {
            device: navigator.gpu ? "webgpu" : "wasm",
          });
          S.device = (res && res.device) || "wasm";
          loaded = true;
          S.state = "ready";
          upd();
          return true;
        } catch (e) {
          S.error = (e && e.message) || String(e);
          S.state = "idle";
          loadPromise = null; // allow a retry on the next attempt
          upd();
          hooks.toast("Speech model init failed: " + S.error, true);
          return false;
        }
      })();
    }
    return loadPromise;
  }

  function downsample(buffer, fromRate) {
    if (fromRate === TARGET_RATE) return buffer;
    const ratio = fromRate / TARGET_RATE;
    const newLen = Math.round(buffer.length / ratio);
    const out = new Float32Array(newLen);
    let oi = 0, bi = 0;
    while (oi < newLen) {
      const next = Math.round((oi + 1) * ratio);
      let acc = 0, n = 0;
      for (let i = bi; i < next && i < buffer.length; i++) { acc += buffer[i]; n++; }
      out[oi++] = acc / Math.max(n, 1);
      bi = next;
    }
    return out;
  }

  function mergeChunks(list, total) {
    const out = new Float32Array(total);
    let off = 0;
    for (const c of list) { out.set(c, off); off += c.length; }
    return out;
  }

  async function decodeSamples(samples) {
    const res = await client.post("transcribe", { samples }, [samples.buffer]);
    return (res && res.text ? res.text : "").trim();
  }

  async function startRecording() {
    mediaStream = await navigator.mediaDevices.getUserMedia({
      audio: { channelCount: 1, echoCancellation: true, noiseSuppression: true },
    });
    audioCtx = new AudioContext({ sampleRate: TARGET_RATE });
    // A suspended context silently captures nothing — e.g. when the page
    // was restored from a back-forward cache or the webview throttles us.
    if (audioCtx.state === "suspended") { try { await audioCtx.resume(); } catch {} }
    sourceNode = audioCtx.createMediaStreamSource(mediaStream);
    // Reset the buffer before anything can flow into it, and mark
    // recording BEFORE the graph is wired: the chunk callback drops
    // samples captured outside the recording window.
    chunks = []; totalSamples = 0;
    S.recordingSince = Date.now();
    S.state = "recording";
    const onChunk = (samples) => {
      if (S.state !== "recording") return;
      const s = downsample(samples, audioCtx.sampleRate);
      chunks.push(new Float32Array(s));
      totalSamples += s.length;
    };
    // Every capture path drains through this silent sink into the
    // destination: engines only pull nodes reachable from the destination,
    // and a zero-output capture node is never processed on some of them
    // (WebKitGTK/Safari). Gain 0 keeps it inaudible — no echo.
    sinkNode = audioCtx.createGain();
    sinkNode.gain.value = 0;
    sinkNode.connect(audioCtx.destination);

    // Preferred capture: AudioWorklet (audio render thread — no dropped
    // or repeated buffers). Fallback: deprecated ScriptProcessor (main
    // thread, glitches under load) for browsers without worklet support.
    let usedWorklet = false;
    try {
      await audioCtx.audioWorklet.addModule("/mic-worklet.js");
      workletNode = new AudioWorkletNode(audioCtx, "intellexor-capture");
      workletNode.port.onmessage = (e) => onChunk(e.data);
      sourceNode.connect(workletNode);
      workletNode.connect(sinkNode);
      usedWorklet = true;
    } catch {}
    if (!usedWorklet) {
      procNode = audioCtx.createScriptProcessor(4096, 1, 1);
      procNode.onaudioprocess = (e) => onChunk(e.inputBuffer.getChannelData(0));
      sourceNode.connect(procNode);
      procNode.connect(sinkNode); // required to pull ScriptProcessor — via mute, not speakers
    }

    upd();

    // recording-timer display only — patch the seconds counter in place.
    // A full composer rebuild every second replaces the mic button under
    // the cursor mid-click and swallows the press that stops dictation.
    tickTimer = setInterval(patchRecSecs, 1000);
  }

  function stopRecording() {
    clearInterval(tickTimer); tickTimer = null;
    try { workletNode && workletNode.disconnect(); } catch {}
    try { workletNode && (workletNode.port.onmessage = null); } catch {}
    workletNode = null;
    try { procNode && (procNode.onaudioprocess = null); } catch {}
    try { procNode && procNode.disconnect(); } catch {}
    try { sourceNode && sourceNode.disconnect(); } catch {}
    try { sinkNode && sinkNode.disconnect(); } catch {}
    if (mediaStream) for (const t of mediaStream.getTracks()) t.stop();

    S.state = "decoding";
    S.decode = null;
    upd();
    const finish = () => {
      try { audioCtx && audioCtx.close(); } catch {}
      audioCtx = null; procNode = null; sourceNode = null; mediaStream = null; sinkNode = null;
      chunks = []; totalSamples = 0;
      S.state = "ready";
      S.decode = null;
      upd();
    };
    if (totalSamples > 0) {
      const targetSid = S.targetSid;
      const all = mergeChunks(chunks, totalSamples);
      chunks = [];
      decodeSamples(all)
        .then((text) => { finish(); if (text) hooks.onText(text, targetSid); })
        .catch((e) => {
          hooks.toast("Transcription failed: " + (e.message || e), true);
          finish();
        });
    } else {
      finish();
    }
  }

  async function toggle(region) {
    if (S.state === "recording") { stopRecording(); return; }
    if (S.state === "decoding") return;
    // Dictation targets the composer whose mic was clicked — in tiled mode
    // that can be a pane other than the current session's. Stopping (or a
    // second click while decoding) must not re-target, so this is only set
    // when a new recording starts.
    S.targetSid = region && region.dataset ? region.dataset.sid : null;
    if (!window.caches) {
      hooks.toast("Speech-to-text needs a secure context (https:// or localhost)", true);
      return;
    }
    if (!navigator.mediaDevices || !navigator.mediaDevices.getUserMedia) {
      hooks.toast("Microphone unavailable — requires a secure context (https:// or localhost)", true);
      return;
    }
    // Load on first use only — the ~1.2 GB download must never start
    // unless the user actually asked for speech-to-text.
    if (S.state === "loading" || !loaded) {
      const ok = await ensureModel();
      if (!ok) return;
    }
    try {
      await startRecording();
    } catch (e) {
      S.state = "ready";
      upd();
      hooks.toast("Microphone: " + (e.message || e), true);
    }
  }

  async function clearCache() {
    try {
      // parakeet.js caches model blobs in IndexedDB ("parakeet-cache-db").
      const del = await new Promise((resolve, reject) => {
        const req = indexedDB.deleteDatabase("parakeet-cache-db");
        req.onsuccess = () => resolve(true);
        req.onerror = () => reject(req.error || new Error("deleteDatabase failed"));
        req.onblocked = () => resolve(true); // another tab holds it open
      });
      if (!del) throw new Error("deleteDatabase blocked");
      S.progress = { loaded: 0, total: 0 };
      hooks.toast("Cached speech model deleted (reload to re-download)");
    } catch (e) {
      hooks.toast("Cache clear failed: " + (e.message || e), true);
    }
  }

  function dockNode(sid) {
    if (S.state === "idle" || S.state === "ready") return null;
    // The dock belongs only in the composer dictation is targeting; other
    // tiles (re)building their composer must not get a copy.
    if (sid !== undefined && sid !== S.targetSid) return null;
    const d = el("div", "dock mic-dock");
    if (S.state === "loading") {
      const { loaded: done, total } = S.progress;
      const pct = total > 0 ? Math.min(100, (done / total) * 100) : 0;
      const head = el("div", "d-head");
      head.innerHTML =
        `<span class="d-title">Downloading speech model <span class="mic-model">parakeet-tdt-0.6b-v2 · ${S.device === "wasm" ? "cpu" : "webgpu"} · ${modelSize()}</span></span>` +
        `<span class="mic-dl-pct mic-dock-pct">${pct.toFixed(0)}%</span>`;
      d.appendChild(head);
      const bar = el("div", "mic-progress");
      bar.innerHTML = `<div class="mic-progress-fill mic-dl-fill" style="width:${pct.toFixed(1)}%"></div>`;
      d.appendChild(bar);
      d.appendChild(
        el("div", "mic-dl-sub mic-dock-sub",
          total > 0
            ? `${fmtMB(done)} of ${fmtMB(total)} — downloaded once, cached in your browser`
            : "preparing download — cached in your browser after the first run")
      );
      const actions = el("div", "d-actions");
      const cancel = el("button", "btn ghost", "Cancel");
      cancel.onclick = cancelDownload;
      actions.appendChild(cancel);
      d.appendChild(actions);
    } else if (S.state === "recording") {
      const head = el("div", "d-head");
      head.innerHTML =
        `<span class="rec-dot"></span><span class="d-title">Recording — <span class="mic-rec-secs">${recSecs()}</span>s · click the mic to stop</span>`;
      d.appendChild(head);
    } else if (S.state === "decoding") {
      const head = el("div", "d-head");
      const dev = S.device === "webgpu" ? "On GPU" : "On CPU";
      head.innerHTML = `<span class="d-title">Transcribing<span class="mic-decode-prog">${decodeProg()}</span>…</span>` +
        `<span class="mic-device">${dev}</span>`;
      d.appendChild(head);
    }
    return d;
  }

  function cancelDownload() {
    // Model downloads can't be aborted cleanly — kill the worker and start
    // over on the next toggle.
    if (worker) { try { worker.terminate(); } catch {} }
    worker = null; client = null; loaded = false; loadPromise = null;
    S.state = "idle";
    upd();
  }

  window.IntellexorMic = {
    init(h) { Object.assign(hooks, h); },
    toggle,
    state: () => S.state,
    // true when the given composer region's session is the dictation target
    targets: (sid) => S.targetSid != null && sid === S.targetSid,
    dockNode,
    clearCache,
  };
})();
