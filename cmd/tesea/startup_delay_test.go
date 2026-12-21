package main

import (
	"context"
	"testing"
	"time"
)

func TestParseStartupDelay(t *testing.T) {
	for raw, want := range map[string]time.Duration{
		"":     0,
		"0":    0,
		"-5":   0,
		"abc":  0,
		"30":   30 * time.Second,
		" 60 ": 60 * time.Second,
		"600":  600 * time.Second,
		"9999": 600 * time.Second, // clamped
	} {
		if got := parseStartupDelay(raw); got != want {
			t.Errorf("parseStartupDelay(%q) = %v, want %v", raw, got, want)
		}
	}
}

func TestWaitStartupDelay(t *testing.T) {
	if !waitStartupDelay(context.Background(), 0) {
		t.Fatal("zero delay must proceed")
	}
	if !waitStartupDelay(context.Background(), 10*time.Millisecond) {
		t.Fatal("elapsed delay must proceed")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if waitStartupDelay(ctx, time.Minute) {
		t.Fatal("cancelled ctx must not proceed")
	}
	// Cancellation mid-wait returns promptly (SIGTERM path).
	ctx, cancel = context.WithCancel(context.Background())
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	if waitStartupDelay(ctx, time.Minute) {
		t.Fatal("mid-wait cancel must not proceed")
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("mid-wait cancel did not return promptly")
	}
}
