package subs

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Manual 立即检查 bypasses the fail-streak backoff / next_check_at
// schedule (but nothing else: same source, same offer path).
func TestCheckOneBypassesBackoff(t *testing.T) {
	ctx := context.Background()
	var searched, offered atomic.Int32
	f := newFixture(t, Options{
		Source: CandidateSourceFunc(func(_ context.Context, sub Subscription, _ []int) ([]CandidateInput, error) {
			searched.Add(1)
			return []CandidateInput{{
				Source: "hdhaven", ResourceKey: "k1", Title: sub.Title,
				EpisodeFrom: 3, EpisodeTo: 3,
			}}, nil
		}),
		OnCandidate: func(_ context.Context, _ Subscription, _ Candidate) error {
			offered.Add(1)
			return nil
		},
		LibraryEpisodes: func(context.Context, int64, int) ([]int, error) {
			return []int{1, 2}, nil
		},
	})
	sub := f.mustCreate(t, Subscription{
		Title: "大夏守墓人", MediaType: MediaTV, Season: 1, TotalEpisodes: 40,
	})
	// Deep in failure backoff: not due for 20h.
	if _, err := f.engine.pool.Exec(ctx,
		`UPDATE subscriptions SET fail_streak=5, next_check_at=$2 WHERE id=$1`,
		sub.ID, f.now.Add(20*time.Hour)); err != nil {
		t.Fatal(err)
	}
	// Scheduled round must not touch it.
	res, err := f.engine.RunOnce(ctx)
	if err != nil || res.Checked != 0 || searched.Load() != 0 {
		t.Fatalf("RunOnce checked a backed-off sub: %+v searched=%d err=%v",
			res, searched.Load(), err)
	}
	// Manual check runs now and offers.
	got, err := f.engine.CheckOne(ctx, sub.ID)
	if err != nil {
		t.Fatal(err)
	}
	if searched.Load() != 1 || offered.Load() != 1 {
		t.Fatalf("searched=%d offered=%d, want 1/1", searched.Load(), offered.Load())
	}
	if got.FailStreak != 0 {
		t.Fatalf("fail_streak=%d, want cleared after successful check", got.FailStreak)
	}
}

// A manual check shares RunOnce's mutex: while one is in flight,
// both a second manual check and a scheduled round are refused
// instead of double-offering.
func TestCheckOneMutualExclusion(t *testing.T) {
	ctx := context.Background()
	started := make(chan struct{})
	release := make(chan struct{})
	var once atomic.Bool
	f := newFixture(t, Options{
		Source: CandidateSourceFunc(func(context.Context, Subscription, []int) ([]CandidateInput, error) {
			if once.CompareAndSwap(false, true) {
				close(started)
				<-release
			}
			return nil, nil
		}),
		OnCandidate: func(context.Context, Subscription, Candidate) error { return nil },
	})
	sub := f.mustCreate(t, Subscription{
		Title: "大夏守墓人", MediaType: MediaTV, Season: 1, TotalEpisodes: 40,
	})
	done := make(chan error, 1)
	go func() {
		_, err := f.engine.CheckOne(ctx, sub.ID)
		done <- err
	}()
	<-started
	if _, err := f.engine.CheckOne(ctx, sub.ID); !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("concurrent CheckOne err=%v, want ErrAlreadyRunning", err)
	}
	if _, err := f.engine.RunOnce(ctx); !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("concurrent RunOnce err=%v, want ErrAlreadyRunning", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// A radar candidate already in the DB is offered even when every
// search source returns nothing usable this round (previously the
// subscription just went back to 等待资源 and the candidate starved).
func TestRadarCandidateOfferedWhenSearchEmpty(t *testing.T) {
	ctx := context.Background()
	var offered []Candidate
	f := newFixture(t, Options{
		Source: CandidateSourceFunc(func(context.Context, Subscription, []int) ([]CandidateInput, error) {
			return nil, nil // HDHaven/聚影 find nothing; RE0 cooling down
		}),
		OnCandidate: func(_ context.Context, _ Subscription, c Candidate) error {
			offered = append(offered, c)
			return nil
		},
		LibraryEpisodes: func(context.Context, int64, int) ([]int, error) {
			return []int{1, 2}, nil
		},
	})
	sub := f.mustCreate(t, Subscription{
		Title: "大夏守墓人", MediaType: MediaTV, Season: 1, TotalEpisodes: 40,
	})
	detail, _ := json.Marshal(map[string]any{
		"pan_type": "guangya", "link": "https://www.guangyapan.com/s/gy001",
	})
	if _, err := f.engine.UpsertCandidates(ctx, sub, []int{3}, []CandidateInput{{
		Source: "radar", ResourceKey: "radar:chan_a:201:0",
		Title: "大夏守墓人", EpisodeFrom: 3, EpisodeTo: 3, Detail: detail,
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.engine.CheckOne(ctx, sub.ID); err != nil {
		t.Fatal(err)
	}
	if len(offered) != 1 || offered[0].Source != "radar" {
		t.Fatalf("offered = %+v, want the radar candidate", offered)
	}
	cands, _ := f.engine.ListCandidates(ctx, sub.ID, false)
	if len(cands) != 1 || cands[0].Status != CandidateAccepted {
		t.Fatalf("candidates = %+v, want accepted", cands)
	}
}

// The self-wired OnCandidate dispatches radar candidates to
// ShareTransfer behind cloud_write_enabled, and a deferred
// transfer (e.g. paid HDHaven page above cap 0 needing
// confirmation) stays deferred, not a subscription failure.
func TestRadarShareTransferWiring(t *testing.T) {
	ctx := context.Background()
	var calls []string
	deferNext := false
	f := newFixture(t, Options{
		ShareTransfer: func(_ context.Context, title, link, panType, code string) error {
			calls = append(calls, panType+" "+link+" "+code)
			if deferNext {
				return ErrCandidateDeferred
			}
			return nil
		},
	})
	if f.engine.wiring == nil {
		t.Fatal("expected self-wired cloud wiring")
	}
	sub := Subscription{ID: 1, Title: "大夏守墓人"}
	detail, _ := json.Marshal(candidateDetail{
		PanType: "guangya", Link: "https://www.guangyapan.com/s/gy001",
		AccessCode: "x9k2",
	})
	cand := Candidate{Source: "radar", Title: "大夏守墓人", Detail: detail}

	// Write gate closed: deferred, transfer never called.
	if err := f.engine.opts.OnCandidate(ctx, sub, cand); !errors.Is(err, ErrCandidateDeferred) {
		t.Fatalf("gate closed err=%v, want deferred", err)
	}
	if len(calls) != 0 {
		t.Fatalf("transfer called behind closed gate: %v", calls)
	}
	if err := f.settings.Set(ctx, KeyWriteEnabled, "1"); err != nil {
		t.Fatal(err)
	}
	if err := f.engine.opts.OnCandidate(ctx, sub, cand); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 || !strings.Contains(calls[0], "guangya") ||
		!strings.Contains(calls[0], "x9k2") {
		t.Fatalf("calls = %v", calls)
	}
	// Deferred transfer propagates as deferred.
	deferNext = true
	if err := f.engine.opts.OnCandidate(ctx, sub, cand); !errors.Is(err, ErrCandidateDeferred) {
		t.Fatalf("deferred transfer err=%v, want deferred", err)
	}
}
