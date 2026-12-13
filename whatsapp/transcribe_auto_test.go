package whatsapp

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fakeOpenRouter points openRouterTranscribeURL at an httptest server that
// answers with status (200 -> a transcript) and counts the requests.
func fakeOpenRouter(t *testing.T, status int) *atomic.Int32 {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(status)
		if status == http.StatusOK {
			_, _ = w.Write([]byte(`{"text":" from openrouter "}`))
		} else {
			_, _ = w.Write([]byte(`{"error":{"message":"upstream down"}}`))
		}
	}))
	old := openRouterTranscribeURL
	openRouterTranscribeURL = srv.URL
	t.Cleanup(func() { openRouterTranscribeURL = old; srv.Close() })
	return &hits
}

func autoCfg() TranscribeConfig {
	return TranscribeConfig{Backend: "auto", OpenRouterKey: "sk-test", Model: "m", Language: "pt"}
}

func tempAudio(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "a.ogg")
	if err := os.WriteFile(p, []byte("OggS-fake"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestAutoChainOpenRouterOKNeverSpawnsGPU(t *testing.T) {
	hits := fakeOpenRouter(t, http.StatusOK)
	g, spawned := newTestGPU(t, 0, "ok")
	release := g.Hold() // what TranscribeBatch does; must not start the worker
	defer release()
	text, backend, err := transcribeAuto(ctxFor(t, 30*time.Second), autoCfg(), g, tempAudio(t))
	if err != nil || text != "from openrouter" || backend != "openrouter" {
		t.Fatalf("got (%q, %q, %v)", text, backend, err)
	}
	if hits.Load() != 1 {
		t.Errorf("openrouter hits = %d, want 1", hits.Load())
	}
	time.Sleep(100 * time.Millisecond)
	if n := spawned.count(); n != 0 {
		t.Fatalf("gpu worker spawned %d time(s); want 0", n)
	}
	if g.current() != nil {
		t.Fatal("gpu worker alive although OpenRouter succeeded")
	}
}

func TestAutoChainOpenRouterFailsFallsBackToGPU(t *testing.T) {
	fakeOpenRouter(t, http.StatusInternalServerError)
	g, spawned := newTestGPU(t, 0, "ok")
	text, backend, err := transcribeAuto(ctxFor(t, 30*time.Second), autoCfg(), g, tempAudio(t))
	if err != nil {
		t.Fatal(err)
	}
	if backend != "gpu(cuda)(fallback)" || !strings.HasPrefix(text, "T:a.ogg/") {
		t.Fatalf("got (%q, %q)", text, backend)
	}
	if spawned.count() != 1 {
		t.Errorf("spawned %d, want 1", spawned.count())
	}
}

func TestAutoChainNoKeyGoesStraightToGPU(t *testing.T) {
	hits := fakeOpenRouter(t, http.StatusOK)
	g, _ := newTestGPU(t, 0, "ok")
	cfg := autoCfg()
	cfg.OpenRouterKey = ""
	_, backend, err := transcribeAuto(ctxFor(t, 30*time.Second), cfg, g, tempAudio(t))
	if err != nil || backend != "gpu(cuda)" {
		t.Fatalf("got (%q, %v)", backend, err)
	}
	if hits.Load() != 0 {
		t.Errorf("openrouter called without a key")
	}
}

func TestAutoChainAllTiersFailNamesEveryError(t *testing.T) {
	fakeOpenRouter(t, http.StatusInternalServerError)
	g, _ := newTestGPU(t, 0, "fail-ready")
	dir := t.TempDir()
	bin, model := filepath.Join(dir, "whisper-cli"), filepath.Join(dir, "ggml.bin")
	for _, p := range []string{bin, model} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg := autoCfg()
	cfg.Whisper = WhisperConfig{Bin: bin, Model: model}
	// The audio is not decodable, so whisper.cpp fails too, after being tried.
	_, _, err := transcribeAuto(ctxFor(t, 30*time.Second), cfg, g, tempAudio(t))
	if err == nil {
		t.Fatal("expected error")
	}
	for _, want := range []string{"openrouter:", "upstream down", "gpu:", "no kernel image", "whisper.cpp:"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
}

func TestAutoChainSkipsUnconfiguredWhisperCpp(t *testing.T) {
	fakeOpenRouter(t, http.StatusInternalServerError)
	g, _ := newTestGPU(t, 0, "fail-ready")
	_, _, err := transcribeAuto(ctxFor(t, 30*time.Second), autoCfg(), g, tempAudio(t))
	if err == nil || strings.Contains(err.Error(), "whisper.cpp") {
		t.Fatalf("want error naming openrouter and gpu only, got %v", err)
	}
	if !strings.Contains(err.Error(), "openrouter:") || !strings.Contains(err.Error(), "gpu:") {
		t.Fatalf("error lacks a tier: %v", err)
	}
}

func TestGPUModeNeverCallsOpenRouter(t *testing.T) {
	hits := fakeOpenRouter(t, http.StatusOK)
	g, _ := newTestGPU(t, 0, "fail-ready")
	c := &Client{transcribeConfig: TranscribeConfig{Backend: "gpu", OpenRouterKey: "sk-test", Model: "m"}, gpu: g}
	_, backend, err := c.transcribeFile(ctxFor(t, 30*time.Second), tempAudio(t))
	if err == nil {
		t.Fatal("expected the gpu failure, not a fallback")
	}
	if hits.Load() != 0 {
		t.Fatalf("gpu mode called OpenRouter %d time(s)", hits.Load())
	}
	if backend != "gpu" {
		t.Errorf("backend = %q", backend)
	}
}

func TestClientAutoRoutesThroughChain(t *testing.T) {
	fakeOpenRouter(t, http.StatusInternalServerError)
	g, _ := newTestGPU(t, 0, "ok")
	c := &Client{transcribeConfig: autoCfg(), gpu: g}
	_, backend, err := c.transcribeFile(ctxFor(t, 30*time.Second), tempAudio(t))
	if err != nil || backend != "gpu(cuda)(fallback)" {
		t.Fatalf("got (%q, %v)", backend, err)
	}
}

func TestAutoChainDescription(t *testing.T) {
	cfg := autoCfg()
	cfg.GPU.Python = "py"
	if got := autoChainDescription(cfg); got != "openrouter -> gpu(cuda|cpu)" {
		t.Errorf("got %q", got)
	}
	if got := autoChainDescription(TranscribeConfig{}); !strings.Contains(got, "no tier") {
		t.Errorf("got %q", got)
	}
}
