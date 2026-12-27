package whatsapp

import (
	"fmt"
	"os"
	"strconv"
	"sync"

	waLog "go.mau.fi/whatsmeow/util/log"
)

// whatsapp.log is rotated at logMaxSize, keeping logBackups older files
// (whatsapp.log.1 is the newest).
const (
	logMaxSize = 10 << 20
	logBackups = 5
)

var logLevels = map[string]int{"DEBUG": 0, "INFO": 1, "WARN": 2, "ERROR": 3}

// fileLogger wraps a logger to write to both stdout and a file. The base
// logger filters by level on its own; minLevel does the same for the file.
type fileLogger struct {
	base     waLog.Logger
	file     *rotatingFile
	minLevel int
}

func newFileLogger(base waLog.Logger, file *rotatingFile, level string) *fileLogger {
	return &fileLogger{base: base, file: file, minLevel: logLevels[level]}
}

func (l *fileLogger) writeFile(level, msg string, args []any) {
	if logLevels[level] >= l.minLevel {
		fmt.Fprintf(l.file, "["+level+"] "+msg+"\n", args...)
	}
}

// Errorf logs an error message to both stdout and file.
func (l *fileLogger) Errorf(msg string, args ...any) {
	l.base.Errorf(msg, args...)
	l.writeFile("ERROR", msg, args)
}

// Warnf logs a warning message to both stdout and file.
func (l *fileLogger) Warnf(msg string, args ...any) {
	l.base.Warnf(msg, args...)
	l.writeFile("WARN", msg, args)
}

// Infof logs an info message to both stdout and file.
func (l *fileLogger) Infof(msg string, args ...any) {
	l.base.Infof(msg, args...)
	l.writeFile("INFO", msg, args)
}

// Debugf logs a debug message to both stdout and file.
func (l *fileLogger) Debugf(msg string, args ...any) {
	l.base.Debugf(msg, args...)
	l.writeFile("DEBUG", msg, args)
}

// Sub creates a sub-logger for a specific module.
func (l *fileLogger) Sub(module string) waLog.Logger {
	return &fileLogger{base: l.base.Sub(module), file: l.file, minLevel: l.minLevel}
}

// rotatingFile is an append-only file that renames itself to path.1 (shifting
// older backups up) before a write would take it past maxSize. It is shared by
// every sub-logger, so writes are serialized.
type rotatingFile struct {
	mu      sync.Mutex
	path    string
	maxSize int64
	backups int
	file    *os.File
	size    int64
}

func openRotatingFile(path string, maxSize int64, backups int) (*rotatingFile, error) {
	f := &rotatingFile{path: path, maxSize: maxSize, backups: backups}
	return f, f.open()
}

func (f *rotatingFile) open() error {
	file, err := os.OpenFile(f.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0666)
	if err != nil {
		return err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return err
	}
	f.file, f.size = file, info.Size()
	return nil
}

// Write implements io.Writer.
func (f *rotatingFile) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.file == nil {
		return 0, os.ErrClosed
	}
	if f.size > 0 && f.size+int64(len(p)) > f.maxSize {
		if err := f.rotate(); err != nil {
			return 0, err
		}
	}
	n, err := f.file.Write(p)
	f.size += int64(n)
	return n, err
}

// rotate shifts the backups and starts a new file. The file must be closed
// first: Windows does not rename open files. If another process holds the log,
// the rename fails and logging goes on in the same file, trying again after
// another maxSize bytes.
func (f *rotatingFile) rotate() error {
	_ = f.file.Close()
	f.file = nil
	for i := f.backups; i > 1; i-- {
		_ = os.Rename(f.backup(i-1), f.backup(i))
	}
	renameErr := os.Rename(f.path, f.backup(1))
	if err := f.open(); err != nil {
		return err
	}
	if renameErr != nil {
		f.size = 0
	}
	return nil
}

func (f *rotatingFile) backup(n int) string {
	return f.path + "." + strconv.Itoa(n)
}

// Close closes the file; later writes fail with os.ErrClosed.
func (f *rotatingFile) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.file == nil {
		return nil
	}
	err := f.file.Close()
	f.file = nil
	return err
}
