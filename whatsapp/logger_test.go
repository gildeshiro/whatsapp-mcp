package whatsapp

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	waLog "go.mau.fi/whatsmeow/util/log"
)

func readLog(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func newTestFileLogger(t *testing.T, level string, maxSize int64, backups int) (waLog.Logger, *rotatingFile, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "whatsapp.log")
	f, err := openRotatingFile(path, maxSize, backups)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return newFileLogger(waLog.Noop, f, level), f, path
}

func TestFileLoggerRespectsLevel(t *testing.T) {
	want := map[string]string{
		"DEBUG": "[DEBUG] d\n[INFO] i\n[WARN] w\n[ERROR] e\n",
		"INFO":  "[INFO] i\n[WARN] w\n[ERROR] e\n",
		"WARN":  "[WARN] w\n[ERROR] e\n",
		"ERROR": "[ERROR] e\n",
	}
	for level, content := range want {
		t.Run(level, func(t *testing.T) {
			log, _, path := newTestFileLogger(t, level, 1<<20, 1)
			sub := log.Sub("Client") // whatsmeow logs through sub-loggers
			sub.Debugf("d")
			sub.Infof("i")
			log.Warnf("w")
			log.Errorf("e")
			if got := readLog(t, path); got != content {
				t.Errorf("log = %q, want %q", got, content)
			}
		})
	}
}

func TestFileLoggerRotates(t *testing.T) {
	log, _, path := newTestFileLogger(t, "INFO", 30, 2)
	for _, m := range []string{"first message", "second message", "third message", "fourth message"} {
		log.Infof("%s", m) // ~22 bytes each: one per file
	}
	for file, want := range map[string]string{path: "fourth", path + ".1": "third", path + ".2": "second"} {
		if got := readLog(t, file); !strings.Contains(got, want) {
			t.Errorf("%s = %q, want the %s message", filepath.Base(file), got, want)
		}
	}
	if _, err := os.Stat(path + ".3"); !os.IsNotExist(err) {
		t.Errorf("a third backup exists (err=%v), want at most 2", err)
	}
}

func TestRotatingFileRotatesAnOversizedFileOnOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "whatsapp.log")
	if err := os.WriteFile(path, []byte(strings.Repeat("x", 100)), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := openRotatingFile(path, 50, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.Write([]byte("new\n")); err != nil {
		t.Fatal(err)
	}
	if got := readLog(t, path); got != "new\n" {
		t.Errorf("log = %q, want only the new line", got)
	}
	if got := readLog(t, path+".1"); len(got) != 100 {
		t.Errorf("backup has %d bytes, want the 100 old ones", len(got))
	}
}

func TestFileLoggerConcurrentWritesLoseNothing(t *testing.T) {
	log, _, path := newTestFileLogger(t, "INFO", 500, 100)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			sub := log.Sub("x")
			for range 50 {
				sub.Infof("line")
			}
		})
	}
	wg.Wait()
	files, _ := filepath.Glob(path + "*")
	lines := 0
	for _, f := range files {
		lines += strings.Count(readLog(t, f), "[INFO] line\n")
	}
	if lines != 400 {
		t.Errorf("lines = %d, want 400", lines)
	}
}
