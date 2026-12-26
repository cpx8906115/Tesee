package mediaserver

// Rule libraries （规则动态分库/智能合集， FBZ A组， schema v32;
// personal libraries + country/resolution/HDR/unplayed/chart
// dimensions in v35): virtual libraries defined by a JSON
// rule spec evaluated live over items. Nothing is copied or
// moved: deleting or disabling a rule library never touches
// the physical libraries or their items. They surface as
// extra Emby CollectionFolders (Id "rule-{id}", see emby.go),
// on the 8320 home shelves, and through the CRUD API below
// (mounted on both :8220 and :8320; the editor UI is 8320's).
//
// The v32 seed 「国产剧」 still matches path keywords
// （国产/华语 folder names, animation excluded) — it predates
// items.countries; new 华语 rules should use countries_any.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/cpx8906115/Tesee/core/logx"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/cpx8906115/Tesee/core/httpx"
	"github.com/cpx8906115/Tesee/internal/auth"
)

// RuleSpec is the JSONB rule definition of a rule library.
// Every field is optional; set fields AND together. Types
// restricts to top-level item types — an empty Types means
// "all rule-eligible top-level types" (movie/series/video/
// album/audiobook), never seasons/episodes/tracks, so a
// year/rating-only rule still presents a library of works,
// not leaves. Path keywords match i.path OR i.source_path
// (case-insensitive substring, LIKE wildcards escaped).
type RuleSpec struct {
	Types            []string `json:"types,omitempty"`
	YearMin          int      `json:"year_min,omitempty"`
	YearMax          int      `json:"year_max,omitempty"`
	RatingMin        float64  `json:"rating_min,omitempty"`
	GenresAny        []string `json:"genres_any,omitempty"`
	GenresExcludeAny []string `json:"genres_exclude_any,omitempty"`
	PathContainsAny  []string `json:"path_contains_any,omitempty"`
	PathContainsAll  []string `json:"path_contains_all,omitempty"`
	PathExcludesAny  []string `json:"path_excludes_any,omitempty"`
	LibraryIDs       []int64  `json:"library_ids,omitempty"`
	// CountriesAny matches items.countries (TMDB origin ISO
	// codes, schema v35) — 华语精选 is [CN,HK,TW], no longer a
	// folder-name guess.
	CountriesAny []string `json:"countries_any,omitempty"`
	// ResolutionMin is the minimum video height tier
	// (0/480/720/1080/1440/2160), matched against the probed
	// media_streams height or a filename resolution token.
	ResolutionMin int `json:"resolution_min,omitempty"`
	// HDROnly keeps HDR / Dolby Vision titles (stream
	// VideoRange or filename token).
	HDROnly bool `json:"hdr_only,omitempty"`
	// UnplayedOnly keeps titles the requesting user has not
	// played (series-shell group aware).
	UnplayedOnly bool `json:"unplayed_only,omitempty"`
	// Chart restricts to a materialised chart_memberships
	// chart (douban_top250 / netflix / cn_now_playing).
	Chart string `json:"chart,omitempty"`
}

// Chart names (chart_memberships.chart, charts.go refresh).
const (
	ChartDoubanTop250  = "douban_top250"
	ChartNetflix       = "netflix"
	ChartCNNnowPlaying = "cn_now_playing"
)

func validChart(c string) bool {
	switch c {
	case ChartDoubanTop250, ChartNetflix, ChartCNNnowPlaying:
		return true
	}
	return false
}

var validResolutionMin = map[int]bool{
	0: true, 480: true, 720: true, 1080: true, 1440: true, 2160: true,
}

// ruleItemTypes is the closed set a rule may select: the
// top-level work types. season/episode/audio leaves are
// reached by opening their parent, not by a rule library.
var ruleItemTypes = []string{
	ItemMovie, ItemSeries, ItemVideo, ItemAlbum, ItemAudiobook,
}

func validRuleItemType(t string) bool {
	for _, x := range ruleItemTypes {
		if x == t {
			return true
		}
	}
	return false
}

// effectiveTypes is the type set buildListQueries applies for
// the rule: the explicit Types, or every eligible top-level
// type when unset.
func (r *RuleSpec) effectiveTypes() []string {
	if r == nil || len(r.Types) == 0 {
		return ruleItemTypes
	}
	return r.Types
}

// Validation bounds. Rules are admin-authored, but a typo'd
// spec must fail loudly at save time instead of silently
// matching nothing (or everything) in the player.
const (
	ruleMaxListEntries  = 32
	ruleMaxLibraryIDs   = 64
	ruleMaxGenreRunes   = 64
	ruleMaxPathRunes    = 128
	ruleMaxNameRunes    = 64
	ruleMinYear         = 1870
	ruleMaxYear         = 2100
	ruleMaxSortOrderAbs = 10000
)

// ErrInvalidRule marks a rejected rule-library definition
// (bad name/type/spec); the admin API maps it to 400.
var ErrInvalidRule = errors.New("invalid rule library")

func invalidRule(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidRule, fmt.Sprintf(format, args...))
}

