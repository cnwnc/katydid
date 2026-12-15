package discord

import "testing"

func TestBeginRetryAllowsProcessed(t *testing.T) {
	b := NewBot(nil, nil, nil, Config{})
	const id = "msg-1"
	b.processed[id] = true
	if !b.beginRetry(id) {
		t.Fatal("beginRetry on processed message = false, want true")
	}
	if b.beginRetry(id) {
		t.Fatal("beginRetry while in flight = true, want false")
	}
	if b.beginClick(id) {
		t.Fatal("beginClick on processed message = true, want false")
	}
}

func TestRetryHandled(t *testing.T) {
	b := NewBot(nil, nil, nil, Config{})
	b.markRetryHandled("w1")
	if !b.retryHandled("w1") {
		t.Fatal("retryHandled(w1) = false, want true")
	}
	if b.retryHandled("w2") {
		t.Fatal("retryHandled(w2) = true, want false")
	}
}
