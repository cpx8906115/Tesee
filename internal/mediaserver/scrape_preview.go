package mediaserver

// Scrape preview + optimistic-lock apply (P0 B3).
//
//	POST /api/media/items/{id}/scrape/preview {tmdb_id?, media_type?}
//	POST /api/media/items/{id}/scrape/manual  {tmdb_id, media_type,
//	                                          expected_tmdb_id?,
//	                                          expected_updated_at?}
//	POST /api/media/items/{id}/scrape         {expected_tmdb_id?,
//	                                          expected_updated_at?}
//
// Preview is read-only: it fetches the candidate's TMDB details
// and diffs them against the stored row field by field, so the
// operator sees exactly what applying would overwrite/clear
// before committing. It returns an `expected` token (the
// target's tmdb_id + updated_at at preview time); apply carries
// it back and refuses with 409 when the row changed in between
// (another scrape, a merge, a second operator tab) instead of
// silently overwriting the newer state with a stale decision.
// Omitting expected keeps the old unconditional behaviour for
// existing clients.

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// errScrapeConflict marks an optimistic-lock mismatch (409).
var errScrapeConflict = errors.New("scrape conflict: item changed since preview")

// scrapeExpected is the optimistic-lock token from a preview.
type scrapeExpected struct {
	TmdbID    int64  `json:"tmdb_id"`
	UpdatedAt string `json:"updated_at"`
}

func expectedOf(target *Item) scrapeExpected {
	return scrapeExpected{
		TmdbID:    target.TmdbID,
		UpdatedAt: target.UpdatedAt.UTC().Format(time.RFC3339Nano),
	}
}

// checkExpected compares a token against a row snapshot. Zero
// token fields mean "not provided" and skip that half; a
// provided-but-unparseable timestamp is a caller error, never a
// silent pass.
func checkExpected(target *Item, exp *scrapeExpected) error {
	if exp == nil {
		return nil
	}
	if exp.TmdbID != 0 && exp.TmdbID != target.TmdbID {
		return fmt.Errorf("%w：条目 TMDB 已从 %d 变为 %d，请重新预览",
			errScrapeConflict, exp.TmdbID, target.TmdbID)
	}
	if strings.TrimSpace(exp.UpdatedAt) != "" {
		at, err := time.Parse(time.RFC3339Nano, exp.UpdatedAt)
		if err != nil {
			return manualBadRequest("expected_updated_at 格式无效")
		}
		// timestamptz stores microseconds; compare at that
		// precision so a round-tripped token always matches.
		if !at.UTC().Truncate(time.Microsecond).
			Equal(target.UpdatedAt.UTC().Truncate(time.Microsecond)) {
			return fmt.Errorf("%w：条目在预览后已被修改，请重新预览",
				errScrapeConflict)
		}
	}
	return nil
}

// scrapeDiffField is one old→new row of the preview diff.
type scrapeDiffField struct {
	Field   string `json:"field"`
	Label   string `json:"label"`
	Old     string `json:"old"`
	New     string `json:"new"`
	Changed bool   `json:"changed"`
}

type scrapePreviewResponse struct {
	ItemID     int64             `json:"item_id"`
	TargetID   int64             `json:"target_id"`
	TargetType string            `json:"target_type"`
	MediaType  string            `json:"media_type"`
	Current    map[string]any    `json:"current"`
	Candidate  map[string]any    `json:"candidate"`
	Diff       []scrapeDiffField `json:"diff"`
	Changed    int               `json:"changed_fields"`
	Expected   scrapeExpected    `json:"expected"`
	Warnings   []string          `json:"warnings"`
	ReadOnly   bool              `json:"read_only"`
}

// manualMetaName is the name applyManualMeta would store for a
// candidate (shared so preview cannot promise a different name
// than apply writes).
func manualMetaName(target *Item, m *TMDBMeta) string {
	name := strings.TrimSpace(m.Title)
	if _, generic := genericSeasonNo(name); generic {
		name = ""
	}
	if name == "" {
		name = scrapeIdentityOf(target).searchName
		if name == "" {
			name = target.Name
		}
	}
	return name
}

func scrapeDiff(target *Item, m *TMDBMeta) []scrapeDiffField {
	runtimeMin := 0
	if target.RuntimeTicks > 0 {
		runtimeMin = int(target.RuntimeTicks / runtimeTicksPerMinute)
	}
	// Mirror applyManualMeta's runtime rule so the diff is honest:
	// candidate wins; series clears when candidate has none;
	// movie keeps its probed runtime.
	newRuntime := runtimeMin
	if m.RuntimeMin > 0 {
		newRuntime = m.RuntimeMin
	} else if target.Type == ItemSeries {
		newRuntime = 0
	}
	join := func(xs []string) string { return strings.Join(xs, "、") }
	fields := []scrapeDiffField{
		{"tmdb_id", "TMDB 编号", strconv.FormatInt(target.TmdbID, 10),
			strconv.FormatInt(m.TmdbID, 10), false},
		{"name", "标题", target.Name, manualMetaName(target, m), false},
		{"year", "年份", intOrEmpty(target.Year), intOrEmpty(m.Year), false},
		{"rating", "评分", floatOrEmpty(target.CommunityRating),
			floatOrEmpty(m.Rating), false},
		{"overview", "简介", truncateRunes(target.Overview, 120),
			truncateRunes(m.Overview, 120), false},
		{"poster_path", "海报", target.PosterPath, m.PosterPath, false},
		{"backdrop_path", "背景图", target.BackdropPath, m.BackdropPath, false},
		{"genres", "类型", join(target.Genres), join(m.Genres), false},
		{"countries", "出品国家/地区", join(target.Countries),
			join(m.OriginCountry), false},
		{"runtime_min", "时长（分钟）", intOrEmpty(runtimeMin),
			intOrEmpty(newRuntime), false},
		{"collection", "合集", target.TmdbCollectionName, m.CollectionName, false},
	}
	for i := range fields {
		fields[i].Changed = fields[i].Old != fields[i].New
	}
	return fields
}