// Normalize validates the spec and returns a cleaned copy
// (trimmed, de-duplicated, empty slices dropped). The
// receiver is not modified.
func (r RuleSpec) Normalize() (RuleSpec, error) {
	out := RuleSpec{
		YearMin: r.YearMin, YearMax: r.YearMax, RatingMin: r.RatingMin,
		ResolutionMin: r.ResolutionMin, HDROnly: r.HDROnly,
		UnplayedOnly: r.UnplayedOnly,
		Chart:        strings.ToLower(strings.TrimSpace(r.Chart)),
	}
	if !validResolutionMin[out.ResolutionMin] {
		return out, invalidRule("resolution_min 只能是 0/480/720/1080/1440/2160，收到 %d",
			out.ResolutionMin)
	}
	if out.Chart != "" && !validChart(out.Chart) {
		return out, invalidRule("chart 只能是 douban_top250/netflix/cn_now_playing，收到 %q",
			out.Chart)
	}
	if len(r.CountriesAny) > ruleMaxListEntries {
		return out, invalidRule("countries_any 最多 %d 项", ruleMaxListEntries)
	}
	for _, c := range r.CountriesAny {
		c = strings.ToUpper(strings.TrimSpace(c))
		if len(c) != 2 || c[0] < 'A' || c[0] > 'Z' || c[1] < 'A' || c[1] > 'Z' {
			return out, invalidRule("countries_any 需是大写 2 字母国家代码，收到 %q", c)
		}
		if !containsString(out.CountriesAny, c) {
			out.CountriesAny = append(out.CountriesAny, c)
		}
	}
	for _, t := range r.Types {
		t = strings.ToLower(strings.TrimSpace(t))
		if !validRuleItemType(t) {
			return out, invalidRule("types 只能是 movie/series/video/album/audiobook，收到 %q", t)
		}
		if !containsString(out.Types, t) {
			out.Types = append(out.Types, t)
		}
	}
	if len(out.Types) > len(ruleItemTypes) {
		return out, invalidRule("types 过多")
	}
	for _, y := range []struct {
		name string
		v    int
	}{{"year_min", r.YearMin}, {"year_max", r.YearMax}} {
		if y.v != 0 && (y.v < ruleMinYear || y.v > ruleMaxYear) {
			return out, invalidRule("%s 需在 %d-%d 之间，收到 %d",
				y.name, ruleMinYear, ruleMaxYear, y.v)
		}
	}
	if r.YearMin != 0 && r.YearMax != 0 && r.YearMin > r.YearMax {
		return out, invalidRule("year_min (%d) 大于 year_max (%d)",
			r.YearMin, r.YearMax)
	}
	if math.IsNaN(r.RatingMin) || math.IsInf(r.RatingMin, 0) ||
		r.RatingMin < 0 || r.RatingMin > 10 {
		return out, invalidRule("rating_min 需在 0-10 之间，收到 %v", r.RatingMin)
	}
	var err error
	if out.GenresAny, err = normalizeRuleStrings(
		"genres_any", r.GenresAny, ruleMaxGenreRunes); err != nil {
		return out, err
	}
	if out.PathContainsAny, err = normalizeRuleStrings(
		"path_contains_any", r.PathContainsAny, ruleMaxPathRunes); err != nil {
		return out, err
	}
	if out.PathContainsAll, err = normalizeRuleStrings(
		"path_contains_all", r.PathContainsAll, ruleMaxPathRunes); err != nil {
		return out, err
	}
	if out.GenresExcludeAny, err = normalizeRuleStrings(
		"genres_exclude_any", r.GenresExcludeAny, ruleMaxGenreRunes); err != nil {
		return out, err
	}
	if out.PathExcludesAny, err = normalizeRuleStrings(
		"path_excludes_any", r.PathExcludesAny, ruleMaxPathRunes); err != nil {
		return out, err
	}
	if len(r.LibraryIDs) > ruleMaxLibraryIDs {
		return out, invalidRule("library_ids 最多 %d 个", ruleMaxLibraryIDs)
	}
	for _, id := range r.LibraryIDs {
		if id <= 0 {
			return out, invalidRule("library_ids 必须是正整数，收到 %d", id)
		}
		seen := false
		for _, x := range out.LibraryIDs {
			if x == id {
				seen = true
				break
			}
		}
		if !seen {
			out.LibraryIDs = append(out.LibraryIDs, id)
		}
	}
	return out, nil
}

func containsString(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func normalizeRuleStrings(field string, in []string, maxRunes int) ([]string, error) {
	if len(in) > ruleMaxListEntries {
		return nil, invalidRule("%s 最多 %d 项", field, ruleMaxListEntries)
	}
	var out []string
	for _, v := range in {
		v = strings.TrimSpace(v)
		if v == "" {
			return nil, invalidRule("%s 不能有空项", field)
		}
		if utf8.RuneCountInString(v) > maxRunes {
			return nil, invalidRule("%s 单项最长 %d 字", field, maxRunes)
		}
		if !containsString(out, v) {
			out = append(out, v)
		}
	}
	return out, nil
}

// ParseRuleSpec decodes a stored/submitted rules JSON object
// strictly: unknown fields are rejected so a misspelled key
// (year_mim) cannot silently widen the rule. Empty/null input
// is the empty spec. The result is normalized/validated.
func ParseRuleSpec(raw json.RawMessage) (RuleSpec, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return RuleSpec{}, nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	var spec RuleSpec
	if err := dec.Decode(&spec); err != nil {
		return spec, invalidRule("rules 不是合法的规则对象：%v", err)
	}
	// Reject trailing garbage after the object.
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return spec, invalidRule("rules 后有多余内容")
	}
	return spec.Normalize()
}

