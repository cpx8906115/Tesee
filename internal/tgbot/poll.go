package tgbot

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// pollLockKey serializes getUpdates across Tesea instances (pg
// advisory lock). Arbitrary but stable; distinct from the store
// migration lock.
const pollLockKey = 0x7467626f74 // "tgbot"

// getUpdates long-polls one batch.
func (b *Bot) getUpdates(ctx context.Context, cfg Config, offset int64, timeoutSec int) ([]Update, error) {
	result, err := b.call(ctx, cfg, "getUpdates", map[string]any{
		"offset":          offset,
		"timeout":         timeoutSec,
		"allowed_updates": []string{"message"},
	})
	if err != nil {
		return nil, err
	}
	var updates []Update
	if err := json.Unmarshal(result, &updates); err != nil {
		return nil, &APIError{Method: "getUpdates", Description: "返回了非预期响应"}
	}
	return updates, nil
}

// loadOffset returns max(persisted, in-memory): if a persist
// failed earlier in this process, the in-memory value is ahead
// and must win, or handled updates would replay (a replayed
// link message could re-trigger unlock/transfer work).
func (b *Bot) loadOffset(ctx context.Context) int64 {
	offset := b.offset
	if b.Settings != nil {
		if v, _ := b.Settings.Get(ctx, KeyOffset, ""); v != "" {
			if n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil && n > offset {
				offset = n
			}
		}
	}
	b.offset = offset
	return offset
}

// saveOffset advances the offset monotonically and persists it
// with bounded retries on a detached context: the update has
// already been handled, so losing the offset risks replay.
func (b *Bot) saveOffset(ctx context.Context, offset int64) {
	if offset > b.offset {
		b.offset = offset
	}
	if b.Settings == nil {
		return
	}
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		bg, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		err = b.Settings.Set(bg, KeyOffset, strconv.FormatInt(b.offset, 10))
		cancel()
		if err == nil {
			return
		}
	}
	b.log().Warn("tgbot: offset 持久化失败（内存值保留，重启可能回放）",
		"offset", b.offset, "error", err.Error())
}

// pollBatch fetches and handles one getUpdates batch, persisting
// the offset after each update so a restart never replays handled
// messages. Returns the number handled.
func (b *Bot) pollBatch(ctx context.Context, cfg Config, timeoutSec int) (int, error) {
	offset := b.loadOffset(ctx)
	updates, err := b.getUpdates(ctx, cfg, offset, timeoutSec)
	if err != nil {
		return 0, err
	}
	handled := 0
	for _, upd := range updates {
		if err := b.HandleUpdate(ctx, cfg, upd); err != nil {
			// A failed reply must not wedge the queue: log and
			// still advance past the update.
			b.log().Warn("tgbot: 处理更新失败", "update", upd.ID, "error", err.Error())
		}
		if upd.ID+1 > offset {
			offset = upd.ID + 1
		}
		b.saveOffset(ctx, offset)
		handled++
	}
	return handled, nil
}

// PollOnce handles a single non-blocking batch (timeout 0). It
// respects the same default-off gate as Poll: while
// tg_poll_enabled is off it does nothing and returns (0, nil).
func (b *Bot) PollOnce(ctx context.Context) (int, error) {
	cfg, err := b.Config(ctx)
	if err != nil {
		return 0, err
	}
	if !cfg.PollEnabled {
		return 0, nil
	}
	if cfg.Token == "" {
		return 0, ErrNotConfigured
	}
	return b.pollBatch(ctx, cfg, 0)
}

// acquirePollLock takes the single-poller lock: a PostgreSQL
// advisory lock on a dedicated connection when a store is wired,
// else a settings heartbeat (fresh heartbeat from another owner
// blocks). The returned release func must be called on exit.
func (b *Bot) acquirePollLock(ctx context.Context) (func(), error) {
	if b.Store != nil {
		conn, err := b.Store.Pool().Acquire(ctx)
		if err != nil {
			return nil, err
		}
		var locked bool
		if err := conn.QueryRow(ctx,
			"SELECT pg_try_advisory_lock($1)", pollLockKey).Scan(&locked); err != nil {
			conn.Release()
			return nil, err
		}
		if !locked {
			conn.Release()
			return nil, ErrPollLocked
		}
		return func() {
			if _, err := conn.Exec(context.Background(),
				"SELECT pg_advisory_unlock($1)", pollLockKey); err != nil {
				b.log().Warn("tg poll advisory unlock failed", "err", err)
			}
			conn.Release()
		}, nil
	}
	if b.Settings != nil {
		if b.owner == "" {
			raw := make([]byte, 8)
			_, _ = rand.Read(raw)
			b.owner = hex.EncodeToString(raw)
		}
		if v, _ := b.Settings.Get(ctx, KeyHeartbeat, ""); v != "" {
			parts := strings.SplitN(v, "|", 2)
			if len(parts) == 2 && parts[0] != b.owner {
				if ts, err := strconv.ParseInt(parts[1], 10, 64); err == nil &&
					b.now().Unix()-ts < 90 {
					return nil, ErrPollLocked
				}
			}
		}
		b.beat(ctx)
		return func() {
			if v, _ := b.Settings.Get(context.Background(), KeyHeartbeat, ""); strings.HasPrefix(v, b.owner+"|") {
				_ = b.Settings.Delete(context.Background(), KeyHeartbeat)
			}
		}, nil
	}
	return func() {}, nil
}

