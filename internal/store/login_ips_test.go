package store_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"
)

// v56 new-IP login reminder accounting: seed silently, alert
// on later new IPs, cooldown defers (never drops), suppress
// settles, cap/age prune, claim release retries.
func TestRecordLoginIP(t *testing.T) {
	st, _ := openStore(t)
	ctx := context.Background()
	u, err := st.CreateUserWithRole(ctx, "admin", "hash", true)
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 12, 27, 21, 0, 0, 0, time.UTC)
	rec := func(ip string, now time.Time, suppress bool) (out struct {
		NewIP, Seeded, Notify bool
		FirstSeenAt           time.Time
	}) {
		t.Helper()
		o, err := st.RecordLoginIP(ctx, u.ID, ip, "网页端", now,
			time.Hour, 180*24*time.Hour, 50, suppress, false)
		if err != nil {
			t.Fatalf("RecordLoginIP(%s): %v", ip, err)
		}
		out.NewIP, out.Seeded, out.Notify = o.NewIP, o.Seeded, o.Notify
		out.FirstSeenAt = o.FirstSeenAt
		return out
	}

	// First-ever login seeds silently.
	if o := rec("1.1.1.1", t0, false); !o.NewIP || !o.Seeded || o.Notify {
		t.Fatalf("seed = %+v, want new+seeded, no notify", o)
	}
	// Known IP: no alert.
	if o := rec("1.1.1.1", t0.Add(time.Minute), false); o.NewIP || o.Notify {
		t.Fatalf("known = %+v, want neither new nor notify", o)
	}
	// New IP right after seeding alerts (seed does not start
	// the cooldown).
	if o := rec("2.2.2.2", t0.Add(2*time.Minute), false); !o.NewIP || o.Seeded || !o.Notify {
		t.Fatalf("new ip = %+v, want notify", o)
	}
	// Another new IP inside the 1h cooldown: deferred.
	if o := rec("3.3.3.3", t0.Add(3*time.Minute), false); !o.NewIP || o.Notify {
		t.Fatalf("cooling new ip = %+v, want deferred", o)
	}
	// Still cooling on its next login; delivered after cooldown
	// with the original first-seen time.
	if o := rec("3.3.3.3", t0.Add(30*time.Minute), false); o.Notify {
		t.Fatalf("cooling retry = %+v, want still deferred", o)
	}
	o := rec("3.3.3.3", t0.Add(63*time.Minute), false)
	if !o.Notify || !o.FirstSeenAt.Equal(t0.Add(3*time.Minute)) {
		t.Fatalf("deferred delivery = %+v, want notify, first seen t0+3m", o)
	}
	// Suppressed new IP settles: no alert now or later.
	if o := rec("4.4.4.4", t0.Add(3*time.Hour), true); !o.NewIP || o.Notify {
		t.Fatalf("suppressed = %+v, want settled", o)
	}
	if o := rec("4.4.4.4", t0.Add(5*time.Hour), false); o.Notify {
		t.Fatalf("suppressed later = %+v, want no backlog alert", o)
	}
	// login_count / surface tracked.
	var count int64
	var surface string
	if err := st.Pool().QueryRow(ctx, `
SELECT login_count, last_surface FROM user_login_ips
WHERE user_id=$1 AND ip='1.1.1.1'`, u.ID).Scan(&count, &surface); err != nil || count != 2 {
		t.Fatalf("1.1.1.1 count=%d surface=%q err=%v, want 2", count, surface, err)
	}
}