// RuleLibrary is one row of rule_libraries plus its live
// item_count (evaluated through ListItems, so merge dedupe
// and missing-item rules match what the player would list).
type RuleLibrary struct {
	ID        int64    `json:"id"`
	Name      string   `json:"name"`
	Type      string   `json:"type"`
	Rules     RuleSpec `json:"rules"`
	Enabled   bool     `json:"enabled"`
	SortOrder int      `json:"sort_order"`
	// OwnerID 0 = public/shared library; otherwise the owning
	// user (personal library, schema v35).
	OwnerID int64 `json:"owner_id"`
	// ShowHome puts the library on the 8320 home shelves.
	ShowHome  bool      `json:"show_home"`
	ItemCount int       `json:"item_count"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// RuleViewer is the requesting account for rule-library
// permission checks (admin / ordinary / guest).
type RuleViewer struct {
	UserID  int64
	IsAdmin bool
	IsGuest bool
}

func (v RuleViewer) canView(rl *RuleLibrary) bool {
	if v.IsAdmin {
		return true
	}
	if rl.OwnerID == 0 {
		return true
	}
	return !v.IsGuest && rl.OwnerID == v.UserID
}

func (v RuleViewer) canEdit(rl *RuleLibrary) bool {
	if v.IsAdmin {
		return true
	}
	return !v.IsGuest && rl.OwnerID != 0 && rl.OwnerID == v.UserID
}

// createOwner resolves the owner_id a create lands with:
// guests may not create at all (ok=false); admins create
// public unless personal=true; ordinary users always create
// personal libraries.
func (v RuleViewer) createOwner(personal bool) (ownerID int64, ok bool) {
	if v.IsGuest {
		return 0, false
	}
	if v.IsAdmin && !personal {
		return 0, true
	}
	return v.UserID, true
}

// RuleLibraryInput is the create/update payload. Pointer
// fields distinguish "absent" (keep existing on update,
// default on create) from an explicit value — e.g. PUT
// {"enabled":false} toggles without resending the spec.
type RuleLibraryInput struct {
	Name      *string         `json:"name"`
	Type      *string         `json:"type"`
	Rules     json.RawMessage `json:"rules"`
	Enabled   *bool           `json:"enabled"`
	SortOrder *int            `json:"sort_order"`
	ShowHome  *bool           `json:"show_home"`
	// Personal (create only): admin creates a personal
	// library instead of a public one; ordinary users are
	// always personal. Ignored on update (ownership never
	// moves through PUT).
	Personal *bool `json:"personal"`
}

const ruleLibraryCols = `id, name, type, rules, enabled, sort_order,
	owner_id, show_home, created_at, updated_at`

func scanRuleLibrary(row interface{ Scan(...any) error }) (*RuleLibrary, error) {
	var rl RuleLibrary
	var raw []byte
	if err := row.Scan(&rl.ID, &rl.Name, &rl.Type, &raw, &rl.Enabled,
		&rl.SortOrder, &rl.OwnerID, &rl.ShowHome,
		&rl.CreatedAt, &rl.UpdatedAt); err != nil {
		return nil, err
	}
	spec, err := ParseRuleSpec(raw)
	if err != nil {
		// A hand-edited/corrupt stored spec must not take the
		// whole list (or Emby Views) down with it; surface it
		// as an empty spec is wrong too (matches everything),
		// so fail this row's load and let callers degrade.
		return nil, fmt.Errorf("rule library %d: %w", rl.ID, err)
	}
	rl.Rules = spec
	return &rl, nil
}

// ruleItemCount evaluates the rule through CountItems (the
// COUNT half of ListItems, same predicates) so the advertised
// count is exactly the listable set, without paying for a
// discarded Limit-1 page scan. One count query per rule
// library; at production scale (~55k items, a handful of
// rules) that is acceptable for Views/admin list, and it
// keeps counts honest vs. a raw COUNT that would include
// merge-duplicate shells.
func (s *Service) ruleItemCount(ctx context.Context, rl *RuleLibrary, userID int64) (int, error) {
	spec := rl.Rules
	// Shelf口径: marked two-part sets count once, matching
	// the card count the rule shelf presents.
	return s.CountItems(ctx, ItemFilter{Rule: &spec, UserID: userID,
		ExcludeBoxSetMembers: CollapseMarked,
		InjectBoxSets:        CollapseMarked})
}

func (s *Service) fillRuleCounts(ctx context.Context, libs []RuleLibrary, userID int64) error {
	for i := range libs {
		n, err := s.ruleItemCount(ctx, &libs[i], userID)
		if err != nil {
			return err
		}
		libs[i].ItemCount = n
	}
	return nil
}

// ListRuleLibraries returns rule libraries in display order
// (sort_order, then id) with live item counts. enabledOnly
// is the Emby Views form: enabled libraries the user may see
// (public + own personal — another user's personal library
// never surfaces in a player). enabledOnly=false is the
// unfiltered internal/admin form; the HTTP list goes through
// ListRuleLibrariesVisible for per-viewer filtering.
func (s *Service) ListRuleLibraries(ctx context.Context, userID int64, enabledOnly bool) ([]RuleLibrary, error) {
	if enabledOnly {
		return s.listRuleLibrariesWhere(ctx, userID,
			`enabled AND (owner_id=0 OR owner_id=$1)`, userID)
	}
	return s.listRuleLibrariesWhere(ctx, userID, ``)
}

// ListRuleLibrariesVisible is the HTTP list form: admin sees
// everything, ordinary users public + own, guests public
// only. homeOnly narrows to enabled show_home libraries
// (8320 home shelves).
func (s *Service) ListRuleLibrariesVisible(ctx context.Context, v RuleViewer, homeOnly bool) ([]RuleLibrary, error) {
	var cond string
	var args []any
	switch {
	case v.IsAdmin && !homeOnly:
		cond = ``
	case v.IsGuest:
		cond = `owner_id=0`
	case v.IsAdmin && homeOnly:
		// Home shelves are personal even for admins: public +
		// own, not every user's personal library.
		cond = `owner_id=0 OR owner_id=$1`
		args = []any{v.UserID}
	default:
		cond = `owner_id=0 OR owner_id=$1`
		args = []any{v.UserID}
	}
	if homeOnly {
		if cond != `` {
			cond = `(` + cond + `) AND `
		}
		cond += `enabled AND show_home`
	}
	return s.listRuleLibrariesWhere(ctx, v.UserID, cond, args...)
}

func (s *Service) listRuleLibrariesWhere(ctx context.Context, userID int64, cond string, args ...any) ([]RuleLibrary, error) {
	q := `SELECT ` + ruleLibraryCols + ` FROM rule_libraries`
	if cond != `` {
		q += ` WHERE ` + cond
	}
	q += ` ORDER BY sort_order, id`
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	libs := []RuleLibrary{}
	for rows.Next() {
		rl, err := scanRuleLibrary(rows)
		if err != nil {
			return nil, err
		}
		libs = append(libs, *rl)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := s.fillRuleCounts(ctx, libs, userID); err != nil {
		return nil, err
	}
	return libs, nil
}

// loadRuleLibrary loads one row without the item count
// (Emby Items/Latest only need the spec; counting there
// would double every player list request's query cost).
func (s *Service) loadRuleLibrary(ctx context.Context, id int64) (*RuleLibrary, error) {
	rl, err := scanRuleLibrary(s.pool.QueryRow(ctx,
		`SELECT `+ruleLibraryCols+` FROM rule_libraries WHERE id=$1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return rl, err
}

