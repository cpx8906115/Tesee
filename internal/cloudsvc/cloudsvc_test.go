package cloudsvc

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/cpx8906115/Tesee/core/testdb"
	"github.com/cpx8906115/Tesee/internal/store"
	"github.com/cpx8906115/Tesee/internal/unlock"
)

func TestGatesDefaultPausedAndLedgerDedup(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.DSN(t), 4)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	settings, err := store.NewSettings(st, "", filepath.Join(t.TempDir(), "key"))
	if err != nil {
		t.Fatal(err)
	}
	svc := New(st, settings)
	// Parallel running: write paths off by default, unlock paused.
	if svc.WriteEnabled(ctx) {
		t.Fatal("write paths must default off")
	}
	if g := svc.Gates(ctx); !g.Paused {
		t.Fatalf("gates must default paused: %+v", g)
	}
	// 0 = paused, never unlimited, even with writes+auto on.
	_ = settings.Set(ctx, KeyWriteEnabled, "1")
	_ = settings.Set(ctx, KeyAutoUnlock, "1")
	if g := svc.Gates(ctx); !g.Paused || g.DailyMax != 0 {
		t.Fatalf("daily max 0 must pause: %+v", g)
	}
	_ = settings.Set(ctx, KeyUnlockDailyMax, "2")
	_ = settings.Set(ctx, KeyUnlockMaxPerRun, "1")
	if g := svc.Gates(ctx); g.Paused {
		t.Fatalf("1/2/1 gates must open: %+v", g)
	}
	// Ledger claim dedup: second claim of same resource refused.
	ledger := &unlock.PGLedger{Pool: st.Pool()}
	ok, _, err := ledger.Claim(ctx, unlock.Entry{Source: "hdhaven", ResourceKey: "slug-1", Title: "t", Points: 5})
	if err != nil || !ok {
		t.Fatalf("first claim: %v %v", ok, err)
	}
	ok, _, err = ledger.Claim(ctx, unlock.Entry{Source: "hdhaven", ResourceKey: "slug-1", Title: "t"})
	if err != nil || ok {
		t.Fatalf("duplicate claim must be refused: %v %v", ok, err)
	}
	if err := ledger.Complete(ctx, "hdhaven", "slug-1", unlock.Result{PointsCost: 5}, 5); err != nil {
		t.Fatal(err)
	}
	if n, err := svc.UnlocksToday(ctx); err != nil || n != 1 {
		t.Fatalf("unlocks today=%d err=%v", n, err)
	}
	// Secret login state encrypted at rest, presence only.
	_ = settings.SetSecret(ctx, "p115_cookie", "UID=fake")
	entries, _ := settings.List(ctx)
	for _, e := range entries {
		if e.Key == "p115_cookie" && (e.Value != "" || !e.HasValue) {
			t.Fatalf("secret leaked in list: %+v", e)
		}
	}
	// Presence is per service, OR-ing each service's credential
	// keys: Guangya stored as access/refresh pair (no legacy
	// session JSON), HDHaven/Jying/TG/TMDB under their token keys
	// must all read as present under the canonical names the
	// extensions page renders.
	_ = settings.SetSecret(ctx, "guangya_access_token", "a")
	_ = settings.SetSecret(ctx, "guangya_refresh_token", "r")
	_ = settings.SetSecret(ctx, "hdhaven_access_token", "h")
	_ = settings.SetSecret(ctx, "jying_token", "j")
	_ = settings.SetSecret(ctx, "tg_bot_token", "t")
	_ = settings.SetSecret(ctx, "tmdb_api_key", "k")
	_ = settings.Set(ctx, "qb_url", "http://127.0.0.1:9090")
	_ = settings.SetSecret(ctx, "qb_password", "p")
	present := svc.LoginStatePresent(ctx)
	for _, key := range []string{
		"p115_cookie", "guangya_session", "hdhaven", "jying",
		"tg", "tmdb", "qb",
	} {
		if !present[key] {
			t.Fatalf("present[%s]=false, want true (all: %v)", key, present)
		}
	}
	for _, key := range []string{"opensubtitles", "ai"} {
		if present[key] {
			t.Fatalf("present[%s]=true, want false (all: %v)", key, present)
		}
	}
}