func (b *Bot) beat(ctx context.Context) {
	if b.Settings == nil || b.owner == "" {
		return
	}
	_ = b.Settings.Set(ctx, KeyHeartbeat,
		fmt.Sprintf("%s|%d", b.owner, b.now().Unix()))
}

// Poll runs the getUpdates long-poll loop until ctx is cancelled
// (returns nil). While tg_poll_enabled is off — the default during
// parallel running, so the live Tesee bot keeps sole ownership of
// the token — Poll returns nil immediately without any network
// traffic. When enabled it first takes the single-instance lock
// (ErrPollLocked if another Tesea instance polls), then loops:
// network errors back off exponentially (2s→30s); repeated 409
// conflicts mean another consumer (likely Tesee) still polls, so
// Poll gives up with ErrConflict instead of fighting it.
func (b *Bot) Poll(ctx context.Context) error {
	cfg, err := b.Config(ctx)
	if err != nil {
		return err
	}
	if !cfg.PollEnabled {
		b.log().Info("tgbot: 轮询未开启（tg_poll_enabled=0），跳过")
		return nil
	}
	if cfg.Token == "" {
		return ErrNotConfigured
	}
	release, err := b.acquirePollLock(ctx)
	if err != nil {
		return err
	}
	defer release()

	timeout := b.PollTimeoutSec
	if timeout <= 0 {
		timeout = 25
	}
	backoff := 2 * time.Second
	conflicts := 0
	for {
		if ctx.Err() != nil {
			return nil
		}
		// Re-read config each round so token/admin rotation and
		// flipping tg_poll_enabled off take effect without a
		// restart.
		if fresh, err := b.Config(ctx); err == nil {
			cfg = fresh
			if !cfg.PollEnabled {
				b.log().Info("tgbot: 轮询已被关闭（tg_poll_enabled=0），停止")
				return nil
			}
		}
		b.beat(ctx)
		_, err := b.pollBatch(ctx, cfg, timeout)
		if err == nil {
			backoff = 2 * time.Second
			conflicts = 0
			continue
		}
		if ctx.Err() != nil || errors.Is(err, context.Canceled) {
			return nil
		}
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.Code == http.StatusConflict {
			conflicts++
			b.log().Warn("tgbot: getUpdates 409 冲突", "count", conflicts)
			if conflicts >= 3 {
				return ErrConflict
			}
		} else {
			b.log().Warn("tgbot: getUpdates 失败，退避重试", "error", err.Error())
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		if backoff < 30*time.Second {
			backoff *= 2
		}
	}
}

// PollSupervised runs Poll under a supervisor: Poll returns nil
// immediately while tg_poll_enabled is off (and when it is
// flipped off mid-run), and returns an error on lock conflict /
// repeated 409 / missing token. Without supervision any of those
// would stop polling until the next process restart — e.g.
// starting with polling off and flipping it on in settings never
// took effect. The supervisor re-checks every minute while off
// and retries errors with backoff (30s doubling to 5m), until
// ctx is cancelled.
func (b *Bot) PollSupervised(ctx context.Context) {
	b.supervisePoll(ctx, b.Poll, sleepCtx)
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

func (b *Bot) supervisePoll(ctx context.Context,
	poll func(context.Context) error,
	sleep func(context.Context, time.Duration) bool) {
	backoff := 30 * time.Second
	for ctx.Err() == nil {
		err := func() (err error) {
			defer func() {
				if rec := recover(); rec != nil {
					b.log().Error("tgbot poll panic", "panic", rec)
					err = fmt.Errorf("tgbot poll panic: %v", rec)
				}
			}()
			return poll(ctx)
		}()
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			// Polling off (or cleanly stopped): re-check soon so
			// flipping tg_poll_enabled on takes effect live.
			backoff = 30 * time.Second
			if !sleep(ctx, time.Minute) {
				return
			}
			continue
		}
		b.log().Warn("tgbot: 轮询退出，退避后重试",
			"error", err.Error(), "retry_in", backoff.String())
		if !sleep(ctx, backoff) {
			return
		}
		if backoff < 5*time.Minute {
			backoff *= 2
			if backoff > 5*time.Minute {
				backoff = 5 * time.Minute
			}
		}
	}
}
