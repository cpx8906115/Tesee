package drives

import (
	"context"
	"testing"
	"time"
)

// Cross-instance shared gate: real-endpoint 115/Guangya clients
// share one serialGate per provider (aggregate start rate is
// capped once, not once per instance), playback still jumps
// queued batch work across instances, a default-constructed
// client never loosens an explicitly configured spacing, and
// mock/disabled-spacing rigs keep private gates.
func TestSharedGateAcrossInstances(t *testing.T) {
	resetSharedGates()
	defer resetSharedGates()
	ctx := context.Background()

	a := NewP115(P115Config{Cookie: "UID=1_x", Config: Config{
		MinInterval: 60 * time.Millisecond, PlaybackInterval: 10 * time.Millisecond}})
	b := NewP115(P115Config{Cookie: "UID=1_x"})
	if a.gate != b.gate {
		t.Fatal("two real-endpoint 115 clients must share one gate")
	}
	// Default construction must not loosen the explicit 60ms
	// back to the 800ms provider default... nor tighten it:
	// the shared interval stays the configured one.
	if b.gate.batchInterval != 60*time.Millisecond {
		t.Fatalf("shared batch interval = %v, want configured 60ms", b.gate.batchInterval)
	}
	// An explicit reconfiguration (settings change picked up by
	// a rebuilt client) does apply to the shared gate.
	c := NewP115(P115Config{Cookie: "UID=1_x", Config: Config{
		MinInterval: 80 * time.Millisecond, PlaybackInterval: 10 * time.Millisecond}})
	if c.gate != a.gate || a.gate.batchInterval != 80*time.Millisecond {
		t.Fatalf("explicit interval must update shared gate: %v", a.gate.batchInterval)
	}

	// Spacing is enforced across instances: a batch start on a
	// delays the next batch start on b.
	start := time.Now()
	if err := a.gate.acquire(ctx, PriorityBatch); err != nil {
		t.Fatal(err)
	}
	a.gate.releasePriority(PriorityBatch)
	if err := b.gate.acquire(ctx, PriorityBatch); err != nil {
		t.Fatal(err)
	}
	b.gate.releasePriority(PriorityBatch)
	if elapsed := time.Since(start); elapsed < 80*time.Millisecond {
		t.Fatalf("cross-instance batch spacing not enforced: %v", elapsed)
	}

	// Playback priority across instances: batch queued on b
	// first, playback queued on a second; playback runs first
	// once the in-flight batch grant is released.
	if err := a.gate.acquire(ctx, PriorityBatch); err != nil {
		t.Fatal(err)
	}
	order := make(chan string, 2)
	go func() {
		_ = b.gate.acquire(ctx, PriorityBatch)
		order <- "batch"
		b.gate.releasePriority(PriorityBatch)
	}()
	time.Sleep(30 * time.Millisecond) // batch enqueued first
	go func() {
		_ = a.gate.acquire(ctx, PriorityPlayback)
		order <- "playback"
		a.gate.releasePriority(PriorityPlayback)
	}()
	time.Sleep(30 * time.Millisecond)
	a.gate.releasePriority(PriorityBatch)
	if first, second := <-order, <-order; first != "playback" || second != "batch" {
		t.Fatalf("order = %s,%s want playback,batch", first, second)
	}

	// Guangya shares its own gate, distinct from 115's, with
	// the default playback page concurrency intact.
	g1 := NewGuangya(GuangyaConfig{AccessToken: "x"})
	g2 := NewGuangya(GuangyaConfig{AccessToken: "x"})
	if g1.gate != g2.gate {
		t.Fatal("two real-endpoint guangya clients must share one gate")
	}
	if g1.gate == a.gate {
		t.Fatal("115 and guangya must not share a gate")
	}
	if g1.gate.maxPlayback != guangyaDefaultPageConc {
		t.Fatalf("guangya shared maxPlayback = %d, want %d",
			g1.gate.maxPlayback, guangyaDefaultPageConc)
	}
	if g1.gate.batchInterval != 350*time.Millisecond ||
		g1.gate.playbackInterval != 100*time.Millisecond {
		t.Fatalf("guangya shared intervals = %v/%v, want 350ms/100ms",
			g1.gate.batchInterval, g1.gate.playbackInterval)
	}

	// Mock-endpoint and spacing-disabled rigs stay private and
	// do not touch the shared gate's intervals.
	mock := NewP115(P115Config{Cookie: "UID=1_x", Config: Config{
		BaseURL: "http://127.0.0.1:1", MinInterval: -1, PlaybackInterval: -1}})
	if mock.gate == a.gate {
		t.Fatal("mock-endpoint client must keep a private gate")
	}
	fast := NewGuangya(GuangyaConfig{AccessToken: "x", Config: Config{
		MinInterval: -1, PlaybackInterval: -1}})
	if fast.gate == g1.gate {
		t.Fatal("spacing-disabled client must keep a private gate")
	}
	if a.gate.batchInterval != 80*time.Millisecond {
		t.Fatalf("private rig mutated shared interval: %v", a.gate.batchInterval)
	}
}
