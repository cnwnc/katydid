package discord

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func TestLoggerNoteSuppressesRepeats(t *testing.T) {
	var buf bytes.Buffer
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	l := newLogger(&buf)
	l.now = func() time.Time { return now }

	l.Note("poll:x", "poll want %s: %v", "x", "boom")
	l.Note("poll:x", "poll want %s: %v", "x", "boom")
	l.Note("poll:x", "poll want %s: %v", "x", "boom")

	want := now.Format(time.RFC3339) + " katy-discordd: poll want x: boom\n"
	if got := buf.String(); got != want {
		t.Fatalf("log = %q, want %q", got, want)
	}
}

func TestLoggerNoteSummaryOnChange(t *testing.T) {
	var buf bytes.Buffer
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	l := newLogger(&buf)
	l.now = func() time.Time { return now }

	l.Note("poll:x", "poll want %s: %v", "x", "boom")
	l.Note("poll:x", "poll want %s: %v", "x", "boom")
	now = now.Add(10 * time.Second)
	l.Note("poll:x", "poll want %s: %v", "x", "other")

	lines := strings.Split(strings.TrimSuffix(buf.String(), "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("got %d lines, want 3: %q", len(lines), buf.String())
	}
	if !strings.HasSuffix(lines[1], " katy-discordd: poll want x: boom (repeated 2 times)") {
		t.Fatalf("summary line = %q", lines[1])
	}
	if !strings.HasSuffix(lines[2], " katy-discordd: poll want x: other") {
		t.Fatalf("new line = %q", lines[2])
	}
}

func TestLoggerNoteSummaryAfterWindow(t *testing.T) {
	var buf bytes.Buffer
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	l := newLogger(&buf)
	l.now = func() time.Time { return now }

	l.Note("poll:x", "boom")
	now = now.Add(30 * time.Second)
	l.Note("poll:x", "boom")
	if strings.Count(buf.String(), "\n") != 1 {
		t.Fatalf("repeat was not suppressed: %q", buf.String())
	}
	now = now.Add(31 * time.Second)
	l.Note("poll:x", "boom")

	lines := strings.Split(strings.TrimSuffix(buf.String(), "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("got %d lines, want 3: %q", len(lines), buf.String())
	}
	if !strings.HasSuffix(lines[1], " katy-discordd: boom (repeated 2 times)") {
		t.Fatalf("summary line = %q", lines[1])
	}
	if !strings.HasSuffix(lines[2], " katy-discordd: boom") {
		t.Fatalf("new line = %q", lines[2])
	}
}

func TestLoggerResolveEmitsRecoveryAndClears(t *testing.T) {
	var buf bytes.Buffer
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	l := newLogger(&buf)
	l.now = func() time.Time { return now }

	l.Resolve("poll:x", "recovered")
	if buf.Len() != 0 {
		t.Fatalf("resolve without entry emitted %q", buf.String())
	}
	l.Note("poll:x", "boom")
	l.Resolve("poll:x", "poll want %s: recovered", "x")
	l.Resolve("poll:x", "poll want %s: recovered", "x")

	lines := strings.Split(strings.TrimSuffix(buf.String(), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("got %d lines, want 2: %q", len(lines), buf.String())
	}
	if !strings.HasSuffix(lines[1], " katy-discordd: poll want x: recovered") {
		t.Fatalf("recovery line = %q", lines[1])
	}
	l.mu.Lock()
	_, still := l.entries["poll:x"]
	l.mu.Unlock()
	if still {
		t.Fatal("resolve did not clear entry")
	}
}
