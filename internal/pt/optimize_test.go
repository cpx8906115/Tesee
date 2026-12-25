package pt

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Concurrent check-ins for one site: the atomic claim lets
// exactly one run hit the site.
func TestCheckinConcurrentClaimSingleHit(t *testing.T) {
	svc := openTestService(t)
	_ = svc.Settings.Set(context.Background(), KeyEnabled, "1")
	ctx := context.Background()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		time.Sleep(50 * time.Millisecond)
		fmt.Fprint(w, loggedInMark+"签到成功，获得 15 魔力")
	}))
	defer srv.Close()
	site, err := svc.CreateSite(ctx, "并发站", srv.URL, true, "uid=1")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	results := make([]Checkin, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], _ = svc.CheckinSite(ctx, true, site)
		}(i)
	}
	wg.Wait()
	if hits.Load() != 1 {
		t.Fatalf("site hits = %d, want 1", hits.Load())
	}
	success := 0
	for _, r := range results {
		if r.Success {
			success++
		}
	}
	if success == 0 {
		t.Fatalf("no successful checkin: %+v", results)
	}
}

// A hung attendance page is bounded by the per-request timeout.
func TestCheckinRequestTimeout(t *testing.T) {
	svc := openTestService(t)
	_ = svc.Settings.Set(context.Background(), KeyEnabled, "1")
	svc.CheckinTimeout = 100 * time.Millisecond
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(2 * time.Second)
		fmt.Fprint(w, loggedInMark+"签到成功")
	}))
	defer srv.Close()
	site, err := svc.CreateSite(ctx, "慢站", srv.URL, true, "uid=1")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	res, err := svc.CheckinSite(ctx, true, site)
	if err != nil {
		t.Fatal(err)
	}
	if res.Success {
		t.Fatalf("hung site reported success: %+v", res)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("checkin took %v, timeout not applied", elapsed)
	}
}

// Subscription push writes the download ledger; a later round
// with the same pick does not re-download/re-push.
func TestCheckSubLedgerNoDuplicatePush(t *testing.T) {
	svc := openTestService(t)
	_ = svc.Settings.Set(context.Background(), KeyEnabled, "1")
	ctx := context.Background()
	var downloads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/torrents.php":
			fmt.Fprint(w, loggedInMark+nexusFixture)
		case "/download.php":
			downloads.Add(1)
			fmt.Fprint(w, "d4:infoe")
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	if _, err := svc.CreateSite(ctx, "订阅站", srv.URL, true, "uid=1"); err != nil {
		t.Fatal(err)
	}
	sub, err := svc.CreateSub(ctx, PTSub{Title: "某剧", TMDBID: 123, Season: 1, TotalEpisodes: 12})
	if err != nil {
		t.Fatal(err)
	}
	svc.Missing = func(_ context.Context, _ PTSub) ([]int, error) {
		return []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}, nil
	}
	adder := &fakeAdder{}
	svc.QB = adder

	res, err := svc.CheckSub(ctx, sub, CheckSubOptions{Enabled: true})
	if err != nil || res.Pushed != 1 {
		t.Fatalf("first push res=%+v err=%v", res, err)
	}
	var ledgerRows int
	var status string
	if err := svc.Store.Pool().QueryRow(ctx,
		`SELECT count(*), COALESCE(max(status),'') FROM pt_download_ledger`).
		Scan(&ledgerRows, &status); err != nil || ledgerRows != 1 || status != "pushed" {
		t.Fatalf("ledger rows=%d status=%q err=%v", ledgerRows, status, err)
	}

	// Same missing set again (library not yet ingested): ledger
	// suppresses the duplicate download/push.
	res, err = svc.CheckSub(ctx, sub, CheckSubOptions{Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Pushed != 0 || res.Already != 1 {
		t.Fatalf("second round res=%+v, want Already=1 Pushed=0", res)
	}
	if downloads.Load() != 1 || len(adder.files) != 1 {
		t.Fatalf("duplicate push: downloads=%d files=%v", downloads.Load(), adder.files)
	}
	if !strings.Contains(adder.files[0], "101") {
		t.Fatalf("unexpected file %v", adder.files)
	}
}
