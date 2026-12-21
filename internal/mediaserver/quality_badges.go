package mediaserver

// Poster quality badges （海报规格标徽， FBZ A3, 2026-12-20):
// 4K/1080p/720p, HDR/杜比视界， DD/DD+/DTS/TrueHD/Atmos,
// derived read-only from the imported media_streams probe
// cache. The playback path never probes (no ffprobe in
// Tesea — see core/playback stats.go audit note); an item
// without stream data falls back to filename tokens
// (2160p/HDR/DDP5.1… in path/source_path). The badge itself
// does not distinguish the source. Badges coexist with the
// episode-count badge: EpisodeCount semantics are untouched,
// and the Emby DTO does not carry quality_badges (players
// render their own stream labels).
//
// Fixed order: resolution, HDR/杜比视界， audio codec, Atmos.
// At most 4, deduplicated by construction.

import (
	"context"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
)

// AttachQualityBadges fills QualityBadges on items in place,
// batch-loaded (no N+1): one query for movie/episode/video
// items' own stream rows, one DISTINCT ON query for series
// (representative = latest probed episode's stream row, so a
// series badge reflects a real episode, not the series shell
// which has no stream row). Path/source_path are read from
// the DB in the same queries, so callers may attach before or
// after SlimListItems clears the DTO paths. Best-effort: a
// query failure leaves badges empty and never fails the list.
func (s *Service) AttachQualityBadges(ctx context.Context, items []Item) {
	if len(items) == 0 || s.pool == nil {
		return
	}
	var directIDs, seriesIDs []int64
	for i := range items {
		switch items[i].Type {
		case ItemMovie, ItemEpisode, ItemVideo:
			directIDs = append(directIDs, items[i].ID)
		case ItemSeries:
			seriesIDs = append(seriesIDs, items[i].ID)
		}
	}
	byID := map[int64][]string{}
	if len(directIDs) > 0 {
		rows, err := s.pool.Query(ctx, `
SELECT i.id, i.path, COALESCE(i.source_path,''), ms.streams
FROM items i
LEFT JOIN media_streams ms ON ms.item_id = i.id
WHERE i.id = ANY($1)`, directIDs)
		if err != nil {
			s.log.Warn("quality badges direct query failed", "err", err)
		} else {
			for rows.Next() {
				var id int64
				var path, sourcePath string
				var raw []byte
				if err := rows.Scan(&id, &path, &sourcePath, &raw); err != nil {
					s.log.Warn("quality badges scan failed", "err", err)
					break
				}
				byID[id] = qualityBadges(raw, path, sourcePath)
			}
			s.logRowsClose("quality badges direct", rows)
		}
	}
	if len(seriesIDs) > 0 {
		// Representative episode per series: prefer an episode
		// with a probed stream row (latest probed_at), else the
		// newest episode for the filename fallback.
		rows, err := s.pool.Query(ctx, `
SELECT DISTINCT ON (e.series_id) e.series_id, e.path,
       COALESCE(e.source_path,''), ms.streams
FROM items e
LEFT JOIN media_streams ms ON ms.item_id = e.id
WHERE e.series_id = ANY($1) AND e.type = 'episode'
  AND e.missing_rounds = 0
ORDER BY e.series_id,
  (ms.probed_at IS NOT NULL AND ms.streams <> '[]'::jsonb) DESC,
  ms.probed_at DESC NULLS LAST, e.id DESC`, seriesIDs)
		if err != nil {
			s.log.Warn("quality badges series query failed", "err", err)
		} else {
			for rows.Next() {
				var id int64
				var path, sourcePath string
				var raw []byte
				if err := rows.Scan(&id, &path, &sourcePath, &raw); err != nil {
					s.log.Warn("quality badges scan failed", "err", err)
					break
				}
				byID[id] = qualityBadges(raw, path, sourcePath)
			}
			s.logRowsClose("quality badges series", rows)
		}
	}
	for i := range items {
		if badges, ok := byID[items[i].ID]; ok && len(badges) > 0 {
			items[i].QualityBadges = badges
		}
	}
}

