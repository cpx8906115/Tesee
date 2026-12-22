package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/internal/archive"
	"github.com/cpx8906115/Tesee/internal/scheduler"
)

func TestRegisterArchiveJobsGates(t *testing.T) {
	ctx := context.Background()
	write, qbOn, pollCfg, qbCfg := false, false, false, false
	pollRuns, qbRuns, recycleRuns := 0, 0, 0
	sched := scheduler.New(scheduler.Options{})
	err := registerArchiveJobs(sched, archiveJobDeps{
		writeEnabled:   func(context.Context) bool { return write },
		qbEnabled:      func(context.Context) bool { return qbOn },
		pollConfigured: func(context.Context) bool { return pollCfg },
		qbConfigured:   func(context.Context) bool { return qbCfg },
		pollRun:        func(context.Context) error { pollRuns++; return nil },
		qbRun:          func(context.Context) error { qbRuns++; return nil },
		recycleRun:     func(context.Context) error { recycleRuns++; return nil },
		qbInterval:     time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	names := sched.Names()
	if len(names) != 3 || names[0] != jobArchivePoll || names[1] != jobQBArchive || names[2] != jobRecycleClean {
		t.Fatalf("jobs = %v", names)
	}
	for _, st := range sched.Status() {
		want := archivePollInterval
		if st.Name == jobQBArchive {
			want = time.Minute
		}
		if st.Name == jobRecycleClean {
			want = 12 * time.Hour
		}
		if st.Interval != want {
			t.Fatalf("%s interval = %s, want %s", st.Name, st.Interval, want)
		}
	}

	// All gates closed: neither job executes, even manually.
	for _, name := range names {
		if err := sched.Trigger(ctx, name); !errors.Is(err, scheduler.ErrDisabled) {
			t.Fatalf("trigger %s err = %v, want ErrDisabled", name, err)
		}
	}
	// Write on but executor not configured: still disabled (no
	// fake archive runs against production).
	write, qbOn = true, true
	for _, name := range names {
		if err := sched.Trigger(ctx, name); !errors.Is(err, scheduler.ErrDisabled) {
			t.Fatalf("unconfigured trigger %s err = %v", name, err)
		}
	}
	if pollRuns != 0 || qbRuns != 0 || recycleRuns != 0 {
		t.Fatalf("runs poll=%d qb=%d recycle=%d, want 0", pollRuns, qbRuns, recycleRuns)
	}
	// Executor configured: both run. qB additionally needs qbOn.
	pollCfg, qbCfg = true, true
	if err := sched.Trigger(ctx, jobArchivePoll); err != nil || pollRuns != 1 {
		t.Fatalf("poll trigger err=%v runs=%d", err, pollRuns)
	}
	qbOn = false
	if err := sched.Trigger(ctx, jobQBArchive); !errors.Is(err, scheduler.ErrDisabled) {
		t.Fatalf("qb trigger with qb_archive_enabled off err = %v", err)
	}
	qbOn = true
	if err := sched.Trigger(ctx, jobQBArchive); err != nil || qbRuns != 1 {
		t.Fatalf("qb trigger err=%v runs=%d", err, qbRuns)
	}
	if err := sched.Trigger(ctx, jobRecycleClean); err != nil || recycleRuns != 1 {
		t.Fatalf("recycle trigger err=%v runs=%d", err, recycleRuns)
	}
}

func TestIsQBOffline(t *testing.T) {
	if !isQBOffline(&archive.QBError{Msg: "qBittorrent 网络请求失败"}) {
		t.Fatal("network error should be offline")
	}
	if isQBOffline(&archive.QBError{Msg: "qBittorrent 登录失败"}) {
		t.Fatal("auth error must still surface")
	}
	if isQBOffline(errors.New("boom")) || isQBOffline(nil) {
		t.Fatal("non-qB errors must surface")
	}
}
