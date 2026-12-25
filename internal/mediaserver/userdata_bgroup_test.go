package mediaserver_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// B7 (2026-12-25): Emby POST /Users/{id}/Items/{itemId}/UserData
// previously 404'd, so clients could not sync watched/favorite/
// resume state. Absent fields must leave state untouched while
// explicit false/0 values apply.

func (f *fixture) postUserData(t *testing.T, itemID int64, body string) (int, map[string]any) {
	t.Helper()
	path := fmt.Sprintf("/Users/%d/Items/%d/UserData", f.userID, itemID)
	req, _ := http.NewRequest(http.MethodPost, f.admin.URL+path,
		strings.NewReader(body))
	req.Header.Set("X-Emby-Token", f.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	out := map[string]any{}
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &out)
	}
	return resp.StatusCode, out
}

type userDataState struct {
	played     bool
	favorite   bool
	position   int64
	playCount  int
	lastPlayed *time.Time
	favoriteAt *time.Time
}

func readUserDataState(t *testing.T, f *fixture, itemID int64) userDataState {
	t.Helper()
	var st userDataState
	err := f.store.Pool().QueryRow(context.Background(), `
SELECT played, favorite, position_ticks, play_count,
       last_played_at, favorite_at
FROM play_states WHERE user_id=$1 AND item_id=$2`,
		f.userID, itemID).Scan(&st.played, &st.favorite, &st.position,
		&st.playCount, &st.lastPlayed, &st.favoriteAt)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func TestEmbyUpdateUserDataSync(t *testing.T) {
	f := newFixture(t)
	last := "2026-12-24T10:20:30Z"
	code, dto := f.postUserData(t, f.movie.ID, fmt.Sprintf(`{
		"Played": true,
		"IsFavorite": true,
		"PlaybackPositionTicks": 123456,
		"PlayCount": 3,
		"LastPlayedDate": %q
	}`, last))
	if code != 200 {
		t.Fatalf("UserData POST = %d %v", code, dto)
	}
	if dto["Played"] != true || dto["IsFavorite"] != true ||
		dto["PlaybackPositionTicks"] != float64(123456) ||
		dto["PlayCount"] != float64(3) {
		t.Fatalf("UserData DTO = %v", dto)
	}
	st := readUserDataState(t, f, f.movie.ID)
	wantLast, _ := time.Parse(time.RFC3339, last)
	if !st.played || !st.favorite || st.position != 123456 ||
		st.playCount != 3 || st.lastPlayed == nil ||
		!st.lastPlayed.Equal(wantLast) || st.favoriteAt == nil {
		t.Fatalf("stored UserData = %+v", st)
	}
	firstFavoriteAt := *st.favoriteAt

	// Absent fields leave everything alone; re-starring keeps
	// the original favorite_at.
	code, _ = f.postUserData(t, f.movie.ID, `{"IsFavorite":true}`)
	if code != 200 {
		t.Fatalf("absent-field UserData = %d", code)
	}
	st = readUserDataState(t, f, f.movie.ID)
	if !st.played || st.position != 123456 || st.playCount != 3 ||
		st.favoriteAt == nil || !st.favoriteAt.Equal(firstFavoriteAt) {
		t.Fatalf("absent fields changed state: %+v", st)
	}

	// Explicit false/0 apply, and unstar clears favorite_at.
	code, dto = f.postUserData(t, f.movie.ID, `{
		"Played": false,
		"IsFavorite": false,
		"PlaybackPositionTicks": 0,
		"PlayCount": 0
	}`)
	if code != 200 || dto["Played"] != false || dto["IsFavorite"] != false ||
		dto["PlaybackPositionTicks"] != float64(0) ||
		dto["PlayCount"] != float64(0) {
		t.Fatalf("explicit zero UserData = %d %v", code, dto)
	}
	st = readUserDataState(t, f, f.movie.ID)
	if st.played || st.favorite || st.position != 0 || st.playCount != 0 ||
		st.favoriteAt != nil {
		t.Fatalf("explicit zero state = %+v", st)
	}

	// Negative position/play count clamp to zero rather than
	// corrupting resume state.
	code, _ = f.postUserData(t, f.movie.ID,
		`{"PlaybackPositionTicks":-5,"PlayCount":-2}`)
	if code != 200 {
		t.Fatalf("negative UserData = %d", code)
	}
	st = readUserDataState(t, f, f.movie.ID)
	if st.position != 0 || st.playCount != 0 {
		t.Fatalf("negative values not clamped: %+v", st)
	}
}

func TestEmbyUpdateUserDataErrors(t *testing.T) {
	f := newFixture(t)
	if code, _ := f.postUserData(t, 999999999, `{"Played":true}`); code != 404 {
		t.Fatalf("unknown item UserData = %d, want 404", code)
	}
	if code, _ := f.postUserData(t, f.movie.ID, `{`); code != 400 {
		t.Fatalf("invalid JSON UserData = %d, want 400", code)
	}
	if code, _ := f.postUserData(t, f.movie.ID,
		`{"LastPlayedDate":"yesterday"}`); code != 400 {
		t.Fatalf("invalid LastPlayedDate = %d, want 400", code)
	}
}
