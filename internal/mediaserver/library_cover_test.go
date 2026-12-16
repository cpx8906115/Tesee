package mediaserver

import (
	"net/http/httptest"
	"testing"
	"time"
)

// Continue-watching landscape cards need a Thumb tag; library
// mosaic tags must be stable within a day.
func TestItemDTOThumbTagAndCoverTag(t *testing.T) {
	s := &Service{}
	r := httptest.NewRequest("GET", "/emby/Users/u/Items/Resume", nil)
	ep := &Item{ID: 9, Type: ItemEpisode, Name: "E113",
		PosterPath: "/poster.jpg", BackdropPath: "/back.jpg",
		UpdatedAt: time.Unix(1700000000, 0)}
	dto := s.itemDTO(r, ep, "sid")
	tags, _ := dto["ImageTags"].(map[string]any)
	if tags["Primary"] == nil || tags["Thumb"] == nil ||
		tags["Primary"] == tags["Thumb"] {
		t.Fatalf("episode image tags: %v", tags)
	}
	if dto["BackdropImageTags"] == nil {
		t.Fatalf("episode backdrop tags missing: %v", dto)
	}
	picks := []libraryCoverPick{{ID: 1, Backdrop: "/a.jpg"},
		{ID: 2, Poster: "/b.jpg"}}
	if libraryCoverTag(3, picks) != libraryCoverTag(3, picks) ||
		libraryCoverTag(3, picks) == libraryCoverTag(4, picks) {
		t.Fatal("library cover tag unstable or not per-library")
	}
}
