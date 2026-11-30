// whatsapp/transcribe_backend.go
package whatsapp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"whatsapp-mcp/config"
)

// TranscribeConfig selects and configures the transcription backend.
//
// Backend selection (TRANSCRIBE_BACKEND):
//   - "auto" (default): use OpenRouter when a key is present, else local whisper.cpp.
//   - "openrouter": force OpenRouter (errors if no key).
//   - "local": force local whisper.cpp (ignores any OpenRouter key).
//   - "gpu": on-demand transformers Whisper worker (transcribe_gpu.go), served
//     by Client. Never falls back to OpenRouter or whisper.cpp: audio stays on
//     the host, and the worker itself falls back from cuda to cpu.
//
// OpenRouter is preferred because it offloads the CPU-bound whisper.cpp work to a
// remote STT endpoint that parallelizes naturally — fixing the burst bottleneck
// where many concurrent transcribe calls thrash a single CPU and time out.
type TranscribeConfig struct {
	Backend          string           // auto | openrouter | local | gpu
	OpenRouterKey    string           // OPENROUTER_API_KEY (secret; never logged/committed)
	Model            string           // OPENROUTER_STT_MODEL (default openai/whisper-large-v3)
	Language         string           // ISO-639-1, default "pt"
	BatchConcurrency int              // max concurrent OpenRouter calls in a batch
	Whisper          WhisperConfig    // local fallback config
	GPU              GPUWhisperConfig // TRANSCRIBE_BACKEND=gpu worker config
}

// LoadTranscribeConfig reads transcription settings from the environment.
// The OpenRouter key is read from OPENROUTER_API_KEY only — we deliberately do
// NOT read ~/.openrouter-api-key from disk here so the server's secret surface
// is the (gitignored) .env, not an implicit home-dir file.
func LoadTranscribeConfig() TranscribeConfig {
	return TranscribeConfig{
		Backend:          strings.ToLower(config.GetEnv("TRANSCRIBE_BACKEND", "auto")),
		OpenRouterKey:    strings.TrimSpace(os.Getenv("OPENROUTER_API_KEY")),
		Model:            config.GetEnv("OPENROUTER_STT_MODEL", "openai/whisper-large-v3"),
		Language:         config.GetEnv("WHISPER_LANGUAGE", "pt"),
		BatchConcurrency: clampInt(config.GetEnvInt("TRANSCRIBE_BATCH_CONCURRENCY", 8), 1, 32),
		Whisper:          LoadWhisperConfig(),
		GPU:              LoadGPUWhisperConfig(),
	}
}

// UseOpenRouter reports whether the OpenRouter backend should be attempted.
func (c TranscribeConfig) UseOpenRouter() bool {
	switch c.Backend {
	case "local", "gpu":
		return false
	case "openrouter":
		return true
	default: // auto
		return c.OpenRouterKey != ""
	}
}

// LocalAllowed reports whether the local whisper.cpp fallback may be used.
// In "openrouter" mode we never fall back to local (explicit user intent).
func (c TranscribeConfig) LocalAllowed() bool {
	return c.Backend != "openrouter" && c.Backend != "gpu"
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// TranscribeWithBackend transcribes audioPath using the configured backend,
// returning the transcript and a label of the backend actually used.
// In "auto"/"openrouter" mode it tries OpenRouter first; in "auto" it falls back
// to local whisper.cpp on any OpenRouter failure. In "local" mode it goes
// straight to whisper.cpp.
func TranscribeWithBackend(ctx context.Context, cfg TranscribeConfig, audioPath string) (text string, backend string, err error) {
	if cfg.Backend == "gpu" {
		return "", "gpu", errors.New("TRANSCRIBE_BACKEND=gpu is served by the Client's worker (Client.TranscribeMessage), not TranscribeWithBackend")
	}
	if cfg.UseOpenRouter() {
		text, err = transcribeOpenRouter(ctx, cfg, audioPath)
		if err == nil {
			return text, "openrouter", nil
		}
		if !cfg.LocalAllowed() {
			return "", "openrouter", err
		}
		orErr := err
		text, err = Transcribe(ctx, cfg.Whisper, audioPath)
		if err != nil {
			return "", "local", fmt.Errorf("openrouter failed (%v); local fallback also failed: %w", orErr, err)
		}
		return text, "local(fallback)", nil
	}
	text, err = Transcribe(ctx, cfg.Whisper, audioPath)
	return text, "local", err
}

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
