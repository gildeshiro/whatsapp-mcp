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