// GetRuleLibrary loads one rule library (with item_count).
// ErrNotFound when absent.
func (s *Service) GetRuleLibrary(ctx context.Context, id, userID int64) (*RuleLibrary, error) {
	rl, err := s.loadRuleLibrary(ctx, id)
	if err != nil {
		return nil, err
	}
	n, err := s.ruleItemCount(ctx, rl, userID)
	if err != nil {
		return nil, err
	}
	rl.ItemCount = n
	return rl, nil
}

// applyRuleInput merges in onto base (create defaults or the
// existing row) and validates the result.
func applyRuleInput(base RuleLibrary, in RuleLibraryInput) (RuleLibrary, error) {
	out := base
	if in.Name != nil {
		out.Name = strings.TrimSpace(*in.Name)
	}
	if out.Name == "" {
		return out, invalidRule("name 不能为空")
	}
	if utf8.RuneCountInString(out.Name) > ruleMaxNameRunes {
		return out, invalidRule("name 最长 %d 字", ruleMaxNameRunes)
	}
	if in.Type != nil {
		out.Type = strings.ToLower(strings.TrimSpace(*in.Type))
	}
	if out.Type == "" {
		out.Type = LibraryMixed
	}
	if !validLibraryType(out.Type) {
		return out, invalidRule("type 只能是 movies/tvshows/homevideos/mixed/music/audiobooks，收到 %q", out.Type)
	}
	if in.Rules != nil {
		spec, err := ParseRuleSpec(in.Rules)
		if err != nil {
			return out, err
		}
		out.Rules = spec
	} else {
		spec, err := out.Rules.Normalize()
		if err != nil {
			return out, err
		}
		out.Rules = spec
	}
	if in.Enabled != nil {
		out.Enabled = *in.Enabled
	}
	if in.SortOrder != nil {
		out.SortOrder = *in.SortOrder
	}
	if in.ShowHome != nil {
		out.ShowHome = *in.ShowHome
	}
	if out.SortOrder < -ruleMaxSortOrderAbs || out.SortOrder > ruleMaxSortOrderAbs {
		return out, invalidRule("sort_order 需在 ±%d 之间", ruleMaxSortOrderAbs)
	}
	return out, nil
}

// CreateRuleLibrary creates a rule library owned by ownerID
// (0 = public). Permission resolution (who may create what)
// lives in the HTTP handler via RuleViewer.createOwner.
func (s *Service) CreateRuleLibrary(ctx context.Context, in RuleLibraryInput, userID, ownerID int64) (*RuleLibrary, error) {
	rl, err := applyRuleInput(RuleLibrary{
		Type: LibraryMixed, Enabled: true, ShowHome: true, OwnerID: ownerID,
	}, in)
	if err != nil {
		return nil, err
	}
	rulesJSON, err := json.Marshal(rl.Rules)
	if err != nil {
		return nil, err
	}
	created, err := scanRuleLibrary(s.pool.QueryRow(ctx, `
INSERT INTO rule_libraries (name, type, rules, enabled, sort_order,
                            owner_id, show_home)
VALUES ($1, $2, $3::jsonb, $4, $5, $6, $7)
RETURNING `+ruleLibraryCols,
		rl.Name, rl.Type, rulesJSON, rl.Enabled, rl.SortOrder,
		rl.OwnerID, rl.ShowHome))
	if err != nil {
		return nil, err
	}
	n, err := s.ruleItemCount(ctx, created, userID)
	if err != nil {
		return nil, err
	}
	created.ItemCount = n
	return created, nil
}

