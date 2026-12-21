package drives

import (
	"errors"
	"sync"
	"testing"
	"time"
)

func TestLoginHealthExpiredAndBackoff(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	tr := NewLoginHealthTracker(func() time.Time { return now })
	authErr := newError("115", KindAuth, "登录超时")

	if !tr.ShouldProbe("p115") || !tr.SkipUntil("p115").IsZero() {
		t.Fatal("fresh drive must be probeable")
	}
	// Streak 1: not yet expired, 15m backoff.
	st := tr.RecordAuthFailure("p115", authErr)
	if st.Consecutive != 1 || st.Expired || st.LastError != "登录超时" ||
		!st.LastFailure.Equal(now) || !st.NextProbe.Equal(now.Add(15*time.Minute)) {
		t.Fatalf("after 1 failure = %+v", st)
	}
	if tr.ShouldProbe("p115") || !tr.SkipUntil("p115").Equal(now.Add(15*time.Minute)) {
		t.Fatal("probe must be skipped during backoff")
	}
	now = now.Add(15 * time.Minute)
	if !tr.ShouldProbe("p115") || !tr.SkipUntil("p115").IsZero() {
		t.Fatal("probe must be allowed once backoff elapses")
	}
	// Streak 2: expired, 30m backoff.
	st = tr.RecordAuthFailure("p115", authErr)
	if st.Consecutive != 2 || !st.Expired ||
		!st.NextProbe.Equal(now.Add(30*time.Minute)) {
		t.Fatalf("after 2 failures = %+v", st)
	}
	// Backoff grows 1h then caps at 2h.
	for i, want := range []time.Duration{time.Hour, 2 * time.Hour, 2 * time.Hour} {
		now = st.NextProbe
		st = tr.RecordAuthFailure("p115", authErr)
		if !st.Expired || !st.NextProbe.Equal(now.Add(want)) {
			t.Fatalf("failure %d: nextProbe=%v want +%v (state %+v)",
				i+3, st.NextProbe, want, st)
		}
	}
	if snap := tr.Snapshot("p115"); snap != st {
		t.Fatalf("snapshot %+v != last state %+v", snap, st)
	}
}

func TestLoginHealthSuccessClearsAndReset(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	tr := NewLoginHealthTracker(func() time.Time { return now })
	tr.RecordAuthFailure("guangya", errors.New("token expired"))
	tr.RecordAuthFailure("guangya", errors.New("token expired"))
	if !tr.Snapshot("guangya").Expired {
		t.Fatal("guangya should be expired after 2 failures")
	}
	now = now.Add(time.Hour)
	st := tr.RecordSuccess("guangya")
	if st.Consecutive != 0 || st.Expired || st.LastError != "" ||
		!st.NextProbe.IsZero() || !st.LastFailure.IsZero() ||
		!st.LastOK.Equal(now) {
		t.Fatalf("after success = %+v", st)
	}
	if !tr.ShouldProbe("guangya") {
		t.Fatal("success must re-enable probing immediately")
	}
	// A failure after success starts a fresh streak at 15m.
	st = tr.RecordAuthFailure("guangya", nil)
	if st.Consecutive != 1 || st.Expired ||
		!st.NextProbe.Equal(now.Add(15*time.Minute)) || !st.LastOK.Equal(now) {
		t.Fatalf("fresh streak = %+v", st)
	}
	// Reset forgets everything, including LastOK.
	st = tr.Reset("guangya")
	if st.Consecutive != 0 || st.Expired || !st.LastOK.IsZero() ||
		!st.NextProbe.IsZero() || st.Drive != "guangya" {
		t.Fatalf("after reset = %+v", st)
	}
	if snap := tr.Snapshot("guangya"); snap.Consecutive != 0 || !snap.LastOK.IsZero() {
		t.Fatalf("snapshot after reset = %+v", snap)
	}
}

func TestLoginHealthDriveNames(t *testing.T) {
	tr := NewLoginHealthTracker(nil)
	// "115" and "p115" are the same record.
	tr.RecordAuthFailure("115", errors.New("登录超时"))
	st := tr.RecordAuthFailure(" p115 ", errors.New("登录超时"))
	if st.Drive != "p115" || st.Consecutive != 2 || !st.Expired {
		t.Fatalf("alias state = %+v", st)
	}
	if tr.Snapshot("115").Consecutive != 2 {
		t.Fatal("snapshot via alias must see the same record")
	}
	// Other drives are independent; unknown drive = zero state.
	if snap := tr.Snapshot("guangya"); snap.Consecutive != 0 || snap.Drive != "guangya" {
		t.Fatalf("independent drive = %+v", snap)
	}
	// Empty name is a no-op.
	if st := tr.RecordAuthFailure("", errors.New("x")); st.Consecutive != 0 {
		t.Fatalf("empty drive = %+v", st)
	}
	if !tr.ShouldProbe("") {
		t.Fatal("empty drive must be probeable")
	}
}

func TestLoginHealthConcurrent(t *testing.T) {
	tr := NewLoginHealthTracker(nil)
	const n = 50
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tr.RecordAuthFailure("p115", errors.New("登录超时"))
			_ = tr.Snapshot("p115")
			_ = tr.ShouldProbe("p115")
		}()
	}
	wg.Wait()
	if got := tr.Snapshot("p115").Consecutive; got != n {
		t.Fatalf("consecutive = %d, want %d", got, n)
	}
}
