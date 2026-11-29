# Local GPU Whisper backend — design

Date: 2026-11-29 · Branch: `feat/gpu-whisper` (from `feat/media-retry`)

## Goal

Transcribe WhatsApp voice notes on this host's GPU (RTX 5060 Ti, 16 GB) with
`openai/whisper-large-v3-turbo` via Hugging Face `transformers`, so audio never
leaves the machine. The model is loaded **only while there is work** and its VRAM
is returned **automatically** when a batch (or a single call) finishes. Nothing
stays resident on the GPU between uses.

## Why now (evidence)

- `.env` has `TRANSCRIBE_BACKEND=openrouter`; OpenRouter answered 402 (no credit)
  on 2026-11-29, and that mode never falls back, so transcription through the MCP
  is broken today. whisper.cpp (`WHISPER_BIN`/`WHISPER_MODEL`) is not configured.
- The owner's local setup, verified 2026-11-29: `D:/ComfyUI/venv` has torch
  2.14.1+cu130 (CUDA available), transformers 5.24.1; the model is in the HF cache
  (`~/.cache/huggingface/hub/models--openai--whisper-large-v3-turbo`, safetensors,
  1.6 GB). ffmpeg is on PATH.
- Measured on a real 45.9 s voice note (same 589-char output on both devices):

  | Device | Load | Inference | Speed | Peak VRAM |
  | --- | --- | --- | --- | --- |
  | cuda fp16 | 1.7 s | 3.3 s | 14× real time | 1.8 GB allocated |
  | cpu fp32, 12 threads (Ryzen 9 9900X) | 1.8 s | 30.4 s | 1.5× real time | — |

- GPU total `memory.used` was 1886 MiB before and 1934 MiB right after the
  benchmark process exited: process exit returns the VRAM.
- `D:/ComfyUI/venv/Scripts/python.exe` is a launcher stub that runs
  `Python312\python.exe` as a child. Killing the stub kills the child (tested), so
  `exec.Cmd.Process.Kill()` is enough to reclaim a stuck worker.

## Approach

**On-demand Python worker whose lifetime is tied to a lease.** Chosen over:

- *One process per audio*: reloads 1.6 GB per file, and the batch fans out 8
  goroutines, which would mean 8 concurrent models.
- *whisper.cpp built with CUDA*: needs a Blackwell (sm_120) build plus a ggml
  model, and discards the setup the owner just installed.

`del model` + `torch.cuda.empty_cache()` inside a long-lived process still leaves
the CUDA context allocated, so exiting the process is the only complete release.

## Components

### 1. `whatsapp/stt_worker.py` (embedded with `go:embed`)

- Written to a temp file at spawn and run as
  `<WHISPER_GPU_PYTHON> -I -X utf8 <script>`. `-X utf8` is needed because `-I`
  ignores `PYTHONUTF8`, and pt-BR accents must survive the pipe.
- Env set by Go: `HF_HUB_OFFLINE=1`, `WAMCP_STT_MODEL`, `WAMCP_STT_DEVICE`,
  `WAMCP_STT_MIN_FREE_MB`, `WAMCP_STT_CPU_THREADS`, `WAMCP_FFMPEG`.
- **stdout carries only the protocol.** At startup the script keeps the real
  stdout for itself and points `sys.stdout` at stderr, so stray library prints
  cannot corrupt the stream.
- **Device choice** (`WHISPER_GPU_DEVICE=auto`): cuda when
  `torch.cuda.is_available()` and `mem_get_info()` free ≥ `WHISPER_GPU_MIN_FREE_MB`,
  else cpu. `cuda` and `cpu` force a device (`cuda` errors if it is unavailable or
  short of memory).
- **OOM mid-run** (`torch.cuda.OutOfMemoryError`): drop the GPU pipeline, reload
  on cpu, retry that item once, and stay on cpu until the worker exits.
- Decoding: ffmpeg → f32le mono 16 kHz → numpy, the same as the proven script.
  Generation: `return_timestamps=True` (needed for audio longer than 30 s),
  `language` from `WHISPER_LANGUAGE`, `task=transcribe`.
- Exits 0 on stdin EOF.

**Protocol (JSON Lines).**

- Startup: the worker prints `{"ready":true,"device":"cuda","free_mb":15172,"load_s":1.7}`,
  or `{"ready":false,"error":"..."}` and exits.
- Request (Go → worker): `{"id":1,"path":"C:\\...\\x.ogg","language":"pt"}`.
- Response: `{"id":1,"text":"...","device":"cuda","infer_s":3.3}` or
  `{"id":1,"error":"..."}`.

### 2. `whatsapp/transcribe_gpu.go`: the `gpuWhisper` manager

- **Lease.** `Hold() (release func())` keeps a reference count. When it drops to
  0, the worker is closed (stdin closed, wait up to 10 s, then `Kill()`) right away
  if `WHISPER_GPU_IDLE_SECONDS=0` (the default), or after that many seconds
  otherwise. A new `Hold` cancels a pending idle close.