// UpdateRuleLibrary merges the input onto the existing row
// (absent fields keep their values). ErrNotFound when absent.
func (s *Service) UpdateRuleLibrary(ctx context.Context, id int64, in RuleLibraryInput, userID int64) (*RuleLibrary, error) {
	existing, err := scanRuleLibrary(s.pool.QueryRow(ctx,
		`SELECT `+ruleLibraryCols+` FROM rule_libraries WHERE id=$1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	rl, err := applyRuleInput(*existing, in)
	if err != nil {
		return nil, err
	}
	rulesJSON, err := json.Marshal(rl.Rules)
	if err != nil {
		return nil, err
	}
	updated, err := scanRuleLibrary(s.pool.QueryRow(ctx, `
UPDATE rule_libraries
SET name=$2, type=$3, rules=$4::jsonb, enabled=$5, sort_order=$6,
    show_home=$7, updated_at=now()
WHERE id=$1
RETURNING `+ruleLibraryCols,
		id, rl.Name, rl.Type, rulesJSON, rl.Enabled, rl.SortOrder,
		rl.ShowHome))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	n, err := s.ruleItemCount(ctx, updated, userID)
	if err != nil {
		return nil, err
	}
	updated.ItemCount = n
	return updated, nil
}

// DeleteRuleLibrary removes only the rule definition; the
// physical libraries and items it matched are untouched.
// ErrNotFound when absent.
func (s *Service) DeleteRuleLibrary(ctx context.Context, id int64) error {
	tag, err := s.pool.Exec(ctx,
		`DELETE FROM rule_libraries WHERE id=$1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// --- HTTP API --------------------------------------------------------
//
// Mounted on both :8220 (RegisterAdmin) and :8320 (RegisterWeb)
// behind the ordinary auth wrapper; permissions are per-viewer
// inside the handlers (schema v35 personal libraries):
//   GET    /api/media/rule-libraries            admin 全部；
//          普通用户公共+自己；访客只公共
//   POST   /api/media/rule-libraries            admin 默认公共
//          (personal=true 则自己）；普通用户只能自己；访客 403
//   PUT    /api/media/rule-libraries/{id}       admin 任意；
//          owner 自己；看不见 404，看得见改不了 403
//   DELETE /api/media/rule-libraries/{id}       同 PUT
//   GET    /api/media/rule-libraries/{id}/items 公共/自己/admin
//          可见；disabled 的公共库对普通用户/访客 404，
//          admin/owner 可预览
//   POST   /api/media/rule-libraries/preview    {rules} 登录可用
//   GET    /api/media/rule-templates            模板+实时计数
//   POST   /api/media/rule-libraries/from-template {key} 一键建
//   POST   /api/media/charts/refresh            admin（charts.go）

// ruleViewerOf resolves the requesting account, including the
// managed-guest check (settings-backed, same口径 as
// auth.GuestReadOnly: unreadable settings fail closed for
// non-admins rather than guessing guest vs user).
func (s *Service) ruleViewerOf(r *http.Request) (RuleViewer, error) {
	u := auth.UserFromContext(r.Context())
	if u == nil {
		return RuleViewer{}, errRuleNoUser
	}
	v := RuleViewer{UserID: u.ID, IsAdmin: u.IsAdmin}
	if u.IsAdmin {
		return v, nil
	}
	if s.settings == nil {
		return v, fmt.Errorf("settings unavailable")
	}
	vals, err := s.settings.GetMany(r.Context(),
		[]string{"guest_enabled", "guest_username"})
	if err != nil {
		return v, err
	}
	v.IsGuest = auth.IsGuestAccount(u, vals["guest_enabled"], vals["guest_username"])
	return v, nil
}

var errRuleNoUser = errors.New("no authenticated user")

// viewerOr403 resolves the viewer or writes the error
// response (401 no user / 500 settings unreadable).
func (s *Service) viewerOr403(w http.ResponseWriter, r *http.Request) (RuleViewer, bool) {
	v, err := s.ruleViewerOf(r)
	if errors.Is(err, errRuleNoUser) {
		httpx.WriteJSON(w, 401, map[string]string{"error": "未登录"})
		return v, false
	}
	if err != nil {
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
		return v, false
	}
	return v, true
}

func decodeRuleLibraryInput(w http.ResponseWriter, r *http.Request) (RuleLibraryInput, bool) {
	var in RuleLibraryInput
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		httpx.WriteJSON(w, 400, map[string]string{
			"error": "invalid json: " + err.Error()})
		return in, false
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		httpx.WriteJSON(w, 400, map[string]string{"error": "invalid json: trailing data"})
		return in, false
	}
	return in, true
}

func writeRuleLibraryError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrNotFound):
		httpx.WriteJSON(w, 404, map[string]string{"error": "规则库不存在"})
	case errors.Is(err, ErrInvalidRule):
		httpx.WriteJSON(w, 400, map[string]string{"error": err.Error()})
	default:
		httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
	}
}

// loadRuleForEdit loads a rule library for PUT/DELETE and
// writes 404 (invisible) / 403 (visible but not editable).
func (s *Service) loadRuleForEdit(w http.ResponseWriter, r *http.Request, v RuleViewer) (*RuleLibrary, bool) {
	rl, err := s.loadRuleLibrary(r.Context(), pathID(r, "id"))
	if err != nil {
		writeRuleLibraryError(w, err)
		return nil, false
	}
	if !v.canView(rl) {
		httpx.WriteJSON(w, 404, map[string]string{"error": "规则库不存在"})
		return nil, false
	}
	if !v.canEdit(rl) {
		httpx.WriteJSON(w, 403, map[string]string{
			"error": "只能修改自己创建的规则库"})
		return nil, false
	}
	return rl, true
}

