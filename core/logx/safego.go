package logx

import (
	"log/slog"
	"runtime/debug"
)

// Recover is a deferred panic guard for background goroutines:
// a panic in a scan-warm/prefetch/backfill loop must log and end
// that goroutine, never take the whole server (and playback)
// down with it. Usage: defer logx.Recover(log, "scan-warm").
// A nil log falls back to slog.Default() (the redacting handler
// both apps install at startup).
func Recover(log *slog.Logger, name string) {
	if rec := recover(); rec != nil {
		if log == nil {
			log = slog.Default()
		}
		log.Error("background goroutine panic",
			"goroutine", name, "panic", rec,
			"stack", string(debug.Stack()))
	}
}

// Go runs fn in a new goroutine under Recover.
func Go(log *slog.Logger, name string, fn func()) {
	go func() {
		defer Recover(log, name)
		fn()
	}()
}
