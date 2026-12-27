/*
 * Intellexor STT worker: parakeet.js (onnxruntime-web) behind the task
 * protocol mic.js speaks. Runs NVIDIA Parakeet TDT 0.6B v2 from
 * ysdede/parakeet-tdt-0.6b-v2-onnx — the configuration proven to work in
 * browsers by https://github.com/ysdede/parakeet.js: fp32 encoder on WebGPU
 * with the int8 decoder on wasm, falling back to int8/wasm everywhere when
 * WebGPU is unavailable. The model choice is a hard requirement: Parakeet,
 * not Whisper. Everything runs client-side — audio never leaves the browser.
 *
 * Why parakeet.js instead of transformers.js: transformers.js buffers whole
 * model files and wraps them in a Response for its cache — Chrome rejects
 * buffers over ~2 GB ("ArrayBuffer/ArrayBufferView size exceeds the
 * supported range"), which broke both the CTC model's fp16 export (broken
 * weights: all-NaN logits) and its fp32 export (2.4 GB). parakeet.js
 * downloads to Blobs cached in IndexedDB and hands ORT blob URLs, which has
 * no such limit — the 2.4 GB fp32 encoder loads fine.
 *
 * The engine ships embedded with the app and is served from /stt/ (ORT 1.24.1
 * in /stt/ort/, parakeet.js in /stt/parakeet/). The model (~2.5 GB on GPU,
 * ~0.7 GB on CPU) is downloaded once from the Hugging Face hub on first use
 * and cached in IndexedDB ("parakeet-cache-db"); later sessions load from
 * cache.
 *
 * Protocol (mirrors mic.js TaskClient): request/response messages carry
 * {id, dir:"receiver", type, payload} worker-bound and {id, dir:"sender",
 * data|error} back. Out-of-band: {type:"intellexor-ready"} on startup,
 * {type:"progress", loaded, total} during model download, {type:"fallback"}
 * when WebGPU init failed and we dropped to CPU.
 */
import { fromHub } from "./stt/parakeet/index.js";

// Hard requirement: Parakeet. v2 is the parakeet.js default (English,
// 1024-token vocab); v3 is the multilingual variant.
const MODEL_KEY = "parakeet-tdt-0.6b-v2";
const WASM_PATHS = "/stt/ort/";
// Above this, use parakeet.js's sentence-aware long-audio path instead of a
// single transcribe call.
const LONG_AUDIO_SECS = 30;

let model = null;
let progress = new Map(); // file -> {loaded, total}

const post = (id, data) => self.postMessage({ id, dir: "sender", data });
const fail = (id, e) => self.postMessage({ id, dir: "sender", error: String((e && e.message) || e) });

self.postMessage({ type: "intellexor-ready" });

function onProgress(p) {
  if (!p || !p.file) return;
  const cur = progress.get(p.file) || { loaded: 0, total: 0 };
  cur.loaded = p.loaded || 0;
  cur.total = p.total || cur.total;
  progress.set(p.file, cur);
  let loaded = 0, total = 0;
  for (const v of progress.values()) { loaded += v.loaded; total += Math.max(v.total, v.loaded); }
  self.postMessage({ type: "progress", loaded, total: Math.max(total, 1) });
}

async function build(backend) {
  progress = new Map();
  return await fromHub(MODEL_KEY, {
    backend,
    // GPU: fp32 encoder (the only correct encoder dtype on WebGPU — int8 is
    // unsupported there and fp16 exports are broken) + int8 decoder on wasm.
    // CPU: int8 everything.
    encoderQuant: backend === "webgpu" ? "fp32" : "int8",
    decoderQuant: "int8",
    wasmPaths: WASM_PATHS,
    progress: onProgress,
  });
}

self.onmessage = async (e) => {
  const { id, type, payload } = e.data || {};
  if (id === undefined) return;
  try {
    if (type === "load") {
      if (model) { post(id, { device: payload.device === "webgpu" ? "webgpu" : "wasm" }); return; }
      const wantGpu = payload.device === "webgpu";
      let device = "wasm";
      try {
        model = await build(wantGpu ? "webgpu" : "wasm");
        device = wantGpu ? "webgpu" : "wasm";
      } catch (err) {
        // WebGPU can fail on old drivers or a missing adapter — drop to CPU.
        if (!wantGpu) throw err;
        self.postMessage({ type: "fallback", error: String((err && err.message) || err) });
        model = await build("wasm");
        device = "wasm";
      }
      post(id, { device });
    } else if (type === "transcribe") {
      if (!model) throw new Error("engine not loaded");
      const samples = payload.samples; // Float32Array, 16 kHz mono
      let text;
      if (samples.length > LONG_AUDIO_SECS * 16000) {
        const out = await model.transcribeLongAudio(samples, 16000);
        text = out && out.text ? out.text : "";
      } else {
        const out = await model.transcribe(samples, 16000);
        text = out && out.utterance_text ? out.utterance_text : "";
      }
      post(id, { text: text.trim() });
    } else {
      throw new Error("unknown task: " + type);
    }
  } catch (err) {
    fail(id, err);
  }
};