// qualityBadges derives badges from one media_streams row
// (Emby-DTO-shaped JSON array), falling back to filename
// tokens when the stream row is absent/empty or yields no
// badge at all (e.g. an uninformative 480p/AAC row whose
// filename still says 1080p — the filename is the only
// signal left; a stream row that does yield badges always
// wins over the filename).
func qualityBadges(rawStreams []byte, paths ...string) []string {
	if len(rawStreams) > 0 {
		var streams []map[string]any
		if err := json.Unmarshal(rawStreams, &streams); err == nil {
			if badges := qualityBadgesFromStreams(streams); len(badges) > 0 {
				return badges
			}
		}
	}
	for _, p := range paths {
		if badges := qualityBadgesFromName(p); len(badges) > 0 {
			return badges
		}
	}
	return nil
}

// qualityBadgesFromStreams is the pure stream-row parser
// (table-tested). Resolution takes the best video stream;
// width counts alongside height so a cropped 1920x800 movie
// badges 1080p, not 720p. Audio takes one codec badge: the
// Atmos track's codec when an Atmos track exists (so
// "DD+ Atmos" never pairs Atmos with a commentary DTS
// track), else the best codec by TrueHD > DTS > DD+ > DD.
func qualityBadgesFromStreams(streams []map[string]any) []string {
	var maxW, maxH int
	dolbyVision, hdr := false, false
	atmos := false
	atmosCodec, bestCodec := "", ""
	for _, st := range streams {
		typ := strings.ToLower(streamString(st, "Type"))
		codec := strings.ToLower(streamString(st, "Codec"))
		// DisplayTitle/Profile carry "Dolby Vision", "HDR10+",
		// "Atmos" on rows whose VideoRange/Codec alone don't.
		label := strings.ToLower(streamString(st, "DisplayTitle") +
			" " + streamString(st, "Profile") +
			" " + streamString(st, "Title"))
		switch typ {
		case "video":
			if w := streamInt(st, "Width"); w > maxW {
				maxW = w
			}
			if h := streamInt(st, "Height"); h > maxH {
				maxH = h
			}
			rangeText := strings.ToLower(streamString(st, "VideoRange") +
				" " + streamString(st, "VideoRangeType") + " " + label)
			if strings.Contains(rangeText, "dolby") ||
				strings.Contains(rangeText, "dovi") {
				dolbyVision = true
			} else if strings.Contains(rangeText, "hdr") ||
				strings.Contains(rangeText, "hlg") {
				hdr = true
			}
		case "audio":
			badge := audioCodecBadge(codec)
			if strings.Contains(label, "atmos") ||
				strings.Contains(codec, "atmos") {
				atmos = true
				if badge != "" && atmosCodec == "" {
					atmosCodec = badge
				}
			}
			if audioBadgeRank(badge) > audioBadgeRank(bestCodec) {
				bestCodec = badge
			}
		}
	}
	var badges []string
	switch {
	case maxH >= 2000 || maxW >= 3800:
		badges = append(badges, "4K")
	case maxH >= 1000 || maxW >= 1900:
		badges = append(badges, "1080p")
	case maxH >= 700 || maxW >= 1200:
		badges = append(badges, "720p")
	}
	// Dolby Vision implies HDR; badge it alone instead of
	// spending two of the four slots on one fact.
	if dolbyVision {
		badges = append(badges, "杜比视界")
	} else if hdr {
		badges = append(badges, "HDR")
	}
	codec := bestCodec
	if atmosCodec != "" {
		codec = atmosCodec
	}
	if codec != "" {
		badges = append(badges, codec)
	}
	if atmos {
		badges = append(badges, "Atmos")
	}
	if len(badges) > 4 {
		badges = badges[:4]
	}
	return badges
}

func audioCodecBadge(codec string) string {
	switch {
	case strings.Contains(codec, "truehd"):
		return "TrueHD"
	case strings.Contains(codec, "dts") || codec == "dca":
		return "DTS"
	case codec == "eac3" || strings.Contains(codec, "e-ac-3"):
		return "DD+"
	case codec == "ac3" || strings.Contains(codec, "ac-3"):
		return "DD"
	}
	return ""
}

