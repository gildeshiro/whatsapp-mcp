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
