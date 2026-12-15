package mediaserver_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/cpx8906115/Tesee/internal/mediaserver"
)

type embyPage struct {
	Items []struct {
		Id          string
		IndexNumber int
		ParentIndex int `json:"ParentIndexNumber"`
		SeriesId    string
	}
	TotalRecordCount int
	StartIndex       int
}

func getPage(t *testing.T, f *fixture, path string) embyPage {
	t.Helper()
	code, body, _ := f.get(t, path)
	if code != 200 {
		t.Fatalf("GET %s = %d %s", path, code, body)
	}
	var page embyPage
	if err := json.Unmarshal(body, &page); err != nil {
		t.Fatalf("decode %s: %v (%s)", path, err, body)
	}
	return page
}

// NextUp: after completing E1, the next-up episode is E2 (which
// has no play_state row); pagination reports the real total and
// echoes StartIndex; Limit=0 is an empty page with total.
func TestEmbyNextUpPaginationSemantics(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if err := f.svc.SetPlayed(ctx, f.userID, f.ep1.ID, true); err != nil {
		t.Fatal(err)
	}
	page := getPage(t, f, "/Shows/NextUp")
	if page.TotalRecordCount != 1 || len(page.Items) != 1 ||
		page.Items[0].IndexNumber != 2 || page.StartIndex != 0 {
		t.Fatalf("nextup = %+v, want E2 total=1", page)
	}
	page = getPage(t, f, "/Shows/NextUp?Limit=0")
	if page.TotalRecordCount != 1 || len(page.Items) != 0 {
		t.Fatalf("nextup limit0 = %+v", page)
	}
	page = getPage(t, f, "/Shows/NextUp?Limit=1&StartIndex=5")
	if page.TotalRecordCount != 1 || len(page.Items) != 0 || page.StartIndex != 5 {
		t.Fatalf("nextup beyond = %+v", page)
	}
	page = getPage(t, f, "/Shows/NextUp?StartIndex=-3")
	if page.StartIndex != 0 || len(page.Items) != 1 {
		t.Fatalf("nextup negative start = %+v", page)
	}
	page = getPage(t, f, fmt.Sprintf("/Shows/NextUp?SeriesId=%d", f.series.ID))
	if len(page.Items) != 1 {
		t.Fatalf("nextup series filter = %+v", page)
	}
	page = getPage(t, f, "/Shows/NextUp?SeriesId=999999")
	if page.TotalRecordCount != 0 || len(page.Items) != 0 {
		t.Fatalf("nextup other series = %+v", page)
	}
}

// Episodes: Season=0 (specials) is a real filter, SeasonId
// resolves, Limit=0/StartIndex semantics hold.
func TestEmbyEpisodesPaginationSemantics(t *testing.T) {
	f := newFixture(t)
	base := fmt.Sprintf("/Shows/%d/Episodes", f.series.ID)
	page := getPage(t, f, base)
	if page.TotalRecordCount != 2 || len(page.Items) != 2 {
		t.Fatalf("episodes = %+v", page)
	}
	page = getPage(t, f, base+"?Season=1&Limit=1&StartIndex=1")
	if page.TotalRecordCount != 2 || len(page.Items) != 1 ||
		page.Items[0].IndexNumber != 2 || page.StartIndex != 1 {
		t.Fatalf("episodes page2 = %+v", page)
	}
	page = getPage(t, f, base+"?Season=0")
	if page.TotalRecordCount != 0 || len(page.Items) != 0 {
		t.Fatalf("episodes season0 = %+v, want empty (specials filter)", page)
	}
	page = getPage(t, f, base+"?Limit=0")
	if page.TotalRecordCount != 2 || len(page.Items) != 0 {
		t.Fatalf("episodes limit0 = %+v", page)
	}
	// SeasonId: find the season item id via Seasons.
	seasons := getPage(t, f, fmt.Sprintf("/Shows/%d/Seasons", f.series.ID))
	if len(seasons.Items) != 1 {
		t.Fatalf("seasons = %+v", seasons)
	}
	page = getPage(t, f, base+"?SeasonId="+seasons.Items[0].Id)
	if page.TotalRecordCount != 2 || len(page.Items) != 2 {
		t.Fatalf("episodes by SeasonId = %+v", page)
	}
	page = getPage(t, f, base+"?SeasonId=999999")
	if page.TotalRecordCount != 0 || len(page.Items) != 0 {
		t.Fatalf("episodes bad SeasonId = %+v", page)
	}
}

// AuthenticateByName shares the web login budget: 10 failures
// lock the username+IP pair (429 + Retry-After even for the
// correct password), empty probes do not count.
func TestEmbyAuthenticateRateLimit(t *testing.T) {
	f := newFixture(t)
	post := func(user, pw string) (int, http.Header) {
		resp, err := http.Post(f.admin.URL+"/Users/AuthenticateByName",
			"application/json",
			strings.NewReader(fmt.Sprintf(`{"Username":%q,"Pw":%q}`, user, pw)))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		_, _ = io.ReadAll(resp.Body)
		return resp.StatusCode, resp.Header
	}
	// Empty probes never count.
	for i := 0; i < 15; i++ {
		if code, _ := post("", ""); code != 401 {
			t.Fatalf("empty probe = %d", code)
		}
	}
	for i := 0; i < 10; i++ {
		if code, _ := post("admin", "wrong"); code != 401 {
			t.Fatalf("failure %d = %d, want 401", i, code)
		}
	}
	code, header := post("admin", "correct horse")
	if code != 429 || header.Get("Retry-After") == "" {
		t.Fatalf("locked correct-password = %d retry-after=%q, want 429", code, header.Get("Retry-After"))
	}
	// A different username from the same IP is not locked
	// (unknown user still 401, not 429).
	if code, _ := post("someoneelse", "wrong"); code != 401 {
		t.Fatalf("other user = %d, want 401", code)
	}
	_ = mediaserver.ItemMovie
}
