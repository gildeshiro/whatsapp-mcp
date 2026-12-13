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
	g.log.Infof("STT worker stopped (pid %d, %s); model unloaded, its memory is released", p.pid(), p.ready.Device)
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

	// The worker resolves relative paths against its own cwd; do not rely on it.
	if abs, absErr := filepath.Abs(audioPath); absErr == nil {
		audioPath = abs
	}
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
	g.log.Infof("STT transcribed %s: device=%s infer_s=%.2f", filepath.Base(audioPath), resp.Device, resp.InferS)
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
	if p.ready.Device == "cpu" && (g.cfg.Device == "" || strings.EqualFold(g.cfg.Device, "auto")) {
		g.log.Warnf("STT worker running on CPU although device=auto: free_vram_mb=%s < min_free_mb=%d (or CUDA unavailable); transcription will be slow",
			free, g.cfg.MinFreeMB)
	}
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