func audioBadgeRank(badge string) int {
	switch badge {
	case "TrueHD":
		return 4
	case "DTS":
		return 3
	case "DD+":
		return 2
	case "DD":
		return 1
	}
	return 0
}

// streamString/streamInt read Emby-DTO fields whose JSON
// types vary by importer (numbers as float64, occasionally
// strings).
func streamString(st map[string]any, key string) string {
	if v, ok := st[key].(string); ok {
		return v
	}
	return ""
}

func streamInt(st map[string]any, key string) int {
	switch v := st[key].(type) {
	case float64:
		return int(v)
	case json.Number:
		n, _ := v.Int64()
		return int(n)
	case string:
		n, _ := strconv.Atoi(strings.TrimSpace(v))
		return n
	}
	return 0
}

// Filename fallback tokens. Bounded by non-alphanumerics so
// a title containing e.g. "720" inside a longer number does
// not badge; DDP5.1/DDP5、DD+ are the common release tags.
var (
	reName4K    = regexp.MustCompile(`(?i)(^|[^a-z0-9])(2160p|3840x2160|4k|uhd)([^a-z0-9]|$)`)
	reName1080  = regexp.MustCompile(`(?i)(^|[^a-z0-9])(1080p|1920x1080)([^a-z0-9]|$)`)
	reName720   = regexp.MustCompile(`(?i)(^|[^a-z0-9])(720p|1280x720)([^a-z0-9]|$)`)
	reNameDV    = regexp.MustCompile(`(?i)(dolby[ ._-]?vision|(^|[^a-z0-9])dovi([^a-z0-9]|$))`)
	reNameHDR   = regexp.MustCompile(`(?i)(^|[^a-z0-9])(hdr10\+?|hdr|hlg)([^a-z0-9]|$)`)
	reNameAtmos = regexp.MustCompile(`(?i)atmos`)
	reNameTrue  = regexp.MustCompile(`(?i)true[ ._-]?hd`)
	reNameDTS   = regexp.MustCompile(`(?i)(^|[^a-z0-9])dts([^a-z0-9]|$)`)
	reNameDDP   = regexp.MustCompile(`(?i)(dd\+|ddp[0-9]|(^|[^a-z0-9])(ddp|eac3|e-ac-3)([^a-z0-9]|$))`)
	reNameDD    = regexp.MustCompile(`(?i)(^|[^a-z0-9])(ac3|ac-3|dd[0-9])([^a-z0-9]|$)`)
)

// qualityBadgesFromName is the pure filename fallback parser
// (table-tested). Same fixed order/cap as the stream parser.
func qualityBadgesFromName(name string) []string {
	if strings.TrimSpace(name) == "" {
		return nil
	}
	var badges []string
	switch {
	case reName4K.MatchString(name):
		badges = append(badges, "4K")
	case reName1080.MatchString(name):
		badges = append(badges, "1080p")
	case reName720.MatchString(name):
		badges = append(badges, "720p")
	}
	if reNameDV.MatchString(name) {
		badges = append(badges, "杜比视界")
	} else if reNameHDR.MatchString(name) {
		badges = append(badges, "HDR")
	}
	switch {
	case reNameTrue.MatchString(name):
		badges = append(badges, "TrueHD")
	case reNameDTS.MatchString(name):
		badges = append(badges, "DTS")
	case reNameDDP.MatchString(name):
		badges = append(badges, "DD+")
	case reNameDD.MatchString(name):
		badges = append(badges, "DD")
	}
	if reNameAtmos.MatchString(name) {
		badges = append(badges, "Atmos")
	}
	if len(badges) > 4 {
		badges = badges[:4]
	}
	return badges
}