func TestRecordLoginIPClaimReleaseAndAge(t *testing.T) {
	st, _ := openStore(t)
	ctx := context.Background()
	u, err := st.CreateUserWithRole(ctx, "admin", "hash", true)
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 12, 27, 21, 0, 0, 0, time.UTC)
	rec := func(ip string, now time.Time) (notify bool, claimed time.Time) {
		t.Helper()
		o, err := st.RecordLoginIP(ctx, u.ID, ip, "网页端", now,
			time.Hour, 180*24*time.Hour, 50, false, false)
		if err != nil {
			t.Fatal(err)
		}
		return o.Notify, o.ClaimedAt
	}
	rec("1.1.1.1", t0) // seed
	notify, claimed := rec("2.2.2.2", t0.Add(time.Minute))
	if !notify {
		t.Fatal("new IP must claim")
	}
	// Send failed -> release -> next login re-claims (the
	// released stamp no longer starts a cooldown).
	if err := st.ReleaseLoginIPClaim(ctx, u.ID, "2.2.2.2", claimed); err != nil {
		t.Fatal(err)
	}
	if notify, _ := rec("2.2.2.2", t0.Add(2*time.Minute)); !notify {
		t.Fatal("released claim must re-notify on next login")
	}
	// A stale release must not clear the newer claim.
	if err := st.ReleaseLoginIPClaim(ctx, u.ID, "2.2.2.2", claimed); err != nil {
		t.Fatal(err)
	}
	if notify, _ := rec("2.2.2.2", t0.Add(3*time.Minute)); notify {
		t.Fatal("stale release cleared the live claim")
	}

	// Age: returning from an IP unseen >180d alerts as new,
	// and other aged rows are pruned.
	later := t0.Add(181 * 24 * time.Hour)
	if notify, _ := rec("1.1.1.1", later); !notify {
		t.Fatal("aged-out IP return must alert as new")
	}
	var rows int
	if err := st.Pool().QueryRow(ctx,
		`SELECT count(*) FROM user_login_ips WHERE user_id=$1`,
		u.ID).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("rows after age prune = %d, %v; want 1", rows, err)
	}
}

func TestRecordLoginIPCapAndConcurrency(t *testing.T) {
	st, _ := openStore(t)
	ctx := context.Background()
	u, err := st.CreateUserWithRole(ctx, "admin", "hash", true)
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 12, 27, 21, 0, 0, 0, time.UTC)
	// Cap 3: oldest pruned, current kept.
	for i := 1; i <= 5; i++ {
		if _, err := st.RecordLoginIP(ctx, u.ID,
			fmt.Sprintf("10.0.0.%d", i), "网页端",
			t0.Add(time.Duration(i)*time.Minute),
			0, 180*24*time.Hour, 3, false, false); err != nil {
			t.Fatal(err)
		}
	}
	var ips []string
	rows, err := st.Pool().Query(ctx, `
SELECT ip FROM user_login_ips WHERE user_id=$1 ORDER BY ip`, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var ip string
		if err := rows.Scan(&ip); err != nil {
			t.Fatal(err)
		}
		ips = append(ips, ip)
	}
	rows.Close()
	if fmt.Sprint(ips) != "[10.0.0.3 10.0.0.4 10.0.0.5]" {
		t.Fatalf("capped ips = %v, want newest 3", ips)
	}

	// Concurrent first logins from distinct IPs: exactly one
	// seed, exactly one alert claim (cooldown), rest pending.
	u2, err := st.CreateUserWithRole(ctx, "second", "hash", false)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	seeds, notifies := 0, 0
	for i := 1; i <= 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			o, err := st.RecordLoginIP(ctx, u2.ID,
				fmt.Sprintf("192.0.2.%d", i), "网页端", t0,
				time.Hour, 180*24*time.Hour, 50, false, false)
			if err != nil {
				t.Errorf("concurrent record: %v", err)
				return
			}
			mu.Lock()
			if o.Seeded {
				seeds++
			}
			if o.Notify {
				notifies++
			}
			mu.Unlock()
		}(i)
	}
	wg.Wait()
	if seeds != 1 || notifies != 1 {
		t.Fatalf("concurrent seeds=%d notifies=%d, want 1/1", seeds, notifies)
	}

	// Deleting the user cascades the seen set away.
	if _, err := st.Pool().Exec(ctx,
		`DELETE FROM users WHERE id=$1`, u2.ID); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := st.Pool().QueryRow(ctx,
		`SELECT count(*) FROM user_login_ips WHERE user_id=$1`,
		u2.ID).Scan(&left); err != nil || left != 0 {
		t.Fatalf("cascade left=%d err=%v, want 0", left, err)
	}
}
