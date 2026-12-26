package mediaserver

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"time"
)

// Keyset (cursor) pagination for sequential deep paging.
//
// OFFSET paging costs O(offset) discarded index entries per page
// and shifts under concurrent inserts (poster wall scrolling
// while a scan adds items repeats/skips rows). A cursor encodes
// the sort key of the last row of a page; the next page seeks
// directly past it. The Emby wire protocol has no cursor
// (StartIndex/Limit only), so Emby keeps OFFSET semantics; the
// web poster wall / dashboard infinite scroll use cursors via
// the admin items API (cursor in, next_cursor out).
//
// The cursor is opaque to clients but not signed: it only
// carries sort-key values the client already saw in the page.
// A malformed or sort-mismatched cursor is an error, never a
// silent restart from page one (that would duplicate the wall).
type listCursor struct {
	Sort       string  `json:"s"`
	ID         int64   `json:"id"`
	AddedMicro int64   `json:"a,omitempty"`
	Name       string  `json:"n,omitempty"`
	Year       int     `json:"y,omitempty"`
	Rating     float64 `json:"r,omitempty"`
	Season     int     `json:"se,omitempty"`
	Episode    int     `json:"ep,omitempty"`
	// LastPlayedMicro is nil when the row had no play state
	// (played_desc NULLS LAST tail).
	LastPlayedMicro *int64 `json:"lp,omitempty"`
}

func normalizeSort(sort string) string {
	switch sort {
	case "added_asc", "name", "year_desc", "rating_desc", "played_desc", "episode":
		return sort
	default:
		return "added_desc"
	}
}

// cursorSortSupported reports whether keysetCond can page the
// sort exactly. Emby-only sorts (random, playcount, ascending
// variants…) page by OFFSET; a cursor with one of those must
// error instead of silently keyset-paging by added_desc.
func cursorSortSupported(sort string) bool {
	switch sort {
	case "", "added_desc", "added_asc", "name", "year_desc",
		"rating_desc", "played_desc", "episode":
		return true
	}
	return false
}

// CursorFor builds the next-page cursor from a page's last item.
func CursorFor(sort string, it *Item) string {
	c := listCursor{
		Sort: normalizeSort(sort), ID: it.ID,
		AddedMicro: it.AddedAt.UnixMicro(), Name: it.Name,
		Year: it.Year, Rating: it.CommunityRating,
		Season: it.SeasonNo, Episode: it.EpisodeNo,
	}
	if it.LastPlayedAt != nil {
		v := it.LastPlayedAt.UnixMicro()
		c.LastPlayedMicro = &v
	}
	raw, err := json.Marshal(c)
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

func decodeCursor(raw, sort string) (*listCursor, error) {
	data, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid cursor")
	}
	var c listCursor
	// ID is negative for a collapsed BoxSet shelf card
	// (-collection id, collapse.go); zero is never valid.
	if err := json.Unmarshal(data, &c); err != nil || c.ID == 0 {
		return nil, fmt.Errorf("invalid cursor")
	}
	if c.Sort != normalizeSort(sort) {
		return nil, fmt.Errorf("cursor sort mismatch")
	}
	return &c, nil
}

// keysetCond renders the "strictly after cursor" predicate for
// sort, appending its arguments via add (which returns the
// placeholder). Every order ends in the unique i.id tiebreaker,
// so the predicate is exact: no repeats, no skips.
func (c *listCursor) keysetCond(sort string, add func(v any) string) string {
	added := time.UnixMicro(c.AddedMicro).UTC()
	switch normalizeSort(sort) {
	case "added_asc":
		return fmt.Sprintf("(i.added_at, i.id) > (%s, %s)", add(added), add(c.ID))
	case "name":
		return fmt.Sprintf("(lower(i.name), i.id) > (lower(%s), %s)", add(c.Name), add(c.ID))
	case "year_desc":
		return fmt.Sprintf("(i.year < %s OR (i.year = %s AND (lower(i.name), i.id) > (lower(%s), %s)))",
			add(c.Year), add(c.Year), add(c.Name), add(c.ID))
	case "rating_desc":
		return fmt.Sprintf("(i.community_rating, i.added_at, i.id) < (%s, %s, %s)",
			add(c.Rating), add(added), add(c.ID))
	case "episode":
		return fmt.Sprintf("(i.season_no, i.episode_no, i.id) > (%s, %s, %s)",
			add(c.Season), add(c.Episode), add(c.ID))
	case "played_desc":
		if c.LastPlayedMicro == nil {
			return fmt.Sprintf("(ps.last_played_at IS NULL AND (i.added_at, i.id) < (%s, %s))",
				add(added), add(c.ID))
		}
		lp := time.UnixMicro(*c.LastPlayedMicro).UTC()
		return fmt.Sprintf("(ps.last_played_at < %s OR ps.last_played_at IS NULL OR "+
			"(ps.last_played_at = %s AND (i.added_at, i.id) < (%s, %s)))",
			add(lp), add(lp), add(added), add(c.ID))
	default: // added_desc
		return fmt.Sprintf("(i.added_at, i.id) < (%s, %s)", add(added), add(c.ID))
	}
}
