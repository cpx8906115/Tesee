// Package people holds the pure (non-Service) people / probed
// stream / external subtitle types and DTO assembly shared by
// Tesea and Teseo. Extracted 2026-12-15 (stage 2) from the two
// repos' mediaserver/people.go. The Service-coupled batch loaders
// and Persons endpoints stay in each repo (they query through
// each app's pool and Item type).
//
// Person ids live in their own namespace: Emby DTOs expose
// "person-{id}" (like library views' "lib-{id}") so they can
// never collide with item ids.
package people

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// PersonCredit is one item_people link joined with its person.
// The JSON shape is the web item-detail people[] contract.
type PersonCredit struct {
	PersonID   int64     `json:"id"`
	TmdbID     int64     `json:"tmdb_id,omitempty"`
	Name       string    `json:"name"`
	Role       string    `json:"role"`
	Kind       string    `json:"kind"`
	PosterPath string    `json:"-"`
	PosterURL  string    `json:"poster_url"`
	SortOrder  int       `json:"-"`
	UpdatedAt  time.Time `json:"-"`
}

// MediaStreamInfo is one media_streams row (probed stream array).
type MediaStreamInfo struct {
	Streams   []map[string]any
	SizeBytes int64
	Container string
	Bitrate   int64
	Source    string
}

// ExternalSubtitle is one item_subtitles row.
type ExternalSubtitle struct {
	ID       int64
	Path     string
	Language string
	Codec    string
	IndexNo  int
}

// NormalizeLanguageISO maps a stored subtitle/stream language
// to the ISO 639-2 code Emby clients expect (chi/eng/jpn…).
// Stored rows carry a mix of ISO 639-1 (zh/en), BCP-47 (zh-CN),
// Emby suffixes (chs/cht) and free text (简体/english) from the
// importer and sidecar filenames; clients matching on Language
// silently missed tracks whose code was not the expected form.
// Unknown values pass through lower-cased (never fabricated);
// "" stays "".
func NormalizeLanguageISO(raw string) string {
	text := strings.ToLower(strings.TrimSpace(raw))
	text = strings.ReplaceAll(text, "_", "-")
	switch text {
	case "":
		return ""
	case "zh", "zh-cn", "zh-hans", "chi", "zho", "chs", "sc", "cn",
		"simplified", "简体", "简中", "中文":
		return "chi"
	case "zh-tw", "zh-hk", "zh-hant", "cht", "tc", "traditional",
		"繁体", "繁中":
		// cht is the Emby/Jellyfin convention for Traditional
		// Chinese (no distinct ISO 639-2 code exists).
		return "cht"
	case "en", "eng", "english":
		return "eng"
	case "ja", "jpn", "japanese", "日语", "日文":
		return "jpn"
	case "ko", "kor", "korean", "韩语", "韩文":
		return "kor"
	case "fr", "fra", "fre", "french":
		return "fra"
	case "de", "deu", "ger", "german":
		return "deu"
	case "es", "spa", "spanish":
		return "spa"
	case "ru", "rus", "russian":
		return "rus"
	case "it", "ita", "italian":
		return "ita"
	case "pt", "por", "portuguese":
		return "por"
	case "ar", "ara", "arabic":
		return "ara"
	case "hi", "hin", "hindi":
		return "hin"
	case "th", "tha", "thai":
		return "tha"
	case "vi", "vie", "vietnamese":
		return "vie"
	case "id", "ind", "indonesian":
		return "ind"
	case "ms", "msa", "may", "malay":
		return "msa"
	case "und", "unknown", "unk":
		return ""
	}
	// BCP-47 with region (en-us, pt-br): reduce to the base
	// language and retry once.
	if base, _, ok := strings.Cut(text, "-"); ok && base != text {
		if v := NormalizeLanguageISO(base); v != "" {
			return v
		}
	}
	return text
}

// ViewID is the Emby DTO id for a person ("person-{id}").
func ViewID(id int64) string { return fmt.Sprintf("person-%d", id) }