func intOrEmpty(v int) string {
	if v == 0 {
		return ""
	}
	return strconv.Itoa(v)
}

func floatOrEmpty(v float64) string {
	if v == 0 {
		return ""
	}
	return strconv.FormatFloat(v, 'f', 1, 64)
}

func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}

// PreviewManualScrape diffs a candidate (or, with tmdbID=0, the
// item's current identity — the 重刮预览 case) against the stored
// row without writing anything.
func (s *Service) PreviewManualScrape(ctx context.Context, id, tmdbID int64, mediaType string) (*scrapePreviewResponse, error) {
	target, err := s.manualScrapeTarget(ctx, id)
	if err != nil {
		return nil, err
	}
	mediaType = strings.TrimSpace(mediaType)
	if mediaType == "" {
		mediaType = manualMediaTypeOf(target.Type)
	}
	if mediaType != "movie" && mediaType != "tv" {
		return nil, manualBadRequest("media_type 只能是 movie 或 tv")
	}
	if want := manualMediaTypeOf(target.Type); mediaType != want {
		kind := map[string]string{"movie": "电影", "tv": "电视剧"}
		return nil, manualBadRequest(
			"条目是%s，不能应用%s条目；请切换到%s后重新选择",
			kind[want], kind[mediaType], kind[want])
	}
	if tmdbID <= 0 {
		tmdbID = target.TmdbID
		if tmdbID <= 0 {
			tmdbID = target.TmdbHint
		}
	}
	if tmdbID <= 0 {
		return nil, manualBadRequest("条目尚无 TMDB 身份，请先在手动刮削中选择候选再预览")
	}
	client := s.tmdbFromSettings(ctx)
	if client == nil {
		return nil, fmt.Errorf("TMDB 未配置（缺少 API Key），无法预览")
	}
	meta, err := client.Details(ctx, mediaType, tmdbID)
	if err != nil {
		return nil, fmt.Errorf("TMDB 详情获取失败：%w", err)
	}
	if meta.TmdbID <= 0 {
		meta.TmdbID = tmdbID
	}
	diff := scrapeDiff(target, meta)
	changed := 0
	for _, f := range diff {
		if f.Changed {
			changed++
		}
	}
	warnings := []string{}
	if meta.TmdbID == target.TmdbID {
		warnings = append(warnings, "候选与当前身份相同：应用将刷新元数据并锁定字段（手动应用）")
	} else {
		warnings = append(warnings, "身份将变更：旧演职员将被清除，自动刮削不再改动锁定字段")
	}
	if target.Type == ItemSeries {
		warnings = append(warnings, "剧集应用会同步到同组外壳及全部季/集行")
	}
	if len(target.LockedFields) > 0 {
		warnings = append(warnings, "当前已有锁定字段："+strings.Join(target.LockedFields, "、"))
	}
	return &scrapePreviewResponse{
		ItemID: id, TargetID: target.ID, TargetType: target.Type,
		MediaType: mediaType,
		Current: map[string]any{
			"tmdb_id": target.TmdbID, "name": target.Name,
			"year": target.Year, "rating": target.CommunityRating,
			"scrape_status": target.ScrapeStatus,
			"updated_at":    target.UpdatedAt.UTC().Format(time.RFC3339Nano),
		},
		Candidate: map[string]any{
			"tmdb_id": meta.TmdbID, "name": manualMetaName(target, meta),
			"original_name": meta.OriginalName, "year": meta.Year,
			"rating": meta.Rating, "overview": meta.Overview,
			"poster_path": meta.PosterPath,
		},
		Diff: diff, Changed: changed,
		Expected: expectedOf(target), Warnings: warnings,
		ReadOnly: true,
	}, nil
}

// checkScrapeExpected resolves id to its scrape target and
// verifies the token (auto-rescrape path; manual apply checks
// again inside its transaction).
func (s *Service) checkScrapeExpected(ctx context.Context, id int64, exp *scrapeExpected) error {
	if exp == nil || (exp.TmdbID == 0 && strings.TrimSpace(exp.UpdatedAt) == "") {
		return nil
	}
	target, err := s.manualScrapeTarget(ctx, id)
	if err != nil {
		return err
	}
	return checkExpected(target, exp)
}
