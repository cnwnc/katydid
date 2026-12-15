package discord

import (
	"fmt"
	"io"
	"sync"
	"time"
)

type logEntry struct {
	msg   string
	count int
	seen  time.Time
}

// logger writes diagnostics to one writer and coalesces repeated keyed
// messages within a time window.
type logger struct {
	mu      sync.Mutex
	w       io.Writer
	now     func() time.Time
	window  time.Duration
	entries map[string]*logEntry
}

func newLogger(w io.Writer) *logger {
	return &logger{
		w:       w,
		now:     time.Now,
		window:  time.Minute,
		entries: map[string]*logEntry{},
	}
}

func (l *logger) Printf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.writeLocked(fmt.Sprintf(format, args...))
}

func (l *logger) writeLocked(msg string) {
	fmt.Fprintf(l.w, "%s katy-discordd: %s\n", l.now().Format(time.RFC3339), msg)
}

// Note logs a keyed message unless the same key and message were seen
// within the window. When the message changes or the window expires, a
// previous repeat count is emitted first.
func (l *logger) Note(key, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	e, ok := l.entries[key]
	if ok && e.msg == msg && now.Sub(e.seen) < l.window {
		e.count++
		return
	}
	if ok && e.count > 1 {
		l.writeLocked(fmt.Sprintf("%s (repeated %d times)", e.msg, e.count))
	}
	l.writeLocked(msg)
	l.entries[key] = &logEntry{msg: msg, count: 1, seen: now}
}

// Resolve emits the recovery line and clears a keyed entry. It emits
// nothing when the key is absent.
func (l *logger) Resolve(key, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.entries[key]; !ok {
		return
	}
	delete(l.entries, key)
	l.writeLocked(msg)
}