// ParseViewID reverses ViewID.
func ParseViewID(v string) (int64, bool) {
	if strings.HasPrefix(v, "person-") {
		n, err := strconv.ParseInt(strings.TrimPrefix(v, "person-"), 10, 64)
		return n, err == nil
	}
	return 0, false
}

// DTO renders credits as Emby People entries.
func DTO(credits []PersonCredit) []any {
	out := make([]any, 0, len(credits))
	for _, c := range credits {
		kind := c.Kind
		if kind == "" {
			kind = "Actor"
		}
		entry := map[string]any{
			"Name": c.Name, "Id": ViewID(c.PersonID),
			"Role": c.Role, "Type": kind,
		}
		if c.PosterPath != "" {
			entry["PrimaryImageTag"] = Tag(c.PosterPath, c.UpdatedAt)
		}
		out = append(out, entry)
	}
	return out
}

// CombinedStreams assembles the Emby MediaStreams array: probed
// streams when present (normalised like Tesee: type filter, codec
// lower-cased, unique indexes, default flags), otherwise no
// invented stream at all — the old h264 placeholder labelled
// every unprobed HEVC/AV1 file as h264 and players made
// direct-play decisions on it (2026-12-18 audit P1-4).
// External subtitles merge in — reusing the
// probed external-subtitle stream of the same path when there is
// one — each with a DeliveryUrl the subtitle endpoint serves.
// The returned map resolves a stream Index back to its subtitle
// row for that endpoint.
func CombinedStreams(itemID int64, info *MediaStreamInfo, subs []ExternalSubtitle, token string) ([]any, map[int]ExternalSubtitle) {
	var streams []map[string]any
	if info != nil {
		streams = NormalizeStreams(info.Streams)
	}
	byPath := map[string]map[string]any{}
	nextIndex := -1
	for _, st := range streams {
		idx, _ := st["Index"].(int)
		if idx > nextIndex {
			nextIndex = idx
		}
		if st["Type"] == "Subtitle" && st["IsExternal"] == true {
			if path, _ := st["Path"].(string); path != "" {
				byPath[path] = st
			}
		}
	}
	nextIndex++
	mapping := map[int]ExternalSubtitle{}
	for _, sub := range subs {
		ext := strings.ToLower(strings.TrimPrefix(sub.Codec, "."))
		if ext == "" {
			ext = "srt"
		}
		delivery := func(index int) string {
			u := fmt.Sprintf("/Videos/%d/%d/Subtitles/%d/Stream.%s",
				itemID, itemID, index, ext)
			if token != "" {
				u += "?api_key=" + token
			}
			return u
		}
		if existing, ok := byPath[sub.Path]; ok {
			idx, _ := existing["Index"].(int)
			existing["DeliveryMethod"] = "External"
			existing["DeliveryUrl"] = delivery(idx)
			if lang, _ := existing["Language"].(string); lang == "" && sub.Language != "" {
				existing["Language"] = NormalizeLanguageISO(sub.Language)
			}
			mapping[idx] = sub
			continue
		}
		idx := nextIndex
		nextIndex++
		streams = append(streams, map[string]any{
			"Type": "Subtitle", "Codec": ext, "Index": idx,
			"Language": NormalizeLanguageISO(sub.Language), "IsDefault": false,
			"IsForced": false, "IsExternal": true,
			"DeliveryMethod": "External", "DeliveryUrl": delivery(idx),
			"Path": sub.Path,
		})
		mapping[idx] = sub
	}
	// Path was only needed above to match probed external
	// subtitles to subtitle rows; clients don't need the full
	// filesystem path (detail pages render it verbatim).
	for _, st := range streams {
		delete(st, "Path")
	}
	sort.Slice(streams, func(i, j int) bool {
		a, _ := streams[i]["Index"].(int)
		b, _ := streams[j]["Index"].(int)
		return a < b
	})
	out := make([]any, len(streams))
	for i, st := range streams {
		out[i] = st
	}
	return out, mapping
}

