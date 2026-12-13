// Package logx is the client's log: the file a person reads when a slice
// did not show up on Layerdeck. Lines are formatted as the Python
// scripts' logging writes them ("2026-12-02 08:00:00,123 INFO message"), so
// one log can hold both while people switch.
package logx

import (
	"fmt"
	"io"
	"os"
	"sync"
	"time"
)

type logger struct {
	mu     sync.Mutex
	w      io.Writer
	closer io.Closer
	// plain: no file has been set up. Like Python's last-resort handler,
	// only warnings and errors are written, to stderr, without a time.
	plain bool
}

var std = &logger{w: os.Stderr, plain: true}

// Setup appends the log to path, creating it 0600: a log line names files
// and servers, which other users of the machine have no need to read. A
// path that cannot be opened turns the log off: logging is best effort and
// must never fail a slice. The file opened before, if any, is closed.
func Setup(path string) {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	std.mu.Lock()
	defer std.mu.Unlock()
	if std.closer != nil {
		_ = std.closer.Close()
		std.closer = nil
	}
	std.plain = false
	if err != nil {
		std.w = io.Discard
		return
	}
	std.w, std.closer = f, f
}

// SetOutput sends the log to w until restore is called. For tests.
func SetOutput(w io.Writer) (restore func()) {
	std.mu.Lock()
	oldW, oldCloser, oldPlain := std.w, std.closer, std.plain
	std.w, std.closer, std.plain = w, nil, false
	std.mu.Unlock()
	return func() {
		std.mu.Lock()
		std.w, std.closer, std.plain = oldW, oldCloser, oldPlain
		std.mu.Unlock()
	}
}

// Close closes the log file and returns to the stderr default.
func Close() {
	std.mu.Lock()
	defer std.mu.Unlock()
	if std.closer != nil {
		_ = std.closer.Close()
	}
	std.w, std.closer, std.plain = os.Stderr, nil, true
}

func write(level, format string, args ...any) {
	std.mu.Lock()
	defer std.mu.Unlock()
	msg := fmt.Sprintf(format, args...)
	if std.plain {
		if level != "INFO" {
			fmt.Fprintln(std.w, msg)
		}
		return
	}
	now := time.Now()
	line := fmt.Sprintf("%s,%03d %s %s", now.Format("2006-01-02 15:04:05"), now.Nanosecond()/1e6, level, msg)
	fmt.Fprintln(std.w, line)
	keep(line)
}

// Infof logs at INFO.
func Infof(format string, args ...any) { write("INFO", format, args...) }

// Warnf logs at WARNING.
func Warnf(format string, args ...any) { write("WARNING", format, args...) }

// Errorf logs at ERROR.
func Errorf(format string, args ...any) { write("ERROR", format, args...) }