// --- rule-library quality conditions (schema v35) --------------------
//
// resolutionCond/hdrCond render the RuleSpec resolution_min /
// hdr_only predicates for buildListQueries (alias i). A title
// matches when the item itself — or, for a series shell, any
// live episode of its merge group — carries a probed stream
// row meeting the bar OR a filename token saying so (the same
// two signals, in the same precedence spirit, as the poster
// badges above; a series shell has no stream row of its own,
// so without the episode branch 4K HDR影院 would never match
// a series). All interpolated values are compile-time
// constants chosen by the validated tier — no user input
// reaches the SQL text.

// qualityCandidateRows is the EXISTS skeleton both conditions
// share; inner is the per-candidate-row predicate over q
// (candidate item) and ms (its media_streams row, may be NULL).
//
// Two separate EXISTS branches, NOT one EXISTS with an OR:
// the OR form (q.id=i.id OR q is an episode of i's group)
// defeats every index on q, so the planner seq-scanned all
// ~55k items (regex + JSON stream probe per row) for every
// one of the ~14.6k movie/series titles — the 4K HDR template
// count alone ran >90s on FNAS (2026-12-21, rule-templates
// 31s/500 after the client's 30s abort) while the other six
// templates counted in 2-40ms. Split, the self branch is a PK
// probe and the episode branch rides idx_items_series.
func qualityCandidateRows(inner string) string {
	// Self branch restricts q to rule-eligible top-level
	// types (ruleItemTypes; i itself is one of them): the
	// planner hashes this EXISTS into a once-computed id set,
	// and without the type bound it probed all ~55k items
	// (seasons/episodes included) with temp spill.
	// Episode branch group lookup is a UNION, not an OR:
	// the OR form bitmap-scanned every series in the library
	// (~842 rows) per series title. UNION SELECT i.id covers
	// the tmdb_id=0 shell; with tmdb_id>0 i is already in
	// its own group, so the set is identical.
	return `(EXISTS (SELECT 1 FROM items q
		LEFT JOIN media_streams ms ON ms.item_id = q.id
		WHERE q.id = i.id AND q.missing_rounds = 0
		  AND q.type IN ('movie','series','video','album','audiobook')
		  AND (` + inner + `))
	OR (i.type = 'series' AND EXISTS (SELECT 1 FROM items q
		LEFT JOIN media_streams ms ON ms.item_id = q.id
		WHERE q.type = 'episode' AND q.missing_rounds = 0
		  AND q.series_id IN (
		    SELECT g.id FROM items g WHERE g.type = 'series'
		      AND i.tmdb_id > 0 AND g.library_id = i.library_id
		      AND g.tmdb_id = i.tmdb_id
		    UNION SELECT i.id)
		AND (` + inner + `))))`
}

// streamNumExpr reads a numeric stream field that importers
// stored as a JSON number or (occasionally) a numeric string.
func streamNumExpr(field string) string {
	return `(CASE
		WHEN jsonb_typeof(st->'` + field + `') = 'number'
		  THEN (st->>'` + field + `')::numeric
		WHEN st->>'` + field + `' ~ '^[0-9]+$'
		  THEN (st->>'` + field + `')::numeric
		ELSE 0 END)`
}

// resolutionTierTokens maps a height tier to the filename
// tokens that prove at least that tier (higher tiers included,
// bounded like the badge regexes so a longer number containing
// the token cannot match).
func resolutionTierTokens(min int) string {
	switch min {
	case 2160:
		return `(2160p|3840x2160|4k|uhd)`
	case 1440:
		return `(2160p|3840x2160|4k|uhd|1440p|2560x1440)`
	case 1080:
		return `(2160p|3840x2160|4k|uhd|1440p|2560x1440|1080p|1920x1080|fhd)`
	case 720:
		return `(2160p|3840x2160|4k|uhd|1440p|2560x1440|1080p|1920x1080|fhd|720p|1280x720)`
	default: // 480
		return `(2160p|3840x2160|4k|uhd|1440p|2560x1440|1080p|1920x1080|fhd|720p|1280x720|480p)`
	}
}

