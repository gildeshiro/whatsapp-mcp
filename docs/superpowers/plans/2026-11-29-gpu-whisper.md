# Local GPU Whisper Backend Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Add `TRANSCRIBE_BACKEND=gpu`, which transcribes voice notes with
`openai/whisper-large-v3-turbo` (transformers) in an on-demand Python worker.
The model loads only while there is work, and the worker exits, returning all
VRAM, when a batch or a single call ends.

**Architecture:** An embedded `stt_worker.py` speaks JSON Lines over
stdin/stdout. `sttProc` (Go) owns one worker process: start, ready handshake,
request/response, close and kill. `gpuWhisper` (Go) owns its lifetime: a
reference-counted lease (`Hold`), a one-slot inference semaphore, lazy spawn and
an optional idle grace. `Client` routes the `gpu` backend to it, and
`TranscribeBatch` holds one lease for the whole batch.

**Tech Stack:** Go 1.26 (stdlib `os/exec`, `embed`), whatsmeow `waLog`; Python
3.12 with torch 2.14 + transformers 5.24 (the owner's `D:/ComfyUI/venv`); ffmpeg.

**Spec:** `docs/superpowers/specs/2026-11-29-gpu-whisper-design.md`

**Baseline (2026-11-29, `3a09e84`):** `go test ./...` → 129 passed in 8
packages, exit 0.

**One deviation from the spec:** a non-JSON line on the worker's stdout is
logged and skipped rather than killing the worker. The worker already sends
every library write to stderr at fd level, so such a line is harmless, and
skipping it is more robust than restarting a 1.6 GB model load.

---

## File Structure

| File | Status | Responsibility |
|---|---|---|
| `whatsapp/stt_worker.py` | Create | Python worker: device choice, model load, JSON Lines loop, OOM → cpu. Embedded in the exe. |
| `whatsapp/transcribe_gpu_config.go` | Create | `GPUWhisperConfig`, `LoadGPUWhisperConfig`, `sttChildEnv` (drops secrets). |
| `whatsapp/transcribe_gpu_proc.go` | Create | `sttProc`: one worker process, the protocol, stderr tail, close/kill. |
| `whatsapp/transcribe_gpu.go` | Create | `gpuWhisper`: lease, slot, lazy spawn, idle close, `Transcribe`, default spawn and script extraction. |
| `whatsapp/transcribe_gpu_test.go` | Create | Fake worker (helper process) plus manager, config and routing tests. |
| `whatsapp/transcribe_gpu_live_test.go` | Create | Opt-in live test: real model, GPU and CPU, VRAM returned, PID gone. |
| `whatsapp/transcribe_backend.go` | Modify | `GPU` field, `gpu` routing in `UseOpenRouter`/`LocalAllowed`/`TranscribeWithBackend`, `Client.transcribeFile`. |
| `whatsapp/client.go` | Modify | `gpu` field, construction and log line, `Disconnect` shutdown, `TranscribeMessage` uses `transcribeFile`. |
| `whatsapp/transcribe_batch.go` | Modify | Hold one lease for the whole batch. |
| `mcp/tools.go` | Modify | Tool descriptions mention the gpu backend. |
| `.env.example`, `README.md` | Modify | Document `TRANSCRIBE_BACKEND=gpu` and `WHISPER_GPU_*`. |

---

### Task 1: Config and routing

**Files:**
- Create: `whatsapp/transcribe_gpu_config.go`
- Modify: `whatsapp/transcribe_backend.go`
- Test: `whatsapp/transcribe_gpu_test.go`

- [ ] **Step 1: Write the failing tests** (start `whatsapp/transcribe_gpu_test.go`)

```go
// whatsapp/transcribe_gpu_test.go
package whatsapp

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestLoadGPUWhisperConfigDefaults(t *testing.T) {
	for _, k := range []string{"WHISPER_GPU_PYTHON", "WHISPER_GPU_MODEL", "WHISPER_GPU_DEVICE",
		"WHISPER_GPU_MIN_FREE_MB", "WHISPER_GPU_IDLE_SECONDS", "WHISPER_GPU_CPU_THREADS", "WHISPER_LANGUAGE"} {
		t.Setenv(k, "")
	}
	got := LoadGPUWhisperConfig()
	want := GPUWhisperConfig{Model: "openai/whisper-large-v3-turbo", Device: "auto", MinFreeMB: 3000, Language: "pt"}
	if got != want {
		t.Fatalf("defaults = %+v, want %+v", got, want)
	}
}

func TestLoadGPUWhisperConfigOverrides(t *testing.T) {
	t.Setenv("WHISPER_GPU_PYTHON", ` D:\venv\Scripts\python.exe `)
	t.Setenv("WHISPER_GPU_MODEL", "openai/whisper-large-v3")
	t.Setenv("WHISPER_GPU_DEVICE", "CUDA")
	t.Setenv("WHISPER_GPU_MIN_FREE_MB", "-5")
	t.Setenv("WHISPER_GPU_IDLE_SECONDS", "30")
	t.Setenv("WHISPER_GPU_CPU_THREADS", "12")
	t.Setenv("WHISPER_LANGUAGE", "en")
	got := LoadGPUWhisperConfig()
	want := GPUWhisperConfig{Python: `D:\venv\Scripts\python.exe`, Model: "openai/whisper-large-v3",
		Device: "cuda", MinFreeMB: 0, IdleSeconds: 30, CPUThreads: 12, Language: "en"}
	if got != want {
		t.Fatalf("overrides = %+v, want %+v", got, want)
	}
	t.Setenv("WHISPER_GPU_DEVICE", "tpu")
	if d := LoadGPUWhisperConfig().Device; d != "auto" {
		t.Fatalf("invalid device should fall back to auto, got %q", d)
	}
}

func TestSTTChildEnvDropsSecretsAndAddsSettings(t *testing.T) {
	base := []string{"PATH=C:\\bin", "OPENROUTER_API_KEY=sk-x", "MCP_API_KEY=k", "GH_TOKEN=t",
		"DB_PASSWORD=p", "APP_SECRET=s", "USERPROFILE=C:\\Users\\x"}
	cfg := GPUWhisperConfig{Model: "m", Device: "cpu", MinFreeMB: 3000, CPUThreads: 12}
	env := strings.Join(sttChildEnv(base, cfg, `C:\ff\ffmpeg.exe`), "\n")
	for _, want := range []string{"PATH=C:\\bin", "USERPROFILE=C:\\Users\\x", "HF_HUB_OFFLINE=1",
		"WAMCP_STT_MODEL=m", "WAMCP_STT_DEVICE=cpu", "WAMCP_STT_MIN_FREE_MB=3000",
		"WAMCP_STT_CPU_THREADS=12", `WAMCP_FFMPEG=C:\ff\ffmpeg.exe`} {
		if !strings.Contains(env, want) {
			t.Errorf("child env missing %q", want)
		}
	}
	for _, secret := range []string{"sk-x", "MCP_API_KEY", "GH_TOKEN", "DB_PASSWORD", "APP_SECRET"} {
		if strings.Contains(env, secret) {
			t.Errorf("child env leaks %q", secret)
		}
	}
}

func TestGPUBackendRouting(t *testing.T) {
	cfg := TranscribeConfig{Backend: "gpu", OpenRouterKey: "sk-x"}
	if cfg.UseOpenRouter() {
		t.Error("gpu backend must never use OpenRouter (audio stays on the host)")
	}
	if cfg.LocalAllowed() {
		t.Error("gpu backend must not fall back to whisper.cpp")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, backend, err := TranscribeWithBackend(ctx, cfg, "x.ogg")
	if err == nil || backend != "gpu" {
		t.Fatalf("TranscribeWithBackend(gpu) = backend %q err %v; want an error from the gpu label", backend, err)
	}
}
```

- [ ] **Step 2: Run them to see them fail**

Run: `go test ./whatsapp/ -run "GPUWhisperConfig|STTChildEnv|GPUBackendRouting"`
Expected: build failure, `undefined: LoadGPUWhisperConfig` (and `GPUWhisperConfig`, `sttChildEnv`).

- [ ] **Step 3: Create `whatsapp/transcribe_gpu_config.go`**

```go
// whatsapp/transcribe_gpu_config.go
package whatsapp

import (
	"errors"
	"strconv"
	"strings"

	"whatsapp-mcp/config"
)

// ErrGPUWhisperNotConfigured is returned when TRANSCRIBE_BACKEND=gpu but
// WHISPER_GPU_PYTHON is unset.
var ErrGPUWhisperNotConfigured = errors.New(
	"gpu whisper is not configured: set WHISPER_GPU_PYTHON to a Python interpreter " +
		"that has torch and transformers installed (see README)",
)

// GPUWhisperConfig configures the on-demand transformers Whisper worker used by
// TRANSCRIBE_BACKEND=gpu. The worker loads the model when there is work and
// exits when the last lease is released, which returns all of its VRAM.
type GPUWhisperConfig struct {
	Python      string // WHISPER_GPU_PYTHON: interpreter with torch + transformers (required)
	Model       string // WHISPER_GPU_MODEL: HF model id or local directory
	Device      string // WHISPER_GPU_DEVICE: auto | cuda | cpu
	MinFreeMB   int    // WHISPER_GPU_MIN_FREE_MB: free VRAM needed for auto to pick cuda
	IdleSeconds int    // WHISPER_GPU_IDLE_SECONDS: keep the worker after the last use (0 = exit at once)
	CPUThreads  int    // WHISPER_GPU_CPU_THREADS: torch threads on cpu (0 = torch default)
	Language    string // WHISPER_LANGUAGE, shared with whisper.cpp
}

// LoadGPUWhisperConfig reads the WHISPER_GPU_* variables. An unknown device
// falls back to auto; numbers are clamped to sane ranges.
func LoadGPUWhisperConfig() GPUWhisperConfig {
	device := strings.ToLower(strings.TrimSpace(config.GetEnv("WHISPER_GPU_DEVICE", "auto")))
	switch device {
	case "auto", "cuda", "cpu":
	default:
		device = "auto"
	}
	return GPUWhisperConfig{
		Python:      strings.TrimSpace(config.GetEnv("WHISPER_GPU_PYTHON", "")),
		Model:       strings.TrimSpace(config.GetEnv("WHISPER_GPU_MODEL", "openai/whisper-large-v3-turbo")),
		Device:      device,
		MinFreeMB:   clampInt(config.GetEnvInt("WHISPER_GPU_MIN_FREE_MB", 3000), 0, 1<<20),
		IdleSeconds: clampInt(config.GetEnvInt("WHISPER_GPU_IDLE_SECONDS", 0), 0, 3600),
		CPUThreads:  clampInt(config.GetEnvInt("WHISPER_GPU_CPU_THREADS", 0), 0, 256),
		Language:    config.GetEnv("WHISPER_LANGUAGE", "pt"),
	}
}

// sttChildEnv builds the worker's environment: the server's own environment
// minus anything that looks like a secret (the worker needs none), plus the
// worker settings. HF_HUB_OFFLINE stops a missing model from silently starting
// a multi-GB download.
func sttChildEnv(base []string, cfg GPUWhisperConfig, ffmpeg string) []string {
	env := make([]string, 0, len(base)+6)
	for _, kv := range base {
		if !isSecretEnv(kv) {
			env = append(env, kv)
		}
	}
	return append(env,
		"HF_HUB_OFFLINE=1",
		"WAMCP_STT_MODEL="+cfg.Model,
		"WAMCP_STT_DEVICE="+cfg.Device,
		"WAMCP_STT_MIN_FREE_MB="+strconv.Itoa(cfg.MinFreeMB),
		"WAMCP_STT_CPU_THREADS="+strconv.Itoa(cfg.CPUThreads),
		"WAMCP_FFMPEG="+ffmpeg,
	)
}

func isSecretEnv(kv string) bool {
	name := strings.ToUpper(kv)
	if i := strings.IndexByte(name, '='); i >= 0 {
		name = name[:i]
	}
	for _, suffix := range []string{"_API_KEY", "_TOKEN", "_SECRET", "_PASSWORD"} {
		if strings.HasSuffix(name, suffix) {
			return true
		}
	}
	return false
}
```

- [ ] **Step 4: Edit `whatsapp/transcribe_backend.go`**

1. Add `"errors"` to the imports.
2. In the `TranscribeConfig` doc comment, after the `"local"` bullet, add:

```go
//   - "gpu": on-demand transformers Whisper worker (transcribe_gpu.go), served
//     by Client. Never falls back to OpenRouter or whisper.cpp: audio stays on
//     the host, and the worker itself falls back from cuda to cpu.
```

3. Add a field after `Whisper`:

```go
	GPU              GPUWhisperConfig // TRANSCRIBE_BACKEND=gpu worker config
```

4. In `LoadTranscribeConfig`, after `Whisper: LoadWhisperConfig(),`:

```go
		GPU:              LoadGPUWhisperConfig(),
```

5. In `UseOpenRouter`, change `case "local":` to `case "local", "gpu":`.
6. Replace the body of `LocalAllowed` with:

```go
	return c.Backend != "openrouter" && c.Backend != "gpu"
```

7. At the top of `TranscribeWithBackend`:

```go
	if cfg.Backend == "gpu" {
		return "", "gpu", errors.New("TRANSCRIBE_BACKEND=gpu is served by the Client's worker (Client.TranscribeMessage), not TranscribeWithBackend")
	}
```

- [ ] **Step 5: Run the tests and see them pass**

Run: `go test ./whatsapp/ -run "GPUWhisperConfig|STTChildEnv|GPUBackendRouting" -v`
Expected: 4 PASS.

- [ ] **Step 6: Commit**

```bash
git add whatsapp/transcribe_gpu_config.go whatsapp/transcribe_backend.go whatsapp/transcribe_gpu_test.go
git commit -m "feat(transcribe): GPUWhisperConfig and gpu backend routing"
```

---

### Task 2: The Python worker

**Files:**
- Create: `whatsapp/stt_worker.py`

It is tested by the live test in Task 5; the Go unit tests use a fake worker.

- [ ] **Step 1: Create `whatsapp/stt_worker.py`**

```python
"""Speech-to-text worker for whatsapp-mcp (TRANSCRIBE_BACKEND=gpu).

The Go server (whatsapp/transcribe_gpu.go) starts this script when there is
audio to transcribe and closes its stdin when the work is done. The script loads
a transformers Whisper pipeline once, answers one JSON line per request, and
exits on stdin EOF. Exiting is what returns all GPU memory, including the CUDA
context, which `del model` + `torch.cuda.empty_cache()` would not.

Protocol (JSON Lines; stdout carries nothing else):
  startup  -> {"ready": true, "device": "cuda", "free_mb": 15172, "load_s": 1.7}
              {"ready": false, "error": "..."}            (then exit 1)
  request  <- {"id": 1, "path": "C:\\...\\x.ogg", "language": "pt"}
  response -> {"id": 1, "text": "...", "device": "cuda", "infer_s": 3.3}
              {"id": 1, "error": "..."}

Settings come from the environment, set by the Go side: WAMCP_STT_MODEL,
WAMCP_STT_DEVICE (auto|cuda|cpu), WAMCP_STT_MIN_FREE_MB, WAMCP_STT_CPU_THREADS,
WAMCP_FFMPEG.
"""
import gc
import json
import os
import subprocess
import sys
import time

# Keep a private copy of fd 1 for the protocol, then point fd 1 (C-level
# writes) and sys.stdout (Python prints) at stderr, so library output cannot
# corrupt the protocol stream.
_proto = os.fdopen(os.dup(1), "w", encoding="utf-8", newline="\n")
os.dup2(2, 1)
sys.stdout = sys.stderr

# Let torch.cuda.is_available() ask NVML instead of initialising CUDA, so that
# choosing the CPU never allocates a CUDA context.
os.environ.setdefault("PYTORCH_NVML_BASED_CUDA_CHECK", "1")


def _int_env(name, default):
    try:
        return int(os.environ.get(name) or default)
    except ValueError:
        return default


MODEL = os.environ.get("WAMCP_STT_MODEL") or "openai/whisper-large-v3-turbo"
DEVICE = (os.environ.get("WAMCP_STT_DEVICE") or "auto").lower()
MIN_FREE_MB = _int_env("WAMCP_STT_MIN_FREE_MB", 3000)
CPU_THREADS = _int_env("WAMCP_STT_CPU_THREADS", 0)
FFMPEG = os.environ.get("WAMCP_FFMPEG") or "ffmpeg"


def emit(obj):
    _proto.write(json.dumps(obj, ensure_ascii=False) + "\n")
    _proto.flush()


def free_vram_mb():
    """Free memory on GPU 0 in MiB, read through nvidia-smi so that the check
    itself never creates a CUDA context. None when nvidia-smi is unavailable."""
    try:
        out = subprocess.run(
            ["nvidia-smi", "--query-gpu=memory.free", "--format=csv,noheader,nounits", "-i", "0"],
            capture_output=True, text=True, timeout=10, stdin=subprocess.DEVNULL)
        if out.returncode == 0:
            return int(out.stdout.strip().splitlines()[0])
    except (OSError, ValueError, IndexError, subprocess.TimeoutExpired):
        pass
    return None


def pick_device(torch):
    if DEVICE == "cpu":
        return "cpu", None
    free_mb = free_vram_mb()
    if free_mb is not None and free_mb >= MIN_FREE_MB and torch.cuda.is_available():
        return "cuda", free_mb
    if free_mb is None and torch.cuda.is_available():
        # No nvidia-smi: ask torch (this creates the CUDA context).
        free_mb = torch.cuda.mem_get_info()[0] >> 20
        if free_mb >= MIN_FREE_MB:
            return "cuda", free_mb
    if DEVICE == "cuda":
        raise RuntimeError(
            f"WHISPER_GPU_DEVICE=cuda but CUDA is unavailable or short of memory "
            f"(free={free_mb} MiB, need {MIN_FREE_MB})")
    return "cpu", free_mb


def load(torch, device):
    from transformers import pipeline
    if device == "cpu" and CPU_THREADS > 0:
        torch.set_num_threads(CPU_THREADS)
    return pipeline(
        "automatic-speech-recognition", model=MODEL,
        dtype=torch.float16 if device == "cuda" else torch.float32,
        device=device)


def decode(np, path):
    # -nostdin and stdin=DEVNULL: ffmpeg must never read our protocol pipe.
    res = subprocess.run(
        [FFMPEG, "-nostdin", "-v", "error", "-i", path,
         "-f", "f32le", "-ac", "1", "-ar", "16000", "-"],
        capture_output=True, stdin=subprocess.DEVNULL)
    if res.returncode != 0:
        raise RuntimeError("ffmpeg: " + res.stderr.decode("utf-8", "replace").strip()[-500:])
    audio = np.frombuffer(res.stdout, dtype=np.float32)
    if audio.size == 0:
        raise RuntimeError("ffmpeg produced no audio")
    return audio


def run(asr, audio, language):
    # return_timestamps=True enables long-form decoding (audio over 30 s).
    out = asr({"raw": audio, "sampling_rate": 16000}, return_timestamps=True,
              generate_kwargs={"language": language, "task": "transcribe"})
    return out["text"].strip()


def main():
    t0 = time.time()
    try:
        import numpy as np
        import torch
        device, free_mb = pick_device(torch)
        asr = load(torch, device)
    except Exception as e:  # every startup failure goes out on the protocol
        emit({"ready": False, "error": f"{type(e).__name__}: {e}"})
        return 1
    emit({"ready": True, "device": device, "free_mb": free_mb,
          "load_s": round(time.time() - t0, 2)})

    while True:
        line = sys.stdin.readline()
        if not line:
            return 0  # EOF: the server is done with us
        line = line.strip()
        if not line:
            continue
        try:
            req = json.loads(line)
            rid = int(req.get("id", 0))
            path = req["path"]
            language = req.get("language") or "pt"
        except (ValueError, KeyError, TypeError, AttributeError) as e:
            emit({"id": 0, "error": f"bad request: {e}"})
            continue
        try:
            audio = decode(np, path)
            t1 = time.time()
            try:
                text = run(asr, audio, language)
            except torch.cuda.OutOfMemoryError:
                if device != "cuda":
                    raise
                print("stt worker: CUDA out of memory; switching to cpu",
                      file=sys.stderr, flush=True)
                del asr
                gc.collect()
                torch.cuda.empty_cache()
                device = "cpu"
                asr = load(torch, "cpu")
                t1 = time.time()
                text = run(asr, audio, language)
            emit({"id": rid, "text": text, "device": device,
                  "infer_s": round(time.time() - t1, 2)})
        except Exception as e:
            emit({"id": rid, "error": f"{type(e).__name__}: {e}"})


if __name__ == "__main__":
    sys.exit(main())
```

- [ ] **Step 2: Syntax check**

Run: `D:/ComfyUI/venv/Scripts/python.exe -I -m py_compile whatsapp/stt_worker.py && echo OK`
Expected: `OK`, then delete the `whatsapp/__pycache__` it creates.

- [ ] **Step 3: Commit**

```bash
git add whatsapp/stt_worker.py
git commit -m "feat(transcribe): transformers whisper worker (JSON Lines, exits on EOF)"
```

---

### Task 3: `sttProc` and the `gpuWhisper` manager

**Files:**
- Create: `whatsapp/transcribe_gpu_proc.go`
- Create: `whatsapp/transcribe_gpu.go`
- Test: `whatsapp/transcribe_gpu_test.go` (append)

- [ ] **Step 1: Write the failing tests.** Append to `whatsapp/transcribe_gpu_test.go`
and merge its imports into `bufio, context, encoding/json, errors, fmt, os,
os/exec, path/filepath, strings, sync, testing, time`.

```go
// TestHelperSTTWorker is not a real test. The gpuWhisper tests re-run the test
// binary with WAMCP_STT_HELPER=1 so that this function acts as a fake
// stt_worker.py speaking the same protocol; WAMCP_STT_HELPER_MODE picks a
// behaviour.
func TestHelperSTTWorker(t *testing.T) {
	if os.Getenv("WAMCP_STT_HELPER") != "1" {
		return
	}
	mode := os.Getenv("WAMCP_STT_HELPER_MODE")
	out := json.NewEncoder(os.Stdout)
	switch mode {
	case "noise":
		fmt.Println("Loading checkpoint shards: 100%")
	case "fail-ready":
		_ = out.Encode(map[string]any{"ready": false, "error": "CUDA error: no kernel image"})
		os.Exit(1)
	case "exit-before-ready":
		fmt.Fprintln(os.Stderr, "ModuleNotFoundError: No module named 'transformers'")
		os.Exit(1)
	}
	_ = out.Encode(map[string]any{"ready": true, "device": "cuda", "free_mb": 15000, "load_s": 0.1})
	sc := bufio.NewScanner(os.Stdin)
	for n := 1; sc.Scan(); n++ {
		var req sttRequest
		if json.Unmarshal(sc.Bytes(), &req) != nil {
			continue
		}
		switch {
		case mode == "hang":
			time.Sleep(time.Hour)
		case mode == "crash-on-request":
			os.Exit(3)
		case mode == "error-once" && n == 1:
			_ = out.Encode(map[string]any{"id": req.ID, "error": "RuntimeError: ffmpeg: invalid data"})
		default:
			_ = out.Encode(map[string]any{"id": req.ID, "device": "cuda",
				"text": " T:" + filepath.Base(req.Path) + "/" + req.Language + " "})
		}
	}
	os.Exit(0)
}

// spawnLog records every worker that started (got past the ready line), via
// gpuWhisper.onStart. exited uses the proc's done channel, so it is race-free.
type spawnLog struct {
	mu    sync.Mutex
	procs []*sttProc
}

func (s *spawnLog) add(p *sttProc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.procs = append(s.procs, p)
}

func (s *spawnLog) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.procs)
}

// exited reports whether worker i has been reaped (cmd.Wait returned).
func (s *spawnLog) exited(i int) bool {
	s.mu.Lock()
	p := s.procs[i]
	s.mu.Unlock()
	return p.exited()
}

// helperSpawn returns a spawn func whose Nth spawn runs modes[N] (the last mode
// repeats) as a fake worker.
func helperSpawn(modes ...string) sttSpawnFunc {
	var mu sync.Mutex
	n := 0
	return func(GPUWhisperConfig) (*exec.Cmd, error) {
		mu.Lock()
		i := n
		n++
		mu.Unlock()
		if i >= len(modes) {
			i = len(modes) - 1
		}
		cmd := exec.Command(os.Args[0], "-test.run=^TestHelperSTTWorker$")
		cmd.Env = append(os.Environ(), "WAMCP_STT_HELPER=1", "WAMCP_STT_HELPER_MODE="+modes[i])
		return cmd, nil
	}
}

func newTestGPU(t *testing.T, idle time.Duration, modes ...string) (*gpuWhisper, *spawnLog) {
	t.Helper()
	log := &spawnLog{}
	g := newGPUWhisperWith(GPUWhisperConfig{Language: "pt"}, nil, helperSpawn(modes...))
	g.idle = idle
	g.onStart = log.add
	t.Cleanup(g.Shutdown)
	return g, log
}

func ctxFor(t *testing.T, d time.Duration) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

func waitFor(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for: %s", d, what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

var audioA = filepath.Join("media", "a.ogg")

func TestGPUWhisperSingleCallReleasesWorker(t *testing.T) {
	g, log := newTestGPU(t, 0, "ok")
	text, device, err := g.Transcribe(ctxFor(t, 30*time.Second), audioA)
	if err != nil {
		t.Fatal(err)
	}
	if text != "T:a.ogg/pt" || device != "cuda" {
		t.Fatalf("got text %q device %q", text, device)
	}
	if log.count() != 1 || !log.exited(0) {
		t.Fatalf("want 1 worker, reaped when the call returned; count=%d", log.count())
	}
	if g.current() != nil {
		t.Fatal("manager still references a worker")
	}
}

func TestGPUWhisperHoldServesConcurrentCallsWithOneWorker(t *testing.T) {
	g, log := newTestGPU(t, 0, "ok")
	release := g.Hold()
	var wg sync.WaitGroup
	errs := make([]error, 6)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			name := fmt.Sprintf("n%d.ogg", i)
			text, _, err := g.Transcribe(ctxFor(t, 30*time.Second), filepath.Join("media", name))
			if err == nil && text != "T:"+name+"/pt" {
				err = fmt.Errorf("item %d got %q", i, text)
			}
			errs[i] = err
		}(i)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if log.count() != 1 {
		t.Fatalf("want 1 worker for the whole hold, got %d", log.count())
	}
	if log.exited(0) {
		t.Fatal("worker exited while the hold was still active")
	}
	release()
	if !log.exited(0) || g.current() != nil {
		t.Fatal("worker not reaped after the last release")
	}
	release() // idempotent
}

func TestGPUWhisperIdleGraceKeepsWorkerThenCloses(t *testing.T) {
	g, log := newTestGPU(t, 300*time.Millisecond, "ok")
	for i := 0; i < 2; i++ {
		if _, _, err := g.Transcribe(ctxFor(t, 30*time.Second), audioA); err != nil {
			t.Fatal(err)
		}
	}
	if log.count() != 1 || log.exited(0) {
		t.Fatalf("idle grace should keep and reuse the worker; count=%d", log.count())
	}
	waitFor(t, 5*time.Second, "worker to close after the idle grace", func() bool { return log.exited(0) })
	if g.current() != nil {
		t.Fatal("manager still references a closed worker")
	}
}

func TestGPUWhisperHoldCancelsPendingIdleClose(t *testing.T) {
	g, log := newTestGPU(t, 300*time.Millisecond, "ok")
	if _, _, err := g.Transcribe(ctxFor(t, 30*time.Second), audioA); err != nil {
		t.Fatal(err)
	}
	release := g.Hold()
	time.Sleep(700 * time.Millisecond)
	if log.exited(0) {
		t.Fatal("idle close fired although a hold was taken")
	}
	release()
	waitFor(t, 5*time.Second, "worker to close after the hold ended", func() bool { return log.exited(0) })
}

func TestGPUWhisperCtxCancelKillsHungWorkerAndRespawns(t *testing.T) {
	g, log := newTestGPU(t, 0, "hang", "ok")
	_, _, err := g.Transcribe(ctxFor(t, 2*time.Second), audioA)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want DeadlineExceeded, got %v", err)
	}
	if !log.exited(0) {
		t.Fatal("hung worker was not killed")
	}
	if _, _, err := g.Transcribe(ctxFor(t, 30*time.Second), audioA); err != nil {
		t.Fatalf("respawned worker failed: %v", err)
	}
	if log.count() != 2 {
		t.Fatalf("want 2 workers, got %d", log.count())
	}
}

func TestGPUWhisperCrashMidRequestRespawns(t *testing.T) {
	g, log := newTestGPU(t, 0, "crash-on-request", "ok")
	_, _, err := g.Transcribe(ctxFor(t, 30*time.Second), audioA)
	if err == nil || !strings.Contains(err.Error(), "exited mid-request") {
		t.Fatalf("want an exited mid-request error, got %v", err)
	}
	if _, _, err := g.Transcribe(ctxFor(t, 30*time.Second), audioA); err != nil {
		t.Fatalf("respawned worker failed: %v", err)
	}
	if log.count() != 2 {
		t.Fatalf("want 2 workers, got %d", log.count())
	}
}

func TestGPUWhisperErrorReplyKeepsWorker(t *testing.T) {
	g, log := newTestGPU(t, 0, "error-once")
	release := g.Hold()
	defer release()
	_, _, err := g.Transcribe(ctxFor(t, 30*time.Second), audioA)
	if err == nil || !strings.Contains(err.Error(), "ffmpeg: invalid data") {
		t.Fatalf("want the worker's error, got %v", err)
	}
	if _, _, err := g.Transcribe(ctxFor(t, 30*time.Second), audioA); err != nil {
		t.Fatalf("second call on the same worker failed: %v", err)
	}
	if log.count() != 1 {
		t.Fatalf("an error reply must not restart the worker; got %d workers", log.count())
	}
}

func TestGPUWhisperReadyFailureReportsWorkerError(t *testing.T) {
	g, _ := newTestGPU(t, 0, "fail-ready")
	_, _, err := g.Transcribe(ctxFor(t, 30*time.Second), audioA)
	if err == nil || !strings.Contains(err.Error(), "no kernel image") {
		t.Fatalf("want the startup error, got %v", err)
	}
	if g.current() != nil {
		t.Fatal("failed worker still referenced")
	}
}

func TestGPUWhisperExitBeforeReadyIncludesStderr(t *testing.T) {
	g, _ := newTestGPU(t, 0, "exit-before-ready")
	_, _, err := g.Transcribe(ctxFor(t, 30*time.Second), audioA)
	if err == nil || !strings.Contains(err.Error(), "No module named 'transformers'") {
		t.Fatalf("want stderr tail in the error, got %v", err)
	}
}

func TestGPUWhisperIgnoresNonProtocolStdout(t *testing.T) {
	g, _ := newTestGPU(t, 0, "noise")
	if _, _, err := g.Transcribe(ctxFor(t, 30*time.Second), audioA); err != nil {
		t.Fatal(err)
	}
}

func TestGPUWhisperSlotWaitRespectsCtx(t *testing.T) {
	g, _ := newTestGPU(t, 0, "hang")
	release := g.Hold()
	defer release()
	busyCtx, stopBusy := context.WithTimeout(context.Background(), 10*time.Second)
	busyDone := make(chan struct{})
	go func() { // occupies the slot on a worker that never answers
		defer close(busyDone)
		_, _, _ = g.Transcribe(busyCtx, audioA)
	}()
	defer func() { stopBusy(); <-busyDone }()
	time.Sleep(500 * time.Millisecond)
	start := time.Now()
	_, _, err := g.Transcribe(ctxFor(t, 200*time.Millisecond), audioA)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want DeadlineExceeded while queued, got %v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("queued call ignored its ctx (took %s)", time.Since(start))
	}
}

func TestEmbeddedSTTWorkerScript(t *testing.T) {
	if !strings.Contains(string(sttWorkerScript), "def main():") {
		t.Fatal("stt_worker.py is not embedded")
	}
	p1, err := writeSTTScript()
	if err != nil {
		t.Fatal(err)
	}
	p2, err := writeSTTScript()
	if err != nil || p1 != p2 {
		t.Fatalf("writeSTTScript not stable: %q %q %v", p1, p2, err)
	}
	b, err := os.ReadFile(p1)
	if err != nil || string(b) != string(sttWorkerScript) {
		t.Fatalf("extracted script differs from the embedded one (err %v)", err)
	}
}

func TestDefaultSTTSpawnValidatesPython(t *testing.T) {
	if _, err := defaultSTTSpawn(GPUWhisperConfig{}); !errors.Is(err, ErrGPUWhisperNotConfigured) {
		t.Fatalf("want ErrGPUWhisperNotConfigured, got %v", err)
	}
	_, err := defaultSTTSpawn(GPUWhisperConfig{Python: filepath.Join(t.TempDir(), "nope.exe")})
	if err == nil || !strings.Contains(err.Error(), "WHISPER_GPU_PYTHON") {
		t.Fatalf("want a WHISPER_GPU_PYTHON error, got %v", err)
	}
}
```

- [ ] **Step 2: Run them to see them fail**

Run: `go test ./whatsapp/ -run "GPUWhisper|STTWorkerScript|DefaultSTTSpawn"`
Expected: build failure, `undefined: sttRequest`, `sttSpawnFunc`, `newGPUWhisperWith` and others.

- [ ] **Step 3: Create `whatsapp/transcribe_gpu_proc.go`**

```go
// whatsapp/transcribe_gpu_proc.go
package whatsapp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"time"

	waLog "go.mau.fi/whatsmeow/util/log"
)

// sttMessage is any line the worker writes on stdout: the startup line (Ready
// set) or the response to request ID.
type sttMessage struct {
	Ready  *bool   `json:"ready,omitempty"`
	ID     int64   `json:"id,omitempty"`
	Text   string  `json:"text,omitempty"`
	Device string  `json:"device,omitempty"`
	FreeMB *int    `json:"free_mb,omitempty"`
	LoadS  float64 `json:"load_s,omitempty"`
	InferS float64 `json:"infer_s,omitempty"`
	Error  string  `json:"error,omitempty"`
}

// sttRequest asks the worker to transcribe one file.
type sttRequest struct {
	ID       int64  `json:"id"`
	Path     string `json:"path"`
	Language string `json:"language"`
}

// sttCloseGrace is how long close waits for the worker to exit on stdin EOF
// before killing it.
const sttCloseGrace = 10 * time.Second

// sttProc is one running worker process. It is not safe for concurrent
// requests; gpuWhisper serialises them.
type sttProc struct {
	cmd      *exec.Cmd
	stdin    io.WriteCloser
	msgs     <-chan sttMessage // closed when the worker's stdout ends
	quit     chan struct{}     // closed on close/kill so the reader never blocks
	stopOnce sync.Once
	done     chan struct{} // closed once cmd.Wait has returned
	waitErr  error         // valid after done is closed
	stderr   *tailWriter
	ready    sttMessage
	nextID   int64
}

// startSTTProc starts cmd and waits for its ready line, bounded by ctx and
// startupTimeout. On any failure the process is killed and reaped.
func startSTTProc(ctx context.Context, cmd *exec.Cmd, log waLog.Logger, startupTimeout time.Duration) (*sttProc, error) {
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("stt worker stdin: %w", err)
	}
	pr, pw := io.Pipe()
	tail := newTailWriter(log, 20)
	cmd.Stdout = pw
	cmd.Stderr = tail
	// If a grandchild keeps the pipes open after the worker exits, Wait gives
	// up on them after this delay instead of hanging.
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Start(); err != nil {
		_ = pw.Close()
		return nil, fmt.Errorf("start stt worker %s: %w", cmd.Path, err)
	}

	msgs := make(chan sttMessage, 4)
	p := &sttProc{cmd: cmd, stdin: stdin, msgs: msgs, quit: make(chan struct{}),
		done: make(chan struct{}), stderr: tail}

	go func() {
		defer close(msgs)
		sc := bufio.NewScanner(pr)
		sc.Buffer(make([]byte, 64*1024), 8*1024*1024)
		for sc.Scan() {
			line := bytes.TrimSpace(sc.Bytes())
			if len(line) == 0 {
				continue
			}
			var m sttMessage
			if err := json.Unmarshal(line, &m); err != nil {
				log.Warnf("stt worker: ignoring non-protocol stdout line: %.200s", line)
				continue
			}
			select {
			case msgs <- m:
			case <-p.quit:
			}
		}
		_, _ = io.Copy(io.Discard, pr) // keep draining so Wait can finish
	}()
	go func() {
		p.waitErr = cmd.Wait()
		_ = pw.Close()
		close(p.done)
	}()

	timer := time.NewTimer(startupTimeout)
	defer timer.Stop()
	select {
	case m, ok := <-msgs:
		if !ok {
			p.wait()
			return nil, fmt.Errorf("stt worker exited before ready (%v): %s", p.waitErr, tail.String())
		}
		if m.Ready == nil || !*m.Ready {
			p.kill()
			msg := m.Error
			if msg == "" {
				msg = "unexpected first line from worker"
			}
			return nil, fmt.Errorf("stt worker failed to start: %s", msg)
		}
		p.ready = m
		return p, nil
	case <-ctx.Done():
		p.kill()
		return nil, fmt.Errorf("stt worker startup: %w", ctx.Err())
	case <-timer.C:
		p.kill()
		return nil, fmt.Errorf("stt worker not ready after %s: %s", startupTimeout, tail.String())
	}
}

// request sends one file and waits for its response. A ctx error is returned
// as is (callers kill the worker: it may still be busy with the file).
func (p *sttProc) request(ctx context.Context, path, language string) (sttMessage, error) {
	p.nextID++
	id := p.nextID
	b, err := json.Marshal(sttRequest{ID: id, Path: path, Language: language})
	if err != nil {
		return sttMessage{}, err
	}
	if _, err := p.stdin.Write(append(b, '\n')); err != nil {
		return sttMessage{}, fmt.Errorf("stt worker stdin: %w (stderr: %s)", err, p.stderr.String())
	}
	for {
		select {
		case m, ok := <-p.msgs:
			if !ok {
				p.wait()
				return sttMessage{}, fmt.Errorf("stt worker exited mid-request (%v): %s", p.waitErr, p.stderr.String())
			}
			if m.ID != id {
				continue // not ours (should not happen with one request in flight)
			}
			return m, nil
		case <-ctx.Done():
			return sttMessage{}, ctx.Err()
		}
	}
}

func (p *sttProc) stopReader() { p.stopOnce.Do(func() { close(p.quit) }) }

// close asks the worker to exit (stdin EOF) and kills it if it has not exited
// within sttCloseGrace. It returns once the process has been reaped.
func (p *sttProc) close() {
	p.stopReader()
	_ = p.stdin.Close()
	select {
	case <-p.done:
	case <-time.After(sttCloseGrace):
		p.kill()
	}
}

// kill terminates the worker and waits until it is reaped. On Windows the
// venv python.exe is a launcher stub; killing it also kills the real
// interpreter (the launcher holds it in a kill-on-close job).
func (p *sttProc) kill() {
	p.stopReader()
	if p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
	}
	p.wait()
}

func (p *sttProc) wait() { <-p.done }

func (p *sttProc) exited() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

func (p *sttProc) pid() int {
	if p.cmd.Process == nil {
		return 0
	}
	return p.cmd.Process.Pid
}

// tailWriter receives the worker's stderr: it logs each line at debug level and
// keeps the last n lines for error messages.
type tailWriter struct {
	mu    sync.Mutex
	log   waLog.Logger
	n     int
	buf   []byte
	lines []string
}

func newTailWriter(log waLog.Logger, n int) *tailWriter { return &tailWriter{log: log, n: n} }

func (w *tailWriter) Write(b []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, b...)
	for {
		i := bytes.IndexAny(w.buf, "\r\n")
		if i < 0 {
			break
		}
		line := strings.TrimSpace(string(w.buf[:i]))
		w.buf = w.buf[i+1:]
		if line == "" {
			continue
		}
		w.log.Debugf("stt worker: %s", line)
		w.lines = append(w.lines, line)
		if len(w.lines) > w.n {
			w.lines = w.lines[len(w.lines)-w.n:]
		}
	}
	if len(w.buf) > 64*1024 {
		w.buf = w.buf[len(w.buf)-64*1024:]
	}
	return len(b), nil
}

// String returns the last lines joined, capped at 1500 bytes.
func (w *tailWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	parts := append([]string(nil), w.lines...)
	if rest := strings.TrimSpace(string(w.buf)); rest != "" {
		parts = append(parts, rest)
	}
	s := strings.Join(parts, " | ")
	if s == "" {
		return "(no stderr)"
	}
	if len(s) > 1500 {
		s = "…" + s[len(s)-1500:]
	}
	return s
}
```

- [ ] **Step 4: Create `whatsapp/transcribe_gpu.go`**

```go
// whatsapp/transcribe_gpu.go
package whatsapp

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	waLog "go.mau.fi/whatsmeow/util/log"
)

//go:embed stt_worker.py
var sttWorkerScript []byte

// sttStartupTimeout bounds model load (measured at about 2 s from a warm disk
// cache; a cold disk or CPU load can be much slower).
const sttStartupTimeout = 120 * time.Second

// sttSpawnFunc builds the (unstarted) worker command. Tests swap it for a fake.
type sttSpawnFunc func(cfg GPUWhisperConfig) (*exec.Cmd, error)

// gpuWhisper runs the transformers Whisper worker on demand. Callers take a
// lease with Hold (Transcribe takes its own); the worker starts on the first
// request and is closed when the last lease is released, immediately or after
// the idle grace. Closing the process is what returns all of its VRAM.
// Inference is serialised: one request at a time on the single worker.
type gpuWhisper struct {
	cfg   GPUWhisperConfig
	spawn sttSpawnFunc
	log   waLog.Logger
	idle  time.Duration
	slot  chan struct{} // one inference at a time

	onStart func(*sttProc) // test hook: called for every worker that became ready

	mu        sync.Mutex
	refs      int
	proc      *sttProc
	idleTimer *time.Timer
	gen       uint64 // bumped on every Hold/release so stale idle timers do nothing
}

func newGPUWhisper(cfg GPUWhisperConfig, log waLog.Logger) *gpuWhisper {
	return newGPUWhisperWith(cfg, log, defaultSTTSpawn)
}

func newGPUWhisperWith(cfg GPUWhisperConfig, log waLog.Logger, spawn sttSpawnFunc) *gpuWhisper {
	if log == nil {
		log = waLog.Noop
	}
	return &gpuWhisper{
		cfg:   cfg,
		spawn: spawn,
		log:   log,
		idle:  time.Duration(cfg.IdleSeconds) * time.Second,
		slot:  make(chan struct{}, 1),
	}
}

// Hold keeps the worker (once started) alive until release is called. Release
// is idempotent. Holding does not start the worker; the first Transcribe does.
func (g *gpuWhisper) Hold() (release func()) {
	g.mu.Lock()
	g.refs++
	g.gen++
	if g.idleTimer != nil {
		g.idleTimer.Stop()
		g.idleTimer = nil
	}
	g.mu.Unlock()
	var once sync.Once
	return func() { once.Do(g.release) }
}

func (g *gpuWhisper) release() {
	g.mu.Lock()
	g.refs--
	if g.refs > 0 {
		g.mu.Unlock()
		return
	}
	g.gen++
	if g.idle <= 0 {
		p := g.proc
		g.proc = nil
		g.mu.Unlock()
		g.stop(p)
		return
	}
	gen := g.gen
	g.idleTimer = time.AfterFunc(g.idle, func() {
		g.mu.Lock()
		if g.gen != gen || g.refs > 0 {
			g.mu.Unlock()
			return
		}
		p := g.proc
		g.proc = nil
		g.idleTimer = nil
		g.mu.Unlock()
		g.stop(p)
	})
	g.mu.Unlock()
}

// stop closes p (stdin EOF, then kill after the grace) and waits for it.
func (g *gpuWhisper) stop(p *sttProc) {
	if p == nil {
		return
	}
	p.close()
	g.log.Infof("STT worker stopped (pid %d); its GPU memory is released", p.pid())
}

// Transcribe transcribes one audio file, returning the text and the device
// that ran it ("cuda" or "cpu").
func (g *gpuWhisper) Transcribe(ctx context.Context, audioPath string) (text, device string, err error) {
	release := g.Hold()
	defer release()

	select {
	case g.slot <- struct{}{}:
	case <-ctx.Done():
		return "", "", ctx.Err()
	}
	defer func() { <-g.slot }()

	p, err := g.ensureProc(ctx)
	if err != nil {
		return "", "", err
	}
	resp, err := p.request(ctx, audioPath, g.cfg.Language)
	if err != nil {
		// The worker may still be busy with this file, or it died: start clean.
		g.drop(p)
		return "", "", err
	}
	if resp.Error != "" {
		return "", resp.Device, fmt.Errorf("gpu whisper: %s", resp.Error)
	}
	return strings.TrimSpace(resp.Text), resp.Device, nil
}

// ensureProc returns the live worker, starting one if needed. Callers hold the
// slot, so only one goroutine can be starting a worker.
func (g *gpuWhisper) ensureProc(ctx context.Context) (*sttProc, error) {
	g.mu.Lock()
	p := g.proc
	g.mu.Unlock()
	if p != nil && !p.exited() {
		return p, nil
	}
	if p != nil {
		g.drop(p)
	}

	cmd, err := g.spawn(g.cfg)
	if err != nil {
		return nil, err
	}
	p, err = startSTTProc(ctx, cmd, g.log, sttStartupTimeout)
	if err != nil {
		return nil, err
	}
	free := "?"
	if p.ready.FreeMB != nil {
		free = fmt.Sprint(*p.ready.FreeMB)
	}
	g.log.Infof("STT worker started (pid %d): device=%s free_vram_mb=%s load=%.1fs model=%s",
		p.pid(), p.ready.Device, free, p.ready.LoadS, g.cfg.Model)
	if g.onStart != nil {
		g.onStart(p)
	}

	g.mu.Lock()
	g.proc = p
	g.mu.Unlock()
	return p, nil
}

// drop forgets p and kills it.
func (g *gpuWhisper) drop(p *sttProc) {
	g.mu.Lock()
	if g.proc == p {
		g.proc = nil
	}
	g.mu.Unlock()
	p.kill()
}

// Shutdown closes the worker regardless of leases (server shutdown).
func (g *gpuWhisper) Shutdown() {
	g.mu.Lock()
	g.gen++
	if g.idleTimer != nil {
		g.idleTimer.Stop()
		g.idleTimer = nil
	}
	p := g.proc
	g.proc = nil
	g.mu.Unlock()
	g.stop(p)
}

// current returns the worker the manager holds, if any (tests and diagnostics).
func (g *gpuWhisper) current() *sttProc {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.proc
}

// defaultSTTSpawn builds `<python> -I -X utf8 <stt_worker.py>`. -I isolates the
// interpreter from PYTHON* variables and the script's directory; -X utf8 keeps
// pt-BR text intact over the pipes (-I ignores PYTHONUTF8).
func defaultSTTSpawn(cfg GPUWhisperConfig) (*exec.Cmd, error) {
	if cfg.Python == "" {
		return nil, ErrGPUWhisperNotConfigured
	}
	if _, err := os.Stat(cfg.Python); err != nil {
		return nil, fmt.Errorf("WHISPER_GPU_PYTHON %q: %w", cfg.Python, err)
	}
	ffmpeg, _, ok := detectFFmpeg()
	if !ok {
		return nil, ErrFFmpegNotAvailable
	}
	script, err := writeSTTScript()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(cfg.Python, "-I", "-X", "utf8", script)
	cmd.Env = sttChildEnv(os.Environ(), cfg, ffmpeg)
	return cmd, nil
}

// writeSTTScript extracts the embedded worker to a content-addressed file in
// the temp dir, rewriting it if it is missing or differs.
func writeSTTScript() (string, error) {
	sum := sha256.Sum256(sttWorkerScript)
	path := filepath.Join(os.TempDir(), fmt.Sprintf("wamcp-stt-worker-%x.py", sum[:6]))
	if b, err := os.ReadFile(path); err == nil && bytes.Equal(b, sttWorkerScript) {
		return path, nil
	}
	tmp := fmt.Sprintf("%s.%d.tmp", path, os.Getpid())
	if err := os.WriteFile(tmp, sttWorkerScript, 0o600); err != nil {
		return "", fmt.Errorf("write stt worker script: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("install stt worker script: %w", err)
	}
	return path, nil
}
```

- [ ] **Step 5: Run the tests and see them pass**

Run: `go test ./whatsapp/ -run "GPUWhisper|STTWorkerScript|DefaultSTTSpawn|STTChildEnv|GPUBackendRouting" -v -race`
Expected: all PASS, no race reports. If `-race` needs cgo and is unavailable, run without it and note that.

- [ ] **Step 6: Commit**

```bash
git add whatsapp/transcribe_gpu_proc.go whatsapp/transcribe_gpu.go whatsapp/transcribe_gpu_test.go
git commit -m "feat(transcribe): on-demand GPU whisper worker manager with leases"
```

---

### Task 4: Wire it into `Client`

**Files:**
- Modify: `whatsapp/transcribe_backend.go`, `whatsapp/client.go`, `whatsapp/transcribe_batch.go`

- [ ] **Step 1: Add `Client.transcribeFile`** at the end of `whatsapp/transcribe_backend.go`:

```go
// transcribeFile routes one on-disk audio file to the configured backend and
// returns a label of what ran it ("gpu(cuda)", "gpu(cpu)", "openrouter", ...).
func (c *Client) transcribeFile(ctx context.Context, path string) (text, backend string, err error) {
	if c.gpu != nil {
		text, device, err := c.gpu.Transcribe(ctx, path)
		backend = "gpu"
		if device != "" {
			backend = "gpu(" + device + ")"
		}
		return text, backend, err
	}
	return TranscribeWithBackend(ctx, c.transcribeConfig, path)
}
```

- [ ] **Step 2: Edit `whatsapp/client.go`**

1. Add to the `Client` struct after `transcribeConfig`:

```go
	gpu              *gpuWhisper      // on-demand whisper worker when TRANSCRIBE_BACKEND=gpu
```

2. In `NewClient`, after the `Transcription backend:` log line:

```go
	if client.transcribeConfig.Backend == "gpu" {
		g := client.transcribeConfig.GPU
		client.gpu = newGPUWhisper(g, logger)
		logger.Infof("GPU whisper: python=%q model=%s device=%s min_free_mb=%d idle=%ds (model loads on demand, freed after each call/batch)",
			g.Python, g.Model, g.Device, g.MinFreeMB, g.IdleSeconds)
	}
```

3. In `Disconnect`, before `c.wa.Disconnect()`:

```go
	if c.gpu != nil {
		c.gpu.Shutdown()
	}
```

4. In `TranscribeMessage`, replace
`transcript, backend, err := TranscribeWithBackend(ctx, c.transcribeConfig, abs)` with
`transcript, backend, err := c.transcribeFile(ctx, abs)`, and in its doc comment
replace "using the configured whisper.cpp pipeline" with "using the configured
backend (TRANSCRIBE_BACKEND)".

- [ ] **Step 3: Edit `whatsapp/transcribe_batch.go`.** At the top of `TranscribeBatch`:

```go
	if c.gpu != nil {
		// One worker, and one model load, serves the whole batch; it exits and
		// returns its VRAM when the batch ends.
		release := c.gpu.Hold()
		defer release()
	}
```

- [ ] **Step 4: Build and run the whole suite**

Run: `go build ./... && go vet ./whatsapp/ && go test ./...`
Expected: build OK, vet clean, tests = baseline 129 + the new ones, 0 failing.

- [ ] **Step 5: Commit**

```bash
git add whatsapp/transcribe_backend.go whatsapp/client.go whatsapp/transcribe_batch.go
git commit -m "feat(transcribe): route TRANSCRIBE_BACKEND=gpu through the worker; one lease per batch"
```

---

### Task 5: Live test (real model, VRAM returned)

**Files:**
- Create: `whatsapp/transcribe_gpu_live_test.go`

- [ ] **Step 1: Create the test**

```go
// whatsapp/transcribe_gpu_live_test.go
package whatsapp

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	waLog "go.mau.fi/whatsmeow/util/log"
)

// TestLiveGPUWhisperReleasesVRAM runs the real worker (stt_worker.py, the real
// model) on real voice notes, then checks that the worker process is gone and
// GPU memory is back near the baseline. Opt-in: WAMCP_LIVE_GPU=1 and
// WHISPER_GPU_PYTHON. Transcript text is never logged (chat content).
func TestLiveGPUWhisperReleasesVRAM(t *testing.T) {
	if os.Getenv("WAMCP_LIVE_GPU") != "1" {
		t.Skip("set WAMCP_LIVE_GPU=1 and WHISPER_GPU_PYTHON to run")
	}
	base := LoadGPUWhisperConfig()
	if base.Python == "" {
		t.Skip("WHISPER_GPU_PYTHON not set")
	}
	files := liveAudioFiles(t, 2)

	for _, device := range []string{"cuda", "cpu"} {
		t.Run(device, func(t *testing.T) {
			cfg := base
			cfg.Device = device
			var procs []*sttProc
			g := newGPUWhisper(cfg, waLog.Stdout("STT", "INFO", false))
			g.onStart = func(p *sttProc) { procs = append(procs, p) } // called under the slot: no race
			t.Cleanup(g.Shutdown)

			before := gpuUsedMiB(t)
			peak := before
			release := g.Hold()
			n := len(files)
			if device == "cpu" {
				n = 1
			}
			for _, f := range files[:n] {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
				start := time.Now()
				text, got, err := g.Transcribe(ctx, f)
				cancel()
				if err != nil {
					t.Fatalf("%s: %v", filepath.Base(f), err)
				}
				if strings.TrimSpace(text) == "" || got != device {
					t.Fatalf("%s: empty text or wrong device %q", filepath.Base(f), got)
				}
				if u := gpuUsedMiB(t); u > peak {
					peak = u
				}
				t.Logf("%s: %d chars on %s in %s", filepath.Base(f), len(text), got, time.Since(start).Round(time.Millisecond))
			}
			if len(procs) != 1 {
				t.Fatalf("want 1 worker for the hold, got %d", len(procs))
			}
			pid := procs[0].pid()
			release()
			if !procs[0].exited() {
				t.Fatal("worker not reaped after release")
			}
			time.Sleep(time.Second)
			after := gpuUsedMiB(t)
			t.Logf("GPU memory.used MiB: before=%d peak=%d after=%d (worker pid %d)", before, peak, after, pid)
			if device == "cuda" && peak < before+500 {
				t.Errorf("peak %d MiB not above baseline %d: did the model load on the GPU?", peak, before)
			}
			if after > before+300 {
				t.Errorf("VRAM not returned: before=%d after=%d MiB", before, after)
			}
			if processAlive(pid) {
				t.Errorf("worker pid %d still running", pid)
			}
		})
	}
}

func liveAudioFiles(t *testing.T, n int) []string {
	t.Helper()
	matches, _ := filepath.Glob(filepath.Join("..", "data", "media", "audio", "*.ogg"))
	sort.Strings(matches)
	var out []string
	for _, m := range matches {
		if fi, err := os.Stat(m); err == nil && fi.Size() > 20*1024 {
			abs, _ := filepath.Abs(m)
			out = append(out, abs)
			if len(out) == n {
				return out
			}
		}
	}
	t.Skipf("need %d non-trivial .ogg files under ../data/media/audio, found %d", n, len(out))
	return nil
}

func gpuUsedMiB(t *testing.T) int {
	t.Helper()
	out, err := exec.Command("nvidia-smi", "--query-gpu=memory.used", "--format=csv,noheader,nounits", "-i", "0").Output()
	if err != nil {
		t.Fatalf("nvidia-smi: %v", err)
	}
	v, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		t.Fatalf("nvidia-smi output %q: %v", out, err)
	}
	return v
}

func processAlive(pid int) bool {
	out, err := exec.Command("tasklist", "/FI", "PID eq "+strconv.Itoa(pid), "/NH").Output()
	return err == nil && strings.Contains(string(out), " "+strconv.Itoa(pid)+" ")
}
```

- [ ] **Step 2: Run it**

Run (Git Bash):
`WAMCP_LIVE_GPU=1 WHISPER_GPU_PYTHON=D:/ComfyUI/venv/Scripts/python.exe go test ./whatsapp/ -run TestLiveGPUWhisperReleasesVRAM -v -count=1`
Expected: `cuda` and `cpu` PASS. The log shows before ≈ after, a peak at least
500 MiB above the baseline, and the worker PID gone.

- [ ] **Step 3: Confirm the skip path**

Run: `go test ./whatsapp/ -run TestLiveGPUWhisperReleasesVRAM -v -count=1`
Expected: SKIP.

- [ ] **Step 4: Commit**

```bash
git add whatsapp/transcribe_gpu_live_test.go
git commit -m "test(transcribe): live GPU whisper test asserts VRAM is returned"
```

---

### Task 6: Docs

**Files:**
- Modify: `mcp/tools.go`, `.env.example`, `README.md`

- [ ] **Step 1: `mcp/tools.go`**

Set the `transcribe_audio_message` description to:

```go
"Transcribe a WhatsApp audio message (voice note or audio file) to text. The backend is set by TRANSCRIBE_BACKEND: 'gpu' runs Whisper large-v3-turbo locally on this machine's GPU, loading the model only for the call and freeing GPU memory afterwards (falls back to CPU when the GPU is busy; audio never leaves the host); 'openrouter' uses OpenRouter STT; 'local' uses whisper.cpp. If the audio isn't on disk yet, the server fetches it from the CDN (or the phone) on demand. Default language is Brazilian Portuguese (WHISPER_LANGUAGE)."
```

In the `transcribe_audios_batch` description, add after "Capped at 200 per call.":

```go
" With the 'gpu' backend the model loads once for the whole batch and GPU memory is freed when the batch ends, so prefer one batch call over many single calls."
```

Then update the `// 13b.` comment to: `// 13b. transcribe MANY audio messages in one call (batch): bounded concurrent downloads; with the gpu backend one model load serves the batch.`

- [ ] **Step 2: `.env.example`**

Change the backend comment line to
`# Backend: auto (OpenRouter if key present, else local) | openrouter (force) | local (whisper.cpp) | gpu (local transformers worker, see below)`.
After `TRANSCRIBE_BATCH_CONCURRENCY=8`, add:

```dotenv

# Local GPU Whisper (TRANSCRIBE_BACKEND=gpu)
# Runs openai/whisper-large-v3-turbo through Hugging Face transformers in a Python
# worker that starts only when there is audio and exits when the call or batch ends,
# so nothing stays resident on the GPU. Falls back to CPU when free VRAM is below
# WHISPER_GPU_MIN_FREE_MB (e.g. ComfyUI is busy). Audio never leaves the host.
# Python interpreter with torch (CUDA) + transformers installed (required)
WHISPER_GPU_PYTHON=
# HF model id (must already be in the HF cache: the worker runs with HF_HUB_OFFLINE=1)
WHISPER_GPU_MODEL=openai/whisper-large-v3-turbo
# auto (cuda if enough free VRAM, else cpu) | cuda | cpu
WHISPER_GPU_DEVICE=auto
# Free VRAM (MiB) required for auto to pick cuda (turbo fp16 peaks at ~1.8 GB)
WHISPER_GPU_MIN_FREE_MB=3000
# Seconds to keep the worker after the last call (0 = free GPU memory immediately)
WHISPER_GPU_IDLE_SECONDS=0
# torch CPU threads when running on cpu (0 = torch default)
WHISPER_GPU_CPU_THREADS=0
```

- [ ] **Step 3: `README.md`**

Replace the line-69 tool row with:
`| \`transcribe_audio_message\` | Transcribe a voice note to text | Local GPU Whisper, OpenRouter or whisper.cpp; default language Brazilian Portuguese |`

After the whisper.cpp paragraph that ends "Other tools are unaffected.", add:

```markdown
`TRANSCRIBE_BACKEND` picks the engine: `gpu` (below), `openrouter`, `local` (whisper.cpp), or `auto` (OpenRouter when a key is set, else whisper.cpp).

##### Local GPU Whisper (`TRANSCRIBE_BACKEND=gpu`)

Runs `openai/whisper-large-v3-turbo` with Hugging Face `transformers` in a Python worker that the server starts only when there is audio to transcribe. A batch loads the model once; when the call or batch ends the worker exits, which returns all of its GPU memory, including the CUDA context. When free VRAM is below `WHISPER_GPU_MIN_FREE_MB`, or the GPU runs out of memory mid-batch, it continues on the CPU. Audio never leaves the host, and this mode never falls back to OpenRouter.

Measured on an RTX 5060 Ti with a 46 s voice note: GPU about 14× real time (1.8 GB VRAM peak); Ryzen 9 9900X CPU about 1.5× real time.

| Variable | Default | Description |
|---|---|---|
| `WHISPER_GPU_PYTHON` | _(unset)_ | Python interpreter with torch (CUDA build) and transformers. Required. |
| `WHISPER_GPU_MODEL` | `openai/whisper-large-v3-turbo` | Hugging Face model id. It must already be in the HF cache (the worker runs offline). |
| `WHISPER_GPU_DEVICE` | `auto` | `auto` (cuda when enough VRAM is free, else cpu), `cuda`, or `cpu`. |
| `WHISPER_GPU_MIN_FREE_MB` | `3000` | Free VRAM needed for `auto` to choose the GPU. |
| `WHISPER_GPU_IDLE_SECONDS` | `0` | Keep the worker this long after the last call; `0` frees GPU memory at once. |
| `WHISPER_GPU_CPU_THREADS` | `0` | torch threads on CPU (`0` = torch default). |

Live check: `WAMCP_LIVE_GPU=1 WHISPER_GPU_PYTHON=... go test ./whatsapp/ -run TestLiveGPUWhisperReleasesVRAM -v`.
```

- [ ] **Step 4: Build, test, commit**

Run: `go build ./... && go test ./...`
Expected: as Task 4.

```bash
git add mcp/tools.go .env.example README.md
git commit -m "docs(transcribe): document TRANSCRIBE_BACKEND=gpu and WHISPER_GPU_*"
```

---

### Task 7: Switch the running server (owner approval required)

Not done without an explicit yes.

1. Back up: `cp .env .env.bak-20261129` and
   `cp whatsapp-mcp.exe whatsapp-mcp.exe.bak-20261129`.
2. In `.env`: `TRANSCRIBE_BACKEND=gpu` and
   `WHISPER_GPU_PYTHON=D:/ComfyUI/venv/Scripts/python.exe`.
3. Build `go build -o whatsapp-mcp.exe .` (stop the server first: the exe is
   locked while it runs), then restart through the autostart command.
4. End to end: `transcribe_audios_batch` on a real chat through mcpproxy, with
   `nvidia-smi` sampled before, during and after, and `data/whatsapp.log` showing
   `STT worker started` and `STT worker stopped`.

Rollback: restore both `.bak-20261129` files and restart.

---

## Deviations during execution (2026-11-29)

- `gpuWhisper.Transcribe` turns the path into an absolute one (`filepath.Abs`)
  before sending it. `MEDIA_DOWNLOAD_DIR` defaults to the relative
  `./data/media`, and the worker should not depend on sharing the server's cwd.
- README timings use the worker's own measurements rather than the earlier
  pipeline-only benchmark. Starting the worker takes about 8 s (torch and
  transformers imports plus the model load, warm disk cache; 23 s on a cold
  cache). After that a note takes about 2 s on the GPU (around 20× real time
  after the first, CUDA-warming item).
- `-race` could not run: the host has no gcc, so cgo is unavailable. Instead,
  the race-sensitive reads in the tests go through channels (`sttProc.exited`
  and the `onStart` hook), and the manager tests passed 5 consecutive runs
  (`-count=5`, 75/75).