- **`Transcribe(ctx, path) (text, device string, err error)`** takes its own
  lease, waits for the single inference slot (a 1-slot semaphore that respects
  `ctx`), starts the worker lazily (waiting for `ready`, bounded by `ctx` and a
  120 s startup cap), then sends one request and waits for the matching response.
- **Failures.**
  - `ctx` expires during inference: kill the worker and return the ctx error; the
    next request respawns it.
  - Worker dies or emits garbage: kill it, return an error for that item, and
    respawn on the next request.
  - `{"error":...}` response: return it as that item's error and keep the worker.
- The worker's stderr goes to the server log, line by line, capped.
- **Testability.** The spawn command is injectable. Tests use the Go
  helper-process pattern (the test binary re-executes itself as a fake worker), so
  real processes and real pipes are exercised without Python or a GPU.

### 3. Wiring

- `TranscribeConfig` gains `GPU GPUWhisperConfig`. Defaults:

  | Variable | Default | Notes |
  | --- | --- | --- |
  | `WHISPER_GPU_PYTHON` | — | Required for `gpu`. No default, so `D:/ComfyUI` is never hardcoded. |
  | `WHISPER_GPU_MODEL` | `openai/whisper-large-v3-turbo` | |
  | `WHISPER_GPU_DEVICE` | `auto` | `auto`, `cuda` or `cpu`. |
  | `WHISPER_GPU_MIN_FREE_MB` | `3000` | |
  | `WHISPER_GPU_IDLE_SECONDS` | `0` | |
  | `WHISPER_GPU_CPU_THREADS` | `0` | 0 = the torch default. |

  `WHISPER_LANGUAGE` is reused.
- `TRANSCRIBE_BACKEND=gpu` is a new value. `local` keeps meaning whisper.cpp, and
  `auto` is unchanged. In `gpu` mode there is **no** fallback to OpenRouter (audio
  stays on the host) and none to whisper.cpp; the CPU fallback lives inside the
  worker.
- `TranscribeWithBackend` routes `gpu` to the manager and labels the result
  `gpu(cuda)` or `gpu(cpu)`, which shows up in the existing
  `transcribed %s via %s` log line.
- `Client` holds one `*gpuWhisper`, created in `NewClient` when the backend is
  `gpu`. `TranscribeBatch` calls `Hold()` before fanning out and releases after
  `wg.Wait()`, so one model load serves the whole batch and the VRAM is returned
  when it ends. Downloads stay concurrent (`TRANSCRIBE_BATCH_CONCURRENCY`); only
  inference is serialized.
- The startup log line also reports the GPU settings when the backend is `gpu`.
- Docs: the tool descriptions in `mcp/tools.go`, `.env.example` and the README
  transcription section.

## Timeouts

The single tool uses `TRANSCRIBE_TIMEOUT_SECONDS` (300 s); the batch uses
300 s + 10 s per item, capped at 15 min. Queue wait and model load count against
these.

- On the GPU (14×), a typical batch of 50 notes of 30 s (25 min of audio) takes
  about 2 min.
- The 200-item maximum with one-minute notes (200 min of audio) takes about
  14 min, right at the 15 min cap.
- On the CPU fallback (1.5×), anything over about 22 min of audio hits the cap.

Items that miss the deadline fail individually (partial results), and the ones
already done are cached, so re-running the batch finishes the rest. The cap is
left as is; raising it is a one-line change in `mcp/handlers.go` if it bites in
practice.

## Testing

- **Unit** (`go test ./whatsapp/...`, no Python, no GPU):
  - config parsing and defaults, and backend routing for `gpu`;
  - protocol encoding and decoding;
  - with the fake worker: one spawn serves N calls under a `Hold`; the worker
    exits when the last lease is released (idle 0); an idle timer keeps it alive,
    then closes it; a new `Hold` during the idle window cancels the close;
  - cancelling `ctx` mid-request kills the worker and the next call respawns it;
  - a worker crash gives an item error and a later call respawns;
  - an `error` response leaves the worker alive.
- **Live** (`transcribe_gpu_live_test.go`, skipped unless `WAMCP_LIVE_GPU=1` and
  `WHISPER_GPU_PYTHON` are set): transcribe two real voice notes under one
  `Hold`, then assert
  - non-empty pt text;
  - exactly one worker PID;
  - the PID is gone after release;
  - total GPU `memory.used` is back within 300 MiB of the pre-test baseline.
  The live test also runs with `WHISPER_GPU_DEVICE=cpu`.
- **End to end**, after the owner approves swapping the running exe and editing
  `.env`: `transcribe_audios_batch` on a real chat through the MCP, with
  `nvidia-smi` sampled before, during and after.

## Out of scope

- Changing what `auto` means.
- Keeping the model warm across batches by default (the idle knob covers that).
- Diarization and timestamps in the output.
- A dedicated venv. The ComfyUI venv is reused through `WHISPER_GPU_PYTHON`, which
  couples this backend to ComfyUI's torch/transformers versions; the live test is
  how to notice a break after a ComfyUI update.
