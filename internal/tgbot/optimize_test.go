package tgbot

import (
	"context"
	"errors"
	"testing"
	"time"
)

// Offset is monotonic: a stale save/load never moves it backwards
// (replay protection when persistence failed earlier).
func TestOffsetMonotonicMax(t *testing.T) {
	bot := &Bot{}
	ctx := context.Background()
	bot.saveOffset(ctx, 101)
	bot.saveOffset(ctx, 50)
	if got := bot.loadOffset(ctx); got != 101 {
		t.Fatalf("offset = %d, want 101", got)
	}
}

// Supervisor: polling off (nil error) re-checks; errors back off;
// cancellation exits. Starting with polling off must recover when
// flipped on, without a process restart.
func TestSupervisePollRecovers(t *testing.T) {
	bot := &Bot{}
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	var sleeps []time.Duration
	poll := func(context.Context) error {
		calls++
		switch calls {
		case 1:
			return nil // polling off at startup
		case 2:
			return errors.New("conflict")
		default:
			cancel()
			return nil
		}
	}
	sleep := func(_ context.Context, d time.Duration) bool {
		sleeps = append(sleeps, d)
		return true
	}
	bot.supervisePoll(ctx, poll, sleep)
	if calls != 3 {
		t.Fatalf("poll calls = %d, want 3", calls)
	}
	if len(sleeps) != 2 || sleeps[0] != time.Minute || sleeps[1] != 30*time.Second {
		t.Fatalf("sleeps = %v, want [1m 30s]", sleeps)
	}
}
