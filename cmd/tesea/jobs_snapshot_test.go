package main

// C5 (优化 C 组): job registry snapshot. registerJobs is the
// single wiring point for every scheduler job; a renamed,
// dropped or re-cadenced job must show up here deliberately,
// not silently in production (job_runs history and the
// persisted sched_next_* marks are keyed by these names).

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cpx8906115/Tesee/core/testdb"
	"github.com/cpx8906115/Tesee/internal/scheduler"
	"github.com/cpx8906115/Tesee/internal/store"
)

func TestRegisterJobsSnapshot(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.DSN(t), 4)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	settings, err := store.NewSettings(st, "",
		filepath.Join(t.TempDir(), "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	// Services stay nil: registration only captures them in
	// closures; nothing runs in this test.
	a := &app{
		st:       st,
		settings: settings,
		log:      slog.New(slog.DiscardHandler),
		sched: scheduler.New(scheduler.Options{
			Pool: st.Pool(), Settings: settings,
			Logger: slog.New(slog.DiscardHandler),
		}),
	}
	a.registerJobs()

	var lines []string
	for _, st := range a.sched.Status() {
		switch {
		case st.Cron != "":
			lines = append(lines, fmt.Sprintf("%s cron %s", st.Name, st.Cron))
		case st.DailyAt != "":
			lines = append(lines, fmt.Sprintf("%s daily %s", st.Name, st.DailyAt))
		default:
			lines = append(lines, fmt.Sprintf("%s every %s", st.Name, st.Interval))
		}
	}
	want := []string{
		"subs-run every 30m0s",
		"radar every 20m0s",
		"hot-auto-subscribe daily 08:10",
		"library-auto-follow daily 08:20",
		"subs-brief daily 09:00",
		"pt-subs every 30m0s",
		"checkin daily 06:30",
		"checkin-retry every 5m0s",
		"pt-checkin daily 07:30",
		"transfer-reconcile every 5m0s",
		"media-scan every 24h0m0s",
		"archive-poll every 5m0s",
		"qb-archive every 1m0s",
		"link-sync every 15m0s",
		"recycle-clean every 12h0m0s",
		"gap-totals-refresh daily 05:10",
		"subs-tmdb-following every 6h0m0s",
		"housekeeping daily 04:30",
		"search-rules-refresh cron 30 2 * * *",
		"collection-backfill every 5m0s",
		"runtime-backfill every 10m0s",
		"people-backfill every 1m0s",
		"auto-classify every 5m0s",
		"music-scrape every 1m0s",
	}
	if strings.Join(lines, "\n") != strings.Join(want, "\n") {
		t.Fatalf("job registry drifted:\ngot:\n%s\nwant:\n%s",
			strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}
}
