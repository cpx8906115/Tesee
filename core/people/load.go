package people

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Batch loaders + person row/DTO, extracted with the rest of this
// package from mediaserver/people.go. They take the pool and plain
// item refs instead of each app's Service/Item types; the SQL and
// error-swallowing behaviour are unchanged (a DTO without People
// beats a 500 on the poster wall).

// ItemRef is the item identity the loaders need. Type carries the
// mediaserver Item* values ("movie"/"series"/"season"/"episode");
// Playable mirrors Item.Playable for the stream loader.
type ItemRef struct {
	ID       int64
	ParentID int64
	SeriesID int64
	Type     string
	Playable bool
}

// CreditsForItems batch-loads credits for refs, aligned by index
// (nil where an item has none), with season/episode inheritance
// from the series (Tesee's effective-people rule): candidate
// owners per item, nearest first — itself, parent, series — and
// the nearest owner with credits wins.
func CreditsForItems(ctx context.Context, pool *pgxpool.Pool, refs []ItemRef) [][]PersonCredit {
	out := make([][]PersonCredit, len(refs))
	candidates := make([][]int64, len(refs))
	ownerSet := map[int64]bool{}
	for i, ref := range refs {
		switch ref.Type {
		case "movie", "series", "season", "episode":
		default:
			continue
		}
		seen := map[int64]bool{}
		for _, id := range []int64{ref.ID, ref.ParentID, ref.SeriesID} {
			if id > 0 && !seen[id] {
				seen[id] = true
				candidates[i] = append(candidates[i], id)
				ownerSet[id] = true
			}
		}
	}
	if len(ownerSet) == 0 {
		return out
	}
	owners := make([]int64, 0, len(ownerSet))
	for id := range ownerSet {
		owners = append(owners, id)
	}
	rows, err := pool.Query(ctx, `
SELECT l.item_id, p.id, p.tmdb_id, p.name, l.role, l.kind,
       p.poster_path, l.sort_order, p.updated_at
FROM item_people l JOIN people p ON p.id=l.person_id
WHERE l.item_id = ANY($1)
ORDER BY l.item_id, l.sort_order, l.kind, p.name`, owners)
	if err != nil {
		slog.Default().Warn("credits load failed", "err", err)
		return out
	}
	defer rows.Close()
	byOwner := map[int64][]PersonCredit{}
	for rows.Next() {
		var owner int64
		var c PersonCredit
		if err := rows.Scan(&owner, &c.PersonID, &c.TmdbID, &c.Name,
			&c.Role, &c.Kind, &c.PosterPath, &c.SortOrder,
			&c.UpdatedAt); err != nil {
			slog.Default().Warn("credit scan failed", "err", err)
			return out
		}
		byOwner[owner] = append(byOwner[owner], c)
	}
	if err := rows.Err(); err != nil {
		slog.Default().Warn("credits load incomplete", "err", err)
		return out
	}
	for _, credits := range byOwner {
		for i := range credits {
			credits[i].PosterURL = fmt.Sprintf("/api/people/%d/poster?w=185", credits[i].PersonID)
		}
	}
	for i := range refs {
		for _, owner := range candidates[i] {
			if credits := byOwner[owner]; len(credits) > 0 {
				out[i] = credits
				break
			}
		}
	}
	return out
}

// StreamsForItems batch-loads probed streams + external subtitles
// for the playable refs, aligned by index (nil where absent).
// The two queries fail independently, as before.
func StreamsForItems(ctx context.Context, pool *pgxpool.Pool, refs []ItemRef) ([]*MediaStreamInfo, [][]ExternalSubtitle) {
	infos := make([]*MediaStreamInfo, len(refs))
	subs := make([][]ExternalSubtitle, len(refs))
	ids := make([]int64, 0, len(refs))
	for _, ref := range refs {
		if ref.Playable {
			ids = append(ids, ref.ID)
		}
	}
	if len(ids) == 0 {
		return infos, subs
	}
	if rows, err := pool.Query(ctx, `
SELECT item_id, streams, COALESCE(size_bytes,0), container,
       COALESCE(bitrate,0), source
FROM media_streams WHERE item_id = ANY($1)`, ids); err == nil {
		byItem := map[int64]*MediaStreamInfo{}
		for rows.Next() {
			var itemID int64
			var raw []byte
			info := &MediaStreamInfo{}
			if err := rows.Scan(&itemID, &raw, &info.SizeBytes,
				&info.Container, &info.Bitrate, &info.Source); err != nil {
				slog.Default().Warn("media stream scan failed", "err", err)
				break
			}
			_ = json.Unmarshal(raw, &info.Streams)
			byItem[itemID] = info
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			slog.Default().Warn("media streams load incomplete", "err", err)
		}
		for i, ref := range refs {
			if info, ok := byItem[ref.ID]; ok {
				infos[i] = info
			}
		}
	}
	if rows, err := pool.Query(ctx, `
SELECT id, item_id, path, language, codec, index_no
FROM item_subtitles WHERE item_id = ANY($1)
ORDER BY item_id, index_no, id`, ids); err == nil {
		byItem := map[int64][]ExternalSubtitle{}
		for rows.Next() {
			var itemID int64
			var sub ExternalSubtitle
			if err := rows.Scan(&sub.ID, &itemID, &sub.Path,
				&sub.Language, &sub.Codec, &sub.IndexNo); err != nil {
				slog.Default().Warn("subtitle scan failed", "err", err)
				break
			}
			byItem[itemID] = append(byItem[itemID], sub)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			slog.Default().Warn("item subtitles load incomplete", "err", err)
		}
		for i, ref := range refs {
			if s, ok := byItem[ref.ID]; ok {
				subs[i] = s
			}
		}
	}
	return infos, subs
}

// PersonRow is one people row (Persons endpoints).
type PersonRow struct {
	ID         int64
	TmdbID     int64
	Name       string
	Overview   string
	PosterPath string
	UpdatedAt  time.Time
}

// GetPerson loads one person by id.
func GetPerson(ctx context.Context, pool *pgxpool.Pool, id int64) (*PersonRow, error) {
	var p PersonRow
	err := pool.QueryRow(ctx, `
SELECT id, tmdb_id, name, overview, poster_path, updated_at
FROM people WHERE id=$1`, id).Scan(&p.ID, &p.TmdbID, &p.Name,
		&p.Overview, &p.PosterPath, &p.UpdatedAt)
	return &p, err
}

// PersonDTO renders a person as an Emby Person item. userData is
// the caller's empty-UserData map (emby.go's emptyUserData).
func PersonDTO(p *PersonRow, sid string, userData map[string]any) map[string]any {
	dto := map[string]any{
		"Name": p.Name, "ServerId": sid, "Id": ViewID(p.ID),
		"Type": "Person", "IsFolder": false,
		"ImageTags": map[string]any{}, "UserData": userData,
	}
	if p.Overview != "" {
		dto["Overview"] = p.Overview
	}
	if p.TmdbID > 0 {
		dto["ProviderIds"] = map[string]any{
			"Tmdb": strconv.FormatInt(p.TmdbID, 10)}
	}
	if p.PosterPath != "" {
		dto["ImageTags"] = map[string]any{
			"Primary": Tag(p.PosterPath, p.UpdatedAt)}
	}
	return dto
}
