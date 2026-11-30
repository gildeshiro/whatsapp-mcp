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