// resolutionTierWidth is the width that proves the tier for a
// cropped frame (1920x800 is a 1080p movie; same口径 as the
// badge thresholds).
func resolutionTierWidth(min int) int {
	switch min {
	case 2160:
		return 3800
	case 1440:
		return 2500
	case 1080:
		return 1900
	case 720:
		return 1200
	default:
		return 800
	}
}

func resolutionCond(min int) string {
	tok := `(^|[^a-z0-9])` + resolutionTierTokens(min) + `([^a-z0-9]|$)`
	// Path tokens first: cheaper than the JSON stream probe
	// and they settle a third of the library (FNAS 2026-12-21
	// probe: path regex ~0.30s vs stream probe ~0.45s over
	// 52k candidates); the OR short-circuits per row.
	inner := `q.path ~* '` + tok + `'
		OR q.source_path ~* '` + tok + `'
		OR EXISTS (SELECT 1 FROM jsonb_array_elements(
			CASE WHEN jsonb_typeof(ms.streams) = 'array'
			     THEN ms.streams ELSE '[]'::jsonb END) st
		WHERE lower(COALESCE(st->>'Type','')) = 'video'
		  AND (` + streamNumExpr("Height") + ` >= ` + strconv.Itoa(min) + `
		    OR ` + streamNumExpr("Width") + ` >= ` +
		strconv.Itoa(resolutionTierWidth(min)) + `))`
	return qualityCandidateRows(inner)
}

func hdrCond() string {
	tok := `(dolby[ ._-]?vision|(^|[^a-z0-9])(dovi|hdr10\+?|hdr|hlg)([^a-z0-9]|$))`
	inner := `q.path ~* '` + tok + `'
		OR q.source_path ~* '` + tok + `'
		OR EXISTS (SELECT 1 FROM jsonb_array_elements(
			CASE WHEN jsonb_typeof(ms.streams) = 'array'
			     THEN ms.streams ELSE '[]'::jsonb END) st
		WHERE lower(COALESCE(st->>'Type','')) = 'video'
		  AND lower(COALESCE(st->>'VideoRange','') || ' ' ||
		            COALESCE(st->>'VideoRangeType','') || ' ' ||
		            COALESCE(st->>'DisplayTitle','') || ' ' ||
		            COALESCE(st->>'Profile',''))
		      ~ '(dolby|dovi|hdr|hlg)')`
	return qualityCandidateRows(inner)
}

