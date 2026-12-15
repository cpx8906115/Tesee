package loginlimit

import (
	"net/http"
	"testing"
	"time"
)

func TestLockAfterMaxFailsAndAgesOut(t *testing.T) {
	l := New()
	now := time.Now()
	l.now = func() time.Time { return now }
	key := "alice|1.2.3.4"
	for i := 0; i < MaxFails-1; i++ {
		l.RecordFailure(key)
	}
	if locked, _ := l.Locked(key); locked {
		t.Fatal("locked before budget exhausted")
	}
	l.RecordFailure(key)
	locked, retry := l.Locked(key)
	if !locked || retry <= 0 || retry > LockWindow {
		t.Fatalf("locked=%v retry=%v", locked, retry)
	}
	// Other IP / other user unaffected.
	if locked, _ := l.Locked("alice|5.6.7.8"); locked {
		t.Fatal("different IP locked")
	}
	if locked, _ := l.Locked("bob|1.2.3.4"); locked {
		t.Fatal("different user locked")
	}
	now = now.Add(LockWindow + time.Second)
	if locked, _ := l.Locked(key); locked {
		t.Fatal("still locked after window")
	}
}

func TestClearOnSuccess(t *testing.T) {
	l := New()
	for i := 0; i < MaxFails; i++ {
		l.RecordFailure("a|1.1.1.1")
	}
	l.Clear("a|1.1.1.1")
	if locked, _ := l.Locked("a|1.1.1.1"); locked {
		t.Fatal("clear did not unlock")
	}
}

func TestKeyFoldingAndClientIP(t *testing.T) {
	r := &http.Request{RemoteAddr: "203.0.113.9:5555",
		Header: http.Header{"X-Forwarded-For": []string{"10.0.0.1"}}}
	if got := Key("  Alice ", r); got != "alice|203.0.113.9" {
		t.Fatalf("key=%q (forwarded header must be ignored)", got)
	}
	r6 := &http.Request{RemoteAddr: "[2001:db8::1]:443"}
	if got := ClientIP(r6); got != "2001:db8::1" {
		t.Fatalf("ipv6=%q", got)
	}
}

func TestMapBounded(t *testing.T) {
	l := New()
	for i := 0; i < maxKeys+100; i++ {
		l.RecordFailure(string(rune(i)) + "|1.2.3.4")
	}
	if len(l.failures) > maxKeys {
		t.Fatalf("failures map = %d keys, want <= %d", len(l.failures), maxKeys)
	}
}
