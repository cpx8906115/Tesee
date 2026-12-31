package settingsapi

import (
	"strings"
	"testing"
	"time"
)

func TestSecretExportEncryption(t *testing.T) {
	enc, err := encryptSecrets("correct horse", []byte(`{"k":"v"}`))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(enc, "correct") {
		t.Fatal("ciphertext leaks passphrase")
	}
	plain, err := decryptSecrets("correct horse", enc)
	if err != nil || string(plain) != `{"k":"v"}` {
		t.Fatalf("roundtrip = %s, %v", plain, err)
	}
	if _, err := decryptSecrets("wrong horse!", enc); err == nil {
		t.Fatal("wrong passphrase must fail")
	}
}

func TestProbeCacheBackoff(t *testing.T) {
	calls := 0
	run := func() probeResult {
		calls++
		return probeResult{State: "unknown", Message: "down"}
	}
	kind := "test-kind-backoff"
	extProbeCache.mu.Lock()
	delete(extProbeCache.m, kind)
	extProbeCache.mu.Unlock()
	cachedProbe(kind, false, run)
	cachedProbe(kind, false, run) // fresh failure cache: no re-probe
	if calls != 1 {
		t.Fatalf("calls = %d, want 1 (backoff cache)", calls)
	}
	res := cachedProbe(kind, true, run) // manual force re-probes
	if calls != 2 || res.ConsecutiveFailures != 2 {
		t.Fatalf("force calls=%d failures=%d", calls, res.ConsecutiveFailures)
	}
	// Success resets streak and records lastOK.
	res = cachedProbe(kind, true, func() probeResult {
		return probeResult{State: "ok", Message: "up"}
	})
	if res.ConsecutiveFailures != 0 || res.LastOKAt == "" {
		t.Fatalf("success reset = %+v", res)
	}
	if ttl := probeTTL(&probeCacheEntry{res: probeResult{State: "ok"}}); ttl != 5*time.Minute {
		t.Fatalf("ok ttl = %v", ttl)
	}
}

func TestExtRowSortAbnormalFirst(t *testing.T) {
	rows := []extRow{
		{Kind: "tmdb", State: "ok"},
		{Kind: "hdhaven", State: "expired"},
		{Kind: "qb", State: "unconfigured"},
		{Kind: "ai", State: "unknown"},
	}
	order := map[string]int{"hdhaven": 2, "tmdb": 4, "ai": 5, "qb": 6}
	sortRows(rows, order)
	want := []string{"hdhaven", "ai", "qb", "tmdb"}
	for i, k := range want {
		if rows[i].Kind != k {
			t.Fatalf("rows[%d]=%s want %s (%+v)", i, rows[i].Kind, k, rows)
		}
	}
}