// AttachDetailExtras fills the detail-page extras on one item:
// Directors/Writers from its already-attached People credits
// (Creator counts as director for series), and VersionInfo
// from the probed stream row (representative episode for a
// series, same口径 as AttachQualityBadges) with filename-token
// fallback. Best-effort: failures leave fields empty.
func (s *Service) AttachDetailExtras(ctx context.Context, it *Item) {
	for _, p := range it.People {
		switch p.Kind {
		case "Director", "Creator":
			if p.Name != "" && !containsString(it.Directors, p.Name) {
				it.Directors = append(it.Directors, p.Name)
			}
		case "Writer":
			if p.Name != "" && !containsString(it.Writers, p.Name) {
				it.Writers = append(it.Writers, p.Name)
			}
		}
	}
	if s.pool == nil {
		return
	}
	var path, sourcePath, container string
	var raw []byte
	var sizeBytes *int64
	var err error
	if it.Type == ItemSeries {
		err = s.pool.QueryRow(ctx, `
SELECT e.path, COALESCE(e.source_path,''), ms.streams,
       ms.size_bytes, COALESCE(ms.container,'')
FROM items e
LEFT JOIN media_streams ms ON ms.item_id = e.id
WHERE e.series_id = $1 AND e.type = 'episode'
  AND e.missing_rounds = 0
ORDER BY (ms.probed_at IS NOT NULL AND ms.streams <> '[]'::jsonb) DESC,
  ms.probed_at DESC NULLS LAST, e.id DESC
LIMIT 1`, it.ID).Scan(&path, &sourcePath, &raw, &sizeBytes, &container)
	} else {
		err = s.pool.QueryRow(ctx, `
SELECT i.path, COALESCE(i.source_path,''), ms.streams,
       ms.size_bytes, COALESCE(ms.container,'')
FROM items i
LEFT JOIN media_streams ms ON ms.item_id = i.id
WHERE i.id = $1`, it.ID).Scan(&path, &sourcePath, &raw, &sizeBytes, &container)
	}
	if err != nil {
		// No episode/stream row: fall back to the item's own
		// path tokens below.
		path, sourcePath = it.Path, it.SourcePath
	}
	vi := versionInfoFromStreams(raw)
	if vi.Resolution == "" && vi.Codec == "" && vi.Audio == "" {
		vi = versionInfoFromName(path, sourcePath)
	}
	if sizeBytes != nil && *sizeBytes > 0 {
		vi.SizeBytes = *sizeBytes
	} else if !it.IsStrm && it.FileSize > 0 {
		vi.SizeBytes = it.FileSize
	}
	vi.Container = container
	if vi.Container == "" {
		vi.Container = containerFromSource(firstNonEmpty(sourcePath, path))
	}
	if vi.Resolution != "" || vi.Codec != "" || vi.Audio != "" ||
		vi.SizeBytes > 0 || vi.Container != "" {
		it.VersionInfo = &vi
	}
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func resolutionLabel(w, h int) string {
	switch {
	case h >= 2000 || w >= 3800:
		return "4K"
	case h >= 1300 || w >= 2500:
		return "1440p"
	case h >= 1000 || w >= 1900:
		return "1080p"
	case h >= 700 || w >= 1200:
		return "720p"
	case h >= 400 || w >= 640:
		return "480p"
	}
	return ""
}

func versionInfoFromStreams(raw []byte) VersionInfo {
	var vi VersionInfo
	if len(raw) == 0 {
		return vi
	}
	var streams []map[string]any
	if err := json.Unmarshal(raw, &streams); err != nil {
		return vi
	}
	var maxW, maxH int
	atmos := false
	atmosCodec, bestCodec := "", ""
	for _, st := range streams {
		typ := strings.ToLower(streamString(st, "Type"))
		codec := strings.ToLower(streamString(st, "Codec"))
		label := strings.ToLower(streamString(st, "DisplayTitle") +
			" " + streamString(st, "Profile") +
			" " + streamString(st, "Title"))
		switch typ {
		case "video":
			if w := streamInt(st, "Width"); w > maxW {
				maxW = w
			}
			if h := streamInt(st, "Height"); h > maxH {
				maxH = h
			}
			if vi.Codec == "" && codec != "" {
				vi.Codec = codec
			}
		case "audio":
			badge := audioCodecBadge(codec)
			if strings.Contains(label, "atmos") ||
				strings.Contains(codec, "atmos") {
				atmos = true
				if badge != "" && atmosCodec == "" {
					atmosCodec = badge
				}
			}
			if audioBadgeRank(badge) > audioBadgeRank(bestCodec) {
				bestCodec = badge
			}
		}
	}
	vi.Resolution = resolutionLabel(maxW, maxH)
	vi.Audio = bestCodec
	if atmosCodec != "" {
		vi.Audio = atmosCodec
	}
	if atmos && vi.Audio != "" {
		vi.Audio += " Atmos"
	} else if atmos {
		vi.Audio = "Atmos"
	}
	return vi
}

func versionInfoFromName(paths ...string) VersionInfo {
	var vi VersionInfo
	for _, p := range paths {
		if p == "" {
			continue
		}
		badges := qualityBadgesFromName(p)
		for _, b := range badges {
			switch b {
			case "4K", "1080p", "720p":
				if vi.Resolution == "" {
					vi.Resolution = b
				}
			case "TrueHD", "DTS", "DD+", "DD":
				if vi.Audio == "" {
					vi.Audio = b
				}
			case "Atmos":
				if vi.Audio != "" && !strings.Contains(vi.Audio, "Atmos") {
					vi.Audio += " Atmos"
				} else if vi.Audio == "" {
					vi.Audio = "Atmos"
				}
			}
		}
		if vi.Resolution != "" {
			break
		}
	}
	return vi
}