func (s *Service) registerRuleLibraryRoutes(reg, regAdmin routeReg, collapse bool) {
	reg("GET /api/media/rule-libraries", func(w http.ResponseWriter, r *http.Request) {
		v, ok := s.viewerOr403(w, r)
		if !ok {
			return
		}
		libs, err := s.ListRuleLibrariesVisible(r.Context(), v, false)
		if err != nil {
			httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
			return
		}
		httpx.WriteJSON(w, 200, libs)
	})
	reg("POST /api/media/rule-libraries", func(w http.ResponseWriter, r *http.Request) {
		v, ok := s.viewerOr403(w, r)
		if !ok {
			return
		}
		in, ok := decodeRuleLibraryInput(w, r)
		if !ok {
			return
		}
		personal := in.Personal != nil && *in.Personal
		ownerID, allowed := v.createOwner(personal)
		if !allowed {
			httpx.WriteJSON(w, 403, map[string]string{
				"error": "访客账号为只读，不能创建规则库"})
			return
		}
		rl, err := s.CreateRuleLibrary(r.Context(), in, v.UserID, ownerID)
		if err != nil {
			writeRuleLibraryError(w, err)
			return
		}
		httpx.WriteJSON(w, 201, rl)
	})
	reg("PUT /api/media/rule-libraries/{id}", func(w http.ResponseWriter, r *http.Request) {
		v, ok := s.viewerOr403(w, r)
		if !ok {
			return
		}
		if _, ok := s.loadRuleForEdit(w, r, v); !ok {
			return
		}
		in, ok := decodeRuleLibraryInput(w, r)
		if !ok {
			return
		}
		rl, err := s.UpdateRuleLibrary(r.Context(), pathID(r, "id"), in, v.UserID)
		if err != nil {
			writeRuleLibraryError(w, err)
			return
		}
		httpx.WriteJSON(w, 200, rl)
	})
	reg("DELETE /api/media/rule-libraries/{id}", func(w http.ResponseWriter, r *http.Request) {
		v, ok := s.viewerOr403(w, r)
		if !ok {
			return
		}
		if _, ok := s.loadRuleForEdit(w, r, v); !ok {
			return
		}
		if err := s.DeleteRuleLibrary(r.Context(), pathID(r, "id")); err != nil {
			writeRuleLibraryError(w, err)
			return
		}
		httpx.WriteJSON(w, 200, map[string]bool{"ok": true})
	})
	reg("GET /api/media/rule-libraries/{id}/items", func(w http.ResponseWriter, r *http.Request) {
		v, ok := s.viewerOr403(w, r)
		if !ok {
			return
		}
		rl, err := s.GetRuleLibrary(r.Context(), pathID(r, "id"), v.UserID)
		if err != nil {
			writeRuleLibraryError(w, err)
			return
		}
		// Invisible (another user's personal) and disabled
		// public libraries 404 for ordinary accounts;
		// admin/owner preview disabled ones.
		if !v.canView(rl) || (!rl.Enabled && !v.canEdit(rl)) {
			httpx.WriteJSON(w, 404, map[string]string{"error": "规则库不存在"})
			return
		}
		spec := rl.Rules
		f := ItemFilter{
			Rule:   &spec,
			UserID: v.UserID,
			Search: qget(r, "search", "q"),
			Sort:   qget(r, "sort"),
			Limit:  qint(r, 60, "limit"),
			Offset: qint(r, 0, "offset"),
			Cursor: qget(r, "cursor"),
			Genre:  qget(r, "genre"),
		}
		if t := qget(r, "type"); t != "" {
			// Intersects with the rule types in SQL; a type
			// outside the rule simply yields an empty page.
			f.Types = []string{t}
		}
		if f.Sort == "" {
			f.Sort = "added_desc"
		}
		if collapse {
			// Rule shelves fold marked sets like library
			// shelves (:8320 only; :8220 preview/counts and
			// management lists stay unfolded).
			f.ExcludeBoxSetMembers = CollapseMarked
			f.InjectBoxSets = CollapseMarked
		}
		items, total, err := s.ListItems(r.Context(), f)
		if err != nil {
			httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
			return
		}
		for i := range items {
			if items[i].Type != ItemBoxSet &&
				(items[i].PosterPath != "" || items[i].SeriesID > 0) {
				items[i].PosterURL = fmt.Sprintf("/api/media/items/%d/poster?w=342", items[i].ID)
			}
		}
		SlimListItems(items, false)
		nextCursor := ""
		if len(items) > 0 && len(items) >= f.Limit {
			nextCursor = CursorFor(f.Sort, &items[len(items)-1])
		}
		httpx.WriteJSON(w, 200, map[string]any{
			"items": items, "total": total,
			"limit": f.Limit, "offset": f.Offset,
			"next_cursor":  nextCursor,
			"rule_library": rl,
		})
	})
	// Preview evaluates an unsaved spec (editor live count +
	// sample). Login-only; guests may preview too (read-only
	// evaluation, nothing persists).
	reg("POST /api/media/rule-libraries/preview", func(w http.ResponseWriter, r *http.Request) {
		v, ok := s.viewerOr403(w, r)
		if !ok {
			return
		}
		var body struct {
			Rules json.RawMessage `json:"rules"`
			Sort  string          `json:"sort"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&body); err != nil {
			httpx.WriteJSON(w, 400, map[string]string{
				"error": "invalid json: " + err.Error()})
			return
		}
		spec, err := ParseRuleSpec(body.Rules)
		if err != nil {
			writeRuleLibraryError(w, err)
			return
		}
		sort := body.Sort
		if sort == "" {
			sort = "added_desc"
		}
		items, total, err := s.ListItems(r.Context(), ItemFilter{
			Rule: &spec, UserID: v.UserID, Sort: sort, Limit: 12,
		})
		if err != nil {
			httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
			return
		}
		for i := range items {
			if items[i].PosterPath != "" || items[i].SeriesID > 0 {
				items[i].PosterURL = fmt.Sprintf("/api/media/items/%d/poster?w=342", items[i].ID)
			}
		}
		s.AttachQualityBadges(r.Context(), items)
		SlimListItems(items, false)
		if items == nil {
			items = []Item{}
		}
		httpx.WriteJSON(w, 200, map[string]any{
			"count": total, "items": items,
		})
	})
	reg("GET /api/media/rule-templates", func(w http.ResponseWriter, r *http.Request) {
		v, ok := s.viewerOr403(w, r)
		if !ok {
			return
		}
		// Stale/empty chart data refreshes in the background;
		// the template list never blocks on TMDB/Douban.
		s.maybeRefreshCharts()
		templates, err := s.RuleTemplates(r.Context(), v.UserID)
		if err != nil {
			httpx.WriteJSON(w, 500, map[string]string{"error": "internal"})
			return
		}
		httpx.WriteJSON(w, 200, templates)
	})
	reg("POST /api/media/rule-libraries/from-template", func(w http.ResponseWriter, r *http.Request) {
		v, ok := s.viewerOr403(w, r)
		if !ok {
			return
		}
		var body struct {
			Key string `json:"key"`
		}
		if !httpx.DecodeJSON(w, r, &body) {
			return
		}
		rl, existed, err := s.CreateRuleLibraryFromTemplate(
			r.Context(), v, strings.TrimSpace(body.Key))
		if errors.Is(err, errRuleGuestCreate) {
			httpx.WriteJSON(w, 403, map[string]string{
				"error": "访客账号为只读，不能创建规则库"})
			return
		}
		if err != nil {
			writeRuleLibraryError(w, err)
			return
		}
		status := 201
		if existed {
			status = 200
		}
		httpx.WriteJSON(w, status, ruleLibraryCreated{
			RuleLibrary: *rl, Existed: existed,
		})
	})
	regAdmin("POST /api/media/charts/refresh", func(w http.ResponseWriter, r *http.Request) {
		counts, errs := s.RefreshCharts(r.Context())
		httpx.WriteJSON(w, 200, map[string]any{
			"ok": len(errs) == 0, "charts": counts, "errors": errs,
		})
	})
}

type ruleLibraryCreated struct {
	RuleLibrary
	Existed bool `json:"existed,omitempty"`
}

var errRuleGuestCreate = errors.New("guest cannot create rule libraries")

// RuleTemplate is one one-click template with its live count
// for the requesting user (unplayed templates are per-user).
type RuleTemplate struct {
	Key         string   `json:"key"`
	Name        string   `json:"name"`
	Type        string   `json:"type"`
	Description string   `json:"description"`
	Rules       RuleSpec `json:"rules"`
	Personal    bool     `json:"personal"`
	Count       int      `json:"count"`
}

func ruleTemplates() []RuleTemplate {
	return []RuleTemplate{
		{Key: "huayu", Name: "华语精选", Type: LibraryMixed,
			Description: "中国大陆 / 香港 / 台湾出品的电影与剧集",
			Rules: RuleSpec{Types: []string{ItemMovie, ItemSeries},
				CountriesAny: []string{"CN", "HK", "TW"}}},
		{Key: "hk90", Name: "90年代港片精选", Type: LibraryMovies,
			Description: "1990–1999 年香港电影",
			Rules: RuleSpec{Types: []string{ItemMovie},
				CountriesAny: []string{"HK"}, YearMin: 1990, YearMax: 1999}},
		{Key: "4khdr", Name: "4K HDR影院", Type: LibraryMixed,
			Description: "4K 分辨率且带 HDR / 杜比视界的电影与剧集",
			Rules: RuleSpec{Types: []string{ItemMovie, ItemSeries},
				ResolutionMin: 2160, HDROnly: true}},
		{Key: "high_unwatched", Name: "高分未看私藏", Type: LibraryMixed,
			Description: "评分 7.5 以上且你还没看过的电影与剧集（个人库）",
			Personal:    true,
			Rules: RuleSpec{Types: []string{ItemMovie, ItemSeries},
				RatingMin: 7.5, UnplayedOnly: true}},
		{Key: "douban_top250", Name: "豆瓣Top250馆藏", Type: LibraryMovies,
			Description: "豆瓣电影 Top250 中库里已有的影片",
			Rules: RuleSpec{Types: []string{ItemMovie},
				Chart: ChartDoubanTop250}},
		{Key: "netflix", Name: "Netflix热播精选", Type: LibraryMixed,
			Description: "Netflix 热播剧集与电影中库里已有的",
			Rules: RuleSpec{Types: []string{ItemSeries, ItemMovie},
				Chart: ChartNetflix}},
		{Key: "cn_now", Name: "国内最新热映", Type: LibraryMovies,
			Description: "近 90 天国内上映的热门电影中库里已有的",
			Rules: RuleSpec{Types: []string{ItemMovie},
				Chart: ChartCNNnowPlaying}},
	}
}

type tplCacheEntry struct {
	templates []RuleTemplate
	at        time.Time
}

// ruleTemplateCacheTTL bounds how stale a template hit count
// may be. Counts move only when the library/backfill/charts
// move; a minute of lag on a picker card is invisible, and
// the cache keeps repeat rule-page opens off PG entirely.
const ruleTemplateCacheTTL = 60 * time.Second

// RuleTemplates returns the templates with live counts for
// userID. Counts are CountItems (no discarded page scan),
// computed in parallel (bounded, the pool is 10 and the
// container 1.2 cores) and cached per user for
// ruleTemplateCacheTTL behind a singleflight mutex — the
// serial ListItems form timed the rule page out at 30s on
// NAS (2026-12-21; root cause was the quality-condition OR
// in qualityCandidateRows, fixed there, this is the belt).
func (s *Service) RuleTemplates(ctx context.Context, userID int64) ([]RuleTemplate, error) {
	s.tplMu.Lock()
	defer s.tplMu.Unlock()
	if e, ok := s.tplCache[userID]; ok &&
		time.Since(e.at) < ruleTemplateCacheTTL {
		return append([]RuleTemplate{}, e.templates...), nil
	}
	templates := ruleTemplates()
	errs := make([]error, len(templates))
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for i := range templates {
		wg.Add(1)
		go func(i int) {
			defer logx.Recover(s.log, "rule-template-count")
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			spec := templates[i].Rules
			templates[i].Count, errs[i] = s.CountItems(ctx, ItemFilter{
				Rule: &spec, UserID: userID,
			})
		}(i)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	if s.tplCache == nil {
		s.tplCache = map[int64]tplCacheEntry{}
	}
	s.tplCache[userID] = tplCacheEntry{
		templates: append([]RuleTemplate{}, templates...),
		at:        time.Now(),
	}
	return templates, nil
}

// CreateRuleLibraryFromTemplate one-click creates a template
// library. A same-name library under the same owner returns
// the existing row (existed=true) instead of duplicating.
func (s *Service) CreateRuleLibraryFromTemplate(ctx context.Context, v RuleViewer, key string) (*RuleLibrary, bool, error) {
	var tpl *RuleTemplate
	templates := ruleTemplates()
	for i := range templates {
		if templates[i].Key == key {
			tpl = &templates[i]
			break
		}
	}
	if tpl == nil {
		return nil, false, invalidRule("未知模板 %q", key)
	}
	ownerID, allowed := v.createOwner(tpl.Personal)
	if !allowed {
		return nil, false, errRuleGuestCreate
	}
	// Serialize same owner+name creates so a double-click
	// cannot insert two rows (no unique index: hand-made
	// duplicates stay legal elsewhere).
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
		fmt.Sprintf("rule-template:%d:%s", ownerID, tpl.Name)); err != nil {
		return nil, false, err
	}
	existing, err := scanRuleLibrary(tx.QueryRow(ctx,
		`SELECT `+ruleLibraryCols+` FROM rule_libraries
		 WHERE name=$1 AND owner_id=$2 ORDER BY id LIMIT 1`,
		tpl.Name, ownerID))
	if err == nil {
		if err := tx.Commit(ctx); err != nil {
			return nil, false, err
		}
		n, err := s.ruleItemCount(ctx, existing, v.UserID)
		if err != nil {
			return nil, false, err
		}
		existing.ItemCount = n
		return existing, true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, false, err
	}
	rulesJSON, err := json.Marshal(tpl.Rules)
	if err != nil {
		return nil, false, err
	}
	created, err := scanRuleLibrary(tx.QueryRow(ctx, `
INSERT INTO rule_libraries (name, type, rules, enabled, sort_order,
                            owner_id, show_home)
VALUES ($1, $2, $3::jsonb, TRUE, 0, $4, TRUE)
RETURNING `+ruleLibraryCols,
		tpl.Name, tpl.Type, rulesJSON, ownerID))
	if err != nil {
		return nil, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, false, err
	}
	n, err := s.ruleItemCount(ctx, created, v.UserID)
	if err != nil {
		return nil, false, err
	}
	created.ItemCount = n
	return created, false, nil
}

// ruleViewID / parseRuleViewID: Emby view ids for rule
// libraries ("rule-{id}", alongside lib-/collection-/person-).
func ruleViewID(id int64) string { return fmt.Sprintf("rule-%d", id) }

func parseRuleViewID(v string) (int64, bool) {
	if strings.HasPrefix(v, "rule-") {
		n, err := strconv.ParseInt(strings.TrimPrefix(v, "rule-"), 10, 64)
		return n, err == nil
	}
	return 0, false
}

// ruleLibraryForEmby loads a rule library for player-facing
// paths: disabled (or absent) rules are invisible to Emby,
// reported as ErrNotFound so callers answer empty/404 rather
// than leaking the whole library.
func (s *Service) ruleLibraryForEmby(ctx context.Context, id, userID int64, withCount bool) (*RuleLibrary, error) {
	rl, err := s.loadRuleLibrary(ctx, id)
	if err != nil {
		return nil, err
	}
	if !rl.Enabled || (rl.OwnerID != 0 && rl.OwnerID != userID) {
		// Disabled, or another user's personal library:
		// invisible to this player account.
		return nil, ErrNotFound
	}
	if withCount {
		n, err := s.ruleItemCount(ctx, rl, userID)
		if err != nil {
			return nil, err
		}
		rl.ItemCount = n
	}
	return rl, nil
}

// ruleViewDTO renders a rule library as an Emby
// CollectionFolder view. No dynamic cover yet (ImageTags
// empty; players show their placeholder) — libraryCoverPicks
// is keyed by physical library and does not apply.
func ruleViewDTO(rl *RuleLibrary, sid string) map[string]any {
	return map[string]any{
		"Name": rl.Name, "ServerId": sid, "Id": ruleViewID(rl.ID),
		"Type": "CollectionFolder", "IsFolder": true,
		"CollectionType":     rl.Type,
		"ChildCount":         rl.ItemCount,
		"RecursiveItemCount": rl.ItemCount,
		"DateCreated":        embyTime(rl.CreatedAt),
		"DateLastModified":   embyTime(rl.UpdatedAt),
		"ImageTags":          map[string]any{},
		"UserData":           emptyUserData(),
	}
}