// NormalizeStreams filters/normalises probed streams (see
// CombinedStreams).
func NormalizeStreams(raw []map[string]any) []map[string]any {
	out := []map[string]any{}
	used := map[int]bool{}
	for _, r := range raw {
		typ, _ := r["Type"].(string)
		if typ != "Video" && typ != "Audio" && typ != "Subtitle" {
			continue
		}
		// Whitelist: probed rows carry every ffprobe field
		// (profile, frame rate, aspect ratio, sample rate,
		// display titles...) and players render them all on
		// the detail page. Keep only what playback/track
		// selection needs plus resolution/codec/channels.
		// Path survives here for external-subtitle matching
		// in CombinedStreams, which strips it before return.
		st := make(map[string]any, 10)
		for _, k := range []string{
			"Index", "Type", "Codec", "Language", "Title",
			"Width", "Height", "Channels", "Path",
			"IsDefault", "IsForced", "IsExternal",
		} {
			if v, ok := r[k]; ok {
				st[k] = v
			}
		}
		if typ == "Video" {
			delete(st, "Title")
			delete(st, "Language")
			// Legacy Emby-imported rows store Width/Height
			// swapped (50925/51038 in production: a 2160p
			// episode arrived as 2160x3840 and players
			// labelled/buffered it as an 8K portrait stream).
			// AspectRatio is the ground truth for orientation:
			// swap only when it contradicts the dimensions,
			// so true portrait (9:16) content stays portrait.
			if ratio, ok := aspectRatio(r["AspectRatio"]); ok {
				w, wok := st["Width"].(float64)
				h, hok := st["Height"].(float64)
				if wok && hok && w > 0 && h > 0 &&
					((ratio > 1 && w < h) || (ratio < 1 && w > h)) {
					st["Width"], st["Height"] = h, w
				}
			}
		}
		codec, _ := st["Codec"].(string)
		st["Codec"] = strings.ToLower(codec)
		if lang, _ := st["Language"].(string); lang != "" {
			st["Language"] = NormalizeLanguageISO(lang)
		}
		idx := len(out)
		switch v := st["Index"].(type) {
		case float64:
			idx = int(v)
		case int:
			idx = v
		case json.Number:
			if n, err := v.Int64(); err == nil {
				idx = int(n)
			}
		}
		for used[idx] {
			idx++
		}
		used[idx] = true
		st["Index"] = idx
		for _, flag := range []string{"IsDefault", "IsForced", "IsExternal"} {
			b, _ := st[flag].(bool)
			st[flag] = b
		}
		out = append(out, st)
	}
	if len(out) > 0 {
		hasDefault := false
		for _, st := range out {
			if st["IsDefault"] == true {
				hasDefault = true
			}
		}
		if !hasDefault {
			for _, st := range out {
				if st["Type"] == "Video" || st["Type"] == "Audio" {
					st["IsDefault"] = true
					break
				}
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i]["Index"].(int) < out[j]["Index"].(int)
	})
	return out
}

// aspectRatio parses "16:9" / "2.40:1" / numeric ratios.
func aspectRatio(v any) (float64, bool) {
	switch t := v.(type) {
	case float64:
		return t, t > 0
	case string:
		a, b, ok := strings.Cut(t, ":")
		if !ok {
			f, err := strconv.ParseFloat(strings.TrimSpace(t), 64)
			return f, err == nil && f > 0
		}
		fa, err1 := strconv.ParseFloat(strings.TrimSpace(a), 64)
		fb, err2 := strconv.ParseFloat(strings.TrimSpace(b), 64)
		if err1 != nil || err2 != nil || fa <= 0 || fb <= 0 {
			return 0, false
		}
		return fa / fb, true
	}
	return 0, false
}

// Tag is the Emby PrimaryImageTag for a stored image path
// (mtime-based, so a replaced poster invalidates client caches).
// Was mediaserver.imageTag in both repos, byte-identical.
func Tag(path string, updated time.Time) string {
	// Hash the full path: same-length replacement posters
	// (different TMDB file, same updated_at) previously kept
	// the old tag and clients never refreshed.
	sum := sha256.Sum256([]byte(path))
	return fmt.Sprintf("%x", updated.UnixNano()) + "-" +
		hex.EncodeToString(sum[:8])
}
