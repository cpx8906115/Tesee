package radar

// P2-4 regression: FetchNew must report an unconnected gap
// instead of letting the watermark jump over unseen posts.

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
)

// Pages of 2 posts each, newest id 1000; lastID far behind so
// 20 pages cannot connect back: connected=false, posts still
// returned for processing, maxID reported but not to advance to.
func TestFetchNewGapNotConnected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		before := int64(1002)
		if b := r.URL.Query().Get("before"); b != "" {
			before, _ = strconv.ParseInt(b, 10, 64)
		}
		fmt.Fprint(w, previewPage("busy",
			post(before-2, "a"), post(before-1, "b")))
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL}
	posts, maxID, connected, err := c.FetchNew(context.Background(), "busy", 10)
	if err != nil {
		t.Fatal(err)
	}
	if connected {
		t.Fatal("gap fetch must report connected=false")
	}
	if maxID != 1001 || len(posts) == 0 || posts[0].PostID <= 10 {
		t.Fatalf("posts=%d maxID=%d first=%v", len(posts), maxID, posts[0].PostID)
	}
	// 20 pages x 2 posts fetched, oldest = 1001-39.
	if posts[0].PostID != 962 {
		t.Fatalf("oldest fetched = %d, want 962 (20 pages)", posts[0].PostID)
	}
}

func TestPruneDoneIDs(t *testing.T) {
	done := map[int64]bool{5: true, 9: true, 7: true, 3: true}
	got := pruneDoneIDs(done, 5)
	if len(got) != 2 || got[0] != 7 || got[1] != 9 {
		t.Fatalf("prune = %v, want [7 9]", got)
	}
}
