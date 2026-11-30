// whatsapp/transcribe_gpu_test.go
package whatsapp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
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
