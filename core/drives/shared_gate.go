package drives

import (
	"sync"
	"time"
)

// Process-wide shared serial gates, one per provider (115 /
// guangya).
//
// Before this, every client instance carried its own
// serialGate: the playback resolver, the archive executor, the
// TG transfer wiring, the cloud-status checker and the tools
// adapter each constructed a fresh P115/Guangya, so N instances
// could each start requests at the full batch/playback spacing
// and the aggregate rate against the provider was N times the
// configured budget — exactly the 风控 exposure the spacing is
// meant to cap (drive_min_interval_sec only ever throttled one
// instance at a time).
//
// Now all real-endpoint clients of a provider share one gate:
// one queue, one lastStart, one 10s start window. Playback
// priority is unchanged — it lives in the gate itself
// (playback tickets jump queued batch tickets, batch aging is
// capped), so sharing cannot demote a play behind queued batch
// work; a play can only wait for the one batch API request
// already in flight, the same bound the scan-warm batch lane
// already imposed inside the playback client. The OSS data
// plane still bypasses the gate entirely (p115_write.go), so
// part uploads never hold it.
//
// Interval reconciliation across instances: an explicitly
// configured interval (MinInterval/PlaybackInterval/PageConcurrency
// non-zero — in production the drive_min_interval_sec setting,
// read identically by playback/archive/TG) wins, last explicit
// construction applies, so a settings change picked up by a
// rebuilt client takes effect on the shared gate. A
// default-constructed client (status checker, tools) never
// rewrites the shared intervals: it must not loosen a stricter
// configured spacing back to the provider default, and its own
// requests simply inherit the shared budget.
//
// Isolation exceptions (private gate, as before): clients
// pointed at a mock/custom endpoint (BaseURL/Bases/OSSBaseURL)
// or with spacing explicitly disabled (negative interval).
// Those are test rigs; letting them share would both pollute
// the production gate's start window with mock traffic and
// make test timing depend on unrelated tests. No production
// caller sets any of these (ParseMinInterval floors the
// setting at 0.3s).
var sharedGates = struct {
	sync.Mutex
	byProvider map[string]*serialGate
}{byProvider: map[string]*serialGate{}}

// gateFor returns the shared gate for provider, creating it
// with the given (already default-resolved) intervals on first
// use and applying explicitly-configured values on later
// constructions. maxPlayback <= 0 leaves the concurrency
// untouched (115: always serial).
func gateFor(provider string, batch, playback time.Duration, batchExplicit, playbackExplicit bool, maxPlayback int, maxPlaybackExplicit bool) *serialGate {
	sharedGates.Lock()
	defer sharedGates.Unlock()
	gate, ok := sharedGates.byProvider[provider]
	if !ok {
		gate = newSerialGate(batch, playback)
		if maxPlayback > 0 {
			gate.setPlaybackConcurrency(maxPlayback)
		}
		sharedGates.byProvider[provider] = gate
		return gate
	}
	gate.mu.Lock()
	if batchExplicit {
		gate.batchInterval = batch
	}
	if playbackExplicit {
		gate.playbackInterval = playback
	}
	if maxPlaybackExplicit && maxPlayback > 0 {
		if maxPlayback < 1 {
			maxPlayback = 1
		}
		gate.maxPlayback = maxPlayback
	}
	gate.mu.Unlock()
	return gate
}

// privateGate reports whether cfg opts out of the shared gate
// (mock/custom endpoint or spacing explicitly disabled; see
// the package comment above).
func privateGate(cfg Config, customEndpoint bool) bool {
	return customEndpoint || cfg.BaseURL != "" ||
		cfg.MinInterval < 0 || cfg.PlaybackInterval < 0
}

// resetSharedGates drops the registry (tests only: shared
// state must not leak intervals/start windows between tests).
func resetSharedGates() {
	sharedGates.Lock()
	sharedGates.byProvider = map[string]*serialGate{}
	sharedGates.Unlock()
}
