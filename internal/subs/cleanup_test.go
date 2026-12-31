package subs

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// Pure judgement: covered episodes all in library -> void;
// any covered episode still missing -> keep; range0 only
// voids when the subscription is provably complete /
// known-empty missing.
func TestZombiePaidCovered(t *testing.T) {
	tv := Subscription{MediaType: MediaTV, Season: 1, TotalEpisodes: 12}
	cases := []struct {
		name    string
		sub     Subscription
		cand    Candidate
		missing []int
		have    []int
		want    bool
	}{
		{
			name:    "覆盖集全 have 作废",
			sub:     tv,
			cand:    Candidate{Season: 1, EpisodeFrom: 5, EpisodeTo: 8},
			missing: []int{9, 10, 11, 12},
			have:    []int{1, 2, 3, 4, 5, 6, 7, 8},
			want:    true,
		},
		{
			name:    "部分缺集保留",
			sub:     tv,
			cand:    Candidate{Season: 1, EpisodeFrom: 5, EpisodeTo: 8},
			missing: []int{7, 9, 10, 11, 12},
			have:    []int{1, 2, 3, 4, 5, 6, 8},
			want:    false,
		},
		{
			name:    "单集已入库作废",
			sub:     tv,
			cand:    Candidate{Season: 1, EpisodeFrom: 5, EpisodeTo: 5},
			missing: []int{6},
			have:    []int{5},
			want:    true,
		},
		{
			name:    "range0 订阅已齐作废",
			sub:     tv,
			cand:    Candidate{Season: 1},
			missing: []int{},
			have:    []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12},
			want:    true,
		},
		{
			name:    "range0 仍缺集保留",
			sub:     tv,
			cand:    Candidate{Season: 1},
			missing: []int{12},
			have:    []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11},
			want:    false,
		},
		{
			name:    "range0 总集数未知保留",
			sub:     Subscription{MediaType: MediaTV, Season: 1},
			cand:    Candidate{Season: 1},
			missing: nil,
			have:    []int{1, 2, 3},
			want:    false,
		},
		{
			name:    "总集数未知但覆盖集全 have 作废",
			sub:     Subscription{MediaType: MediaTV, Season: 1},
			cand:    Candidate{Season: 1, EpisodeFrom: 1, EpisodeTo: 3},
			missing: nil,
			have:    []int{1, 2, 3},
			want:    true,
		},
		{
			name:    "订阅已齐时 ranged 也作废",
			sub:     tv,
			cand:    Candidate{Season: 1, EpisodeFrom: 1, EpisodeTo: 12},
			missing: []int{},
			have:    []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12},
			want:    true,
		},
		{
			name:    "异季候选不按本季判断",
			sub:     tv,
			cand:    Candidate{Season: 2, EpisodeFrom: 1, EpisodeTo: 3},
			missing: []int{},
			have:    []int{1, 2, 3},
			want:    false,
		},
		{
			name:    "候选季未知按集数判断",
			sub:     tv,
			cand:    Candidate{EpisodeFrom: 1, EpisodeTo: 2},
			missing: []int{3},
			have:    []int{1, 2},
			want:    true,
		},
		{
			name:    "电影已入库 range0 作废",
			sub:     Subscription{MediaType: MediaMovie},
			cand:    Candidate{},
			missing: []int{},
			have:    []int{1},
			want:    true,
		},
		{
			name:    "电影未入库保留",
			sub:     Subscription{MediaType: MediaMovie},
			cand:    Candidate{},
			missing: []int{1},
			have:    nil,
			want:    false,
		},
		{
			name:    "倒置范围不作废",
			sub:     tv,
			cand:    Candidate{Season: 1, EpisodeFrom: 8, EpisodeTo: 5},
			missing: []int{9},
			have:    []int{5, 6, 7, 8},
			want:    false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := zombiePaidCovered(tc.sub, tc.cand, tc.missing, tc.have); got != tc.want {
				t.Fatalf("zombiePaidCovered = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestPendingUnlockExpired(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	cases := []struct {
		name string
		raw  string
		want bool
	}{
		{"expires_at unix 已过期",
			fmt.Sprintf(`{"candidate":{},"chat_id":42,"expires_at":%d}`, now.Unix()-60), true},
		{"expires_at unix 未过期",
			fmt.Sprintf(`{"candidate":{},"chat_id":42,"expires_at":%d}`, now.Unix()+600), false},
		{"ExpiresAt unix 已过期",
			fmt.Sprintf(`{"ExpiresAt":%d}`, now.Unix()-1), true},
		{"ExpiresAt RFC3339 已过期",
			fmt.Sprintf(`{"ExpiresAt":%q}`, now.Add(-time.Hour).Format(time.RFC3339)), true},
		{"ExpiresAt RFC3339 未过期",
			fmt.Sprintf(`{"ExpiresAt":%q}`, now.Add(time.Hour).Format(time.RFC3339)), false},
		{"解析失败不动", `not json`, false},
		{"空值不动", ``, false},
		{"缺过期字段不动", `{"candidate":{},"chat_id":42}`, false},
		{"过期字段为零不动", `{"expires_at":0}`, false},
		{"过期字段垃圾不动", `{"expires_at":"soon"}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := pendingUnlockExpired(tc.raw, now); got != tc.want {
				t.Fatalf("pendingUnlockExpired(%s) = %v, want %v", tc.raw, got, tc.want)
			}
		})
	}
}

// DB integration: zombie candidates of a following subscription
// are voided, still-needed / un-notified / paused-subscription
// candidates are untouched, and only expired TG stashes go.
func TestCleanupZombiePaidDB(t *testing.T) {
	ctx := context.Background()
	have := []int{1, 2, 3, 4, 5, 6, 7, 8}
	f := newFixture(t, Options{
		LibraryEpisodes: func(_ context.Context, _ int64, _ int) ([]int, error) {
			return have, nil
		},
	})
	sub := f.mustCreate(t, Subscription{
		Title: "示例剧", TmdbID: 101, MediaType: MediaTV,
		Season: 1, TotalEpisodes: 12, Status: StatusFollowing,
	})
	paused := f.mustCreate(t, Subscription{
		Title: "暂停剧", TmdbID: 102, MediaType: MediaTV,
		Season: 1, TotalEpisodes: 12, Status: StatusPaused,
	})
	pool := f.engine.pool
	insert := func(subID int64, key string, from, to int, status string, notified bool) int64 {
		t.Helper()
		var id int64
		err := pool.QueryRow(ctx, `
INSERT INTO sub_candidates(sub_id, source, resource_key, title, season,
    episode_from, episode_to, status, points, paid_notified_at)
VALUES($1, 'hdhaven', $2, '示例剧', 1, $3, $4, $5, 5,
    CASE WHEN $6 THEN now() ELSE NULL END)
RETURNING id`, subID, key, from, to, status, notified).Scan(&id)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	zombie := insert(sub.ID, "zombie", 5, 8, CandidatePending, true)     // 全 have -> 作废
	needed := insert(sub.ID, "needed", 9, 12, CandidatePending, true)    // 仍缺 -> 保留
	unnotified := insert(sub.ID, "plain", 1, 4, CandidatePending, false) // 未通知 -> 不动
	pausedCand := insert(paused.ID, "paused", 1, 4, CandidatePending, true)

	now := f.now
	stash := func(key, value string) {
		t.Helper()
		if err := f.settings.Set(ctx, key, value); err != nil {
			t.Fatal(err)
		}
	}
	stash("tg_pending_unlock_42",
		fmt.Sprintf(`{"candidate":{},"chat_id":42,"expires_at":%d}`, now.Unix()-3600))
	stash("tg_pending_unlock_43",
		fmt.Sprintf(`{"candidate":{},"chat_id":43,"expires_at":%d}`, now.Unix()+3600))
	stash("tg_pending_unlock_44", `garbage`)

	cleaned, err := f.engine.CleanupZombiePaid(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if cleaned != 2 { // 1 zombie candidate + 1 expired stash
		t.Fatalf("cleaned = %d, want 2", cleaned)
	}
	state := func(id int64) (string, bool) {
		t.Helper()
		var status string
		var notified bool
		err := pool.QueryRow(ctx, `
SELECT status, paid_notified_at IS NOT NULL FROM sub_candidates WHERE id=$1`,
			id).Scan(&status, &notified)
		if err != nil {
			t.Fatal(err)
		}
		return status, notified
	}
	if status, notified := state(zombie); status != CandidateRejected || notified {
		t.Fatalf("zombie = %s notified=%v, want rejected/false", status, notified)
	}
	for name, id := range map[string]int64{
		"needed": needed, "paused": pausedCand,
	} {
		if status, notified := state(id); status != CandidatePending || !notified {
			t.Fatalf("%s = %s notified=%v, want pending/true", name, status, notified)
		}
	}
	if status, notified := state(unnotified); status != CandidatePending || notified {
		t.Fatalf("unnotified = %s notified=%v, want pending/false", status, notified)
	}
	for key, wantGone := range map[string]bool{
		"tg_pending_unlock_42": true,
		"tg_pending_unlock_43": false,
		"tg_pending_unlock_44": false,
	} {
		v, err := f.settings.Get(ctx, key, "")
		if err != nil {
			t.Fatal(err)
		}
		if gone := v == ""; gone != wantGone {
			t.Fatalf("stash %s gone=%v, want %v (value %q)", key, gone, wantGone, v)
		}
	}
	// Idempotent: a second pass cleans nothing.
	cleaned, err = f.engine.CleanupZombiePaid(ctx)
	if err != nil || cleaned != 0 {
		t.Fatalf("second pass cleaned=%d err=%v, want 0/nil", cleaned, err)
	}
}
