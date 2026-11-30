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
