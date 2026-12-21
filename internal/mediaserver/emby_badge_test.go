package mediaserver

import (
	"net/http/httptest"
	"testing"
)

// Players draw the poster episode badge from
// UserData.UnplayedItemCount. The user wants the badge to be
// the TOTAL episode count (2026-12-19: 《沉默的荣耀》
// read 24 unwatched, actual 39), so every unplayed-count
// field carries EpisodeCount; Played/PlayedPercentage
// still reflect the real unwatched count. RecursiveItemCount
// is the episode (leaf) count alone — adding seasons
// inflated the badge （猎魔人 36 vs 32集）.
// ChildCount/SeasonCount are seasons.
func TestItemDTOEpisodeBadgeFields(t *testing.T) {
	s := &Service{}
	r := httptest.NewRequest("GET", "/emby/Users/u/Items", nil)
	series := &Item{ID: 1, Type: ItemSeries, Name: "S", ChildCount: 2,
		EpisodeCount: 23, UnplayedCount: 20}
	dto := s.itemDTO(r, series, "sid")
	if dto["ChildCount"] != 2 || dto["SeasonCount"] != 2 ||
		dto["RecursiveItemCount"] != 23 ||
		dto["RecursiveUnplayedItemCount"] != 23 || dto["EpisodeCount"] != 23 ||
		dto["UnplayedItemCount"] != 23 {
		t.Fatalf("series badge fields: %v", dto)
	}
	ud, _ := dto["UserData"].(map[string]any)
	if ud["UnplayedItemCount"] != 23 || ud["Played"] != false {
		t.Fatalf("series userdata: %v", ud)
	}
	season := &Item{ID: 2, Type: ItemSeason, Name: "Season 1", ChildCount: 10,
		EpisodeCount: 10, UnplayedCount: 0, SeasonNo: 1}
	dto = s.itemDTO(r, season, "sid")
	ud, _ = dto["UserData"].(map[string]any)
	if dto["RecursiveItemCount"] != 10 || dto["RecursiveUnplayedItemCount"] != 10 || ud["UnplayedItemCount"] != 10 ||
		ud["Played"] != true {
		t.Fatalf("season badge fields: %v / %v", dto, ud)
	}
	movie := &Item{ID: 3, Type: ItemMovie, Name: "M"}
	dto = s.itemDTO(r, movie, "sid")
	if _, ok := dto["RecursiveItemCount"]; ok {
		t.Fatalf("movie must not carry episode counts: %v", dto)
	}
}
