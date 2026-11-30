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
