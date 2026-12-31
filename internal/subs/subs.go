// Package subs is Tesea's subscription engine: TMDB pick -> follow ->
// missing-episode judgement -> candidate search/scoring with hard
// vetoes -> best-candidate hand-off, with retry backoff and a
// once-a-day brief.
//
// The engine only judges, scores and advances state. It never unlocks,
// transfers or archives anything itself: execution happens in the
// injected OnCandidate callback (nil by default = record only), and
// the wiring layer keeps that callback gated behind
// cloud_write_enabled, so points are never spent while the
// gate is closed. Likewise TMDB search, candidate sources and the
// library-episode lookup are injected; this package owns only the
// subscriptions / sub_candidates tables (migration v4).
package subs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cpx8906115/Tesee/core/drives"
	"github.com/cpx8906115/Tesee/core/tmdb"
	"github.com/cpx8906115/Tesee/internal/store"
)

// Subscription statuses.
const (
	StatusFollowing = "following"
	StatusDone      = "done"
	StatusPaused    = "paused"
)

// Candidate statuses.
const (
	CandidatePending  = "pending"
	CandidateAccepted = "accepted" // handed to OnCandidate successfully
	CandidateRejected = "rejected"
	CandidateDone     = "done"
)

// Media types.
const (
	MediaMovie = "movie"
	MediaTV    = "tv"
)

// SettingBriefSentDate records the local date (YYYY-MM-DD) the daily
// brief was last sent successfully; it is the brief's dedup key.
const SettingBriefSentDate = "subs_brief_sent_date"

var (
	ErrNotFound       = errors.New("subscription not found")
	ErrInvalid        = errors.New("invalid subscription")
	ErrAlreadyRunning = errors.New("subscription check already running")
	ErrNoSearcher     = errors.New("TMDB 搜索未配置")
	ErrNoBriefSender  = errors.New("brief sender not configured")
	// ErrCandidateDeferred is returned by OnCandidate when execution
	// is currently gated off (cloud_write_enabled=0, unlock gate
	// paused, budget exhausted, confirmation needed, source not
	// configured). The candidate stays pending and the subscription
	// does NOT back off as a failure: nothing went wrong, execution
	// is simply not allowed yet (parallel-running record-only mode).
	ErrCandidateDeferred = errors.New("candidate execution deferred by gate")
	// ErrCandidateDeferredPreSpend: deferred before any points
	// were spent (gate closed / needs confirmation / source not
	// configured). checkOne may then try the next candidate —
	// a paid candidate waiting for confirmation must not block
	// a free one behind it. Post-unlock deferrals (transfer
	// chain down) stay plain ErrCandidateDeferred and stop the
	// round, so a second candidate is never unlocked for the
	// same episodes.
	ErrCandidateDeferredPreSpend = fmt.Errorf("%w (pre-spend)", ErrCandidateDeferred)
)

// Subscription is one followed movie or TV season.
type Subscription struct {
	ID            int64  `json:"id"`
	Title         string `json:"title"`
	TmdbID        int64  `json:"tmdb_id"`
	MediaType     string `json:"media_type"` // movie|tv
	Year          int    `json:"year"`
	Season        int    `json:"season"` // tv only; 0 for movies
	TotalEpisodes int    `json:"total_episodes"`
	// EpisodeFrom/EpisodeTo bound the followed range (tv only,
	// 0 = unbounded): subscribe from episode N, or N..M.
	// Missing-episode judgement only counts inside the range.
	EpisodeFrom int    `json:"episode_from,omitempty"`
	EpisodeTo   int    `json:"episode_to,omitempty"`
	Status      string `json:"status"` // following|done|paused
	// Origin (schema v57): manual|hot|library — how the
	// subscription was created, shown as a badge on 8220.
	Origin string `json:"origin,omitempty"`
	// IncludeRegex / ExcludeRegex are optional per-subscription
	// candidate-title rules (RE2 syntax, case-sensitive unless
	// the pattern carries (?i)): a non-empty include pattern the
	// title does not match, or an exclude pattern it does match,
	// vetoes the candidate. An invalid pattern never vetoes —
	// it is ignored and surfaced as a debug warning instead
	// (see debug.go). Persisted in subscriptions.include_regex /
	// exclude_regex (schema v28, see MIGRATION-v28.md in this
	// package; the migration itself lands in internal/store).
	IncludeRegex  string     `json:"include_regex,omitempty"`
	ExcludeRegex  string     `json:"exclude_regex,omitempty"`
	LastCheckedAt *time.Time `json:"last_checked_at,omitempty"`
	NextCheckAt   *time.Time `json:"next_check_at,omitempty"`
	FailStreak    int        `json:"fail_streak"`
	WaitStreak    int        `json:"wait_streak,omitempty"`
	// Airing snapshot (transient, loaded from tmdb_tv_totals):
	// AiredEpisodes caps missing/inflight judgement so unaired
	// episodes never count as missing or failures. 0 = unknown.
	AiredEpisodes int    `json:"aired_episodes,omitempty"`
	NextAirDate   string `json:"next_air_date,omitempty"`
	// NextSeasonNo/NextEpisodeNo: TMDB next_episode_to_air,
	// exposed for cards/calendar (P0 A3 日历透出 next
	// season/episode). 0 = unknown.
	NextSeasonNo  int `json:"next_season_no,omitempty"`
	NextEpisodeNo int `json:"next_episode_no,omitempty"`
	// LastOutcome* (schema v55): classified verdict of the
	// most recent check, Chinese detail for cards/detail.
	LastOutcomeCode   string     `json:"last_outcome_code,omitempty"`
	LastOutcomeLabel  string     `json:"last_outcome_label,omitempty"`
	LastOutcomeDetail string     `json:"last_outcome_detail,omitempty"`
	LastOutcomeAt     *time.Time `json:"last_outcome_at,omitempty"`
	CreatedAt         time.Time  `json:"created_at"`
	UpdatedAt         time.Time  `json:"updated_at"`
	// Wall enrichment (ListEnriched only, not persisted): poster
	// proxy URL + library coverage for the 我的订阅 poster wall.
	Poster       string `json:"poster,omitempty"`
	HaveCount    int    `json:"have_count"`
	MissingCount int    `json:"missing_count"`
	// AcceptedPack (ListEnriched only): an accepted range0
	// whole pack is waiting for the 在途对账； ReconcileAt
	// is when that judgement happens, so the wall can say
	// 「已接受整包、等待入库对账」 instead of looking idle.
	AcceptedPack bool       `json:"accepted_pack,omitempty"`
	ReconcileAt  *time.Time `json:"reconcile_at,omitempty"`
	// Episode-level state (ListEnriched only, schema v47):
	// missing/inflight episodes with stuck reasons, the full
	// summary counts, and the earliest inflight deadline.
	Episodes        []EpisodeState  `json:"episodes,omitempty"`
	EpisodeSummary  *EpisodeSummary `json:"episode_summary,omitempty"`
	NextReconcileAt *time.Time      `json:"next_reconcile_at,omitempty"`
}

// Candidate is one scored resource found for a subscription. Vetoed
// candidates are persisted (so the judgement is auditable and the
// resource is not re-scored every run) but never ranked or offered.
type Candidate struct {
	ID          int64           `json:"id"`
	SubID       int64           `json:"sub_id"`
	Source      string          `json:"source"`
	ResourceKey string          `json:"resource_key"`
	Title       string          `json:"title"`
	Year        int             `json:"year"`
	Season      int             `json:"season"`
	EpisodeFrom int             `json:"episode_from"`
	EpisodeTo   int             `json:"episode_to"`
	Score       float64         `json:"score"`
	Vetoed      bool            `json:"vetoed"`
	VetoReason  string          `json:"veto_reason,omitempty"`
	Status      string          `json:"status"` // pending|accepted|rejected|done
	Points      int             `json:"points"`
	Detail      json.RawMessage `json:"detail,omitempty"`
	CreatedAt   time.Time       `json:"created_at"`
	UpdatedAt   time.Time       `json:"updated_at"`
	// Accept-time snapshot for range0 reconcile (schema v46):
	// missing count when the total is known, library have
	// count when it is not; -1 = no snapshot (legacy rows).
	AcceptedMissingCount int        `json:"-"`
	AcceptedHaveCount    int        `json:"-"`
	CooldownUntil        *time.Time `json:"cooldown_until,omitempty"`
	// Inflight-timeout recycling (schema v47): each expiry
	// bumps FailCount; at 3 the candidate is blacklisted and
	// never offered again.
	FailCount      int        `json:"fail_count,omitempty"`
	Blacklisted    bool       `json:"blacklisted,omitempty"`
	PaidNotifiedAt *time.Time `json:"-"`
}

// CandidateInput is what a CandidateSource returns: the raw resource,
// before scoring. EpisodeFrom/EpisodeTo may be 0 when unknown; the
// engine then tries to parse a range out of the title (E05, 第5集,
// 全12集, ...). Detail is opaque source data (slug, link, size, ...)
// carried through to OnCandidate.
type CandidateInput struct {
	Source      string          `json:"source"`
	ResourceKey string          `json:"resource_key"`
	Title       string          `json:"title"`
	Year        int             `json:"year"`
	Season      int             `json:"season"`
	EpisodeFrom int             `json:"episode_from"`
	EpisodeTo   int             `json:"episode_to"`
	Points      int             `json:"points"`
	Detail      json.RawMessage `json:"detail,omitempty"`
	// IdentityConfirmed: the source verified this resource is
	// the subscribed work by TMDB id (radar post carrying the
	// same TMDB id), so title similarity scores as exact even
	// when the post title is an English/regional alias. Year /
	// season / episode-range / regex vetoes still apply.
	IdentityConfirmed bool `json:"-"`
	// Aliases are the subscription's known alternative titles
	// (TMDB alternative titles); scoring takes the best title
	// similarity over Title vs the subscription title and each
	// alias, so an alias-titled candidate is not buried.
	Aliases []string `json:"-"`
}

// TMDBResult is one TMDB search hit, normalized by the injected
// Searcher. Season/TotalEpisodes are filled when the searcher knows
// them (e.g. a details lookup); zero means unknown.
type TMDBResult struct {
	ID            int64  `json:"id"`
	Title         string `json:"title"`
	Year          int    `json:"year"`
	MediaType     string `json:"media_type"` // movie|tv
	TotalEpisodes int    `json:"total_episodes"`
	Season        int    `json:"season"`
	EpisodeFrom   int    `json:"episode_from,omitempty"`
	EpisodeTo     int    `json:"episode_to,omitempty"`
	// Display fields for the 选片 search cards (2026-12-23:
	// 搜索列出媒体信息包括海报，然后订阅). Poster is a
	// same-origin proxy URL; empty when TMDB has no poster.
	Poster        string  `json:"poster,omitempty"`
	Rating        float64 `json:"rating,omitempty"`
	VoteCount     int     `json:"vote_count,omitempty"`
	Overview      string  `json:"overview,omitempty"`
	OriginalTitle string  `json:"original_title,omitempty"`
	Date          string  `json:"date,omitempty"` // release / first-air date
	// Library/subscription state for the search cards
	// (2026-12-23 follow-up): without it an already-owned or
	// already-subscribed hit looked identical to a fresh one,
	// and re-subscribing a complete in-library season created
	// a following row with unknown total that could re-search
	// (and re-unlock) episodes already owned. Subscribed is
	// any-season (movie: the film); SubscribedSeasons is the
	// TV detail the card needs to offer the next season.
	InLibrary         bool  `json:"in_library,omitempty"`
	Subscribed        bool  `json:"subscribed,omitempty"`
	SubscribedSeasons []int `json:"subscribed_seasons,omitempty"`
	// SubscribedSeasonStatus: season -> following|paused|done
	// (movie: key 0). A paused/done row re-subscribing through
	// Create reactivates it, so the card must not block those
	// seasons like a following one — done rows had no resume
	// path at all (card blocked, wall had no button).
	SubscribedSeasonStatus map[int]string `json:"subscribed_season_status,omitempty"`
}

// Searcher is the injected TMDB search (wiring adapts
// mediaserver.TMDBClient). mediaType is movie|tv, or "" for both.
type Searcher interface {
	SearchTMDB(ctx context.Context, query, mediaType string) ([]TMDBResult, error)
}

// SearcherFunc adapts a plain func to Searcher.
type SearcherFunc func(ctx context.Context, query, mediaType string) ([]TMDBResult, error)

func (f SearcherFunc) SearchTMDB(ctx context.Context, query, mediaType string) ([]TMDBResult, error) {
	return f(ctx, query, mediaType)
}

// CandidateSource searches one or more resource sources (HDHaven,
// 聚影, PT, ...) for a subscription's missing episodes. It only
// searches; unlocking is OnCandidate's job.
type CandidateSource interface {
	SearchCandidates(ctx context.Context, sub Subscription, missing []int) ([]CandidateInput, error)
}

// CandidateSourceFunc adapts a plain func to CandidateSource.
type CandidateSourceFunc func(ctx context.Context, sub Subscription, missing []int) ([]CandidateInput, error)

func (f CandidateSourceFunc) SearchCandidates(ctx context.Context, sub Subscription, missing []int) ([]CandidateInput, error) {
	return f(ctx, sub, missing)
}

// LibraryEpisodesFunc reports which episodes of (tmdbID, season) are
// already in the library. Wiring adapts the items table. For movies
// season is 0 and any positive episode number means "present"
// (conventionally []int{1}).
type LibraryEpisodesFunc func(ctx context.Context, tmdbID int64, season int) ([]int, error)

// OnCandidateFunc receives the best usable candidate. It is the only
// execution path (unlock/transfer); nil means record-only. Returning
// an error leaves the candidate pending and backs the subscription
// off as a failure. On success the candidate is marked accepted and
// is not offered again.
type OnCandidateFunc func(ctx context.Context, sub Subscription, cand Candidate) error

// BriefSender delivers the daily brief text (e.g. via Telegram).
type BriefSenderFunc func(ctx context.Context, text string) error

// ShareTransferFunc executes one direct-link candidate (source
// "radar": the share/resource link is already visible, no unlock
// search needed). panType is the link kind (115/guangya share,
// or hdhaven/jying resource page). It is only called behind
// the cloud_write_enabled gate; implementations must still honour
// the direct points caps for resource pages (confirmed=false
// semantics) and return ErrCandidateDeferred when execution needs
// confirmation or is not configured, so the candidate stays
// pending without counting a subscription failure. Nil means
// radar candidates are record-only.
type ShareTransferFunc func(ctx context.Context, title, link, panType, accessCode string) error

// SharePreviewFunc reads a share's recursive tree for candidate
// 选集预览 (A4). Read-only; implementations build the drive
// client from settings login state. Nil = preview unavailable.
type SharePreviewFunc func(ctx context.Context, panType, link, accessCode string) (drives.ShareTree, error)

// SelectedTransferRequest is one 选集转存 execution. SelectedIDs
// were validated against a fresh tree by the engine; the
// implementation re-validates in the drive layer and keys its
// transfer_records idempotency on the selection hash.
type SelectedTransferRequest struct {
	Title       string
	Link        string
	PanType     string
	AccessCode  string
	SelectedIDs []string
	CandidateID int64
	SubID       int64
}

// SelectedTransferResult mirrors the transfer outcome without
// importing the executor package. Status: ok|exists|deferred|failed.
type SelectedTransferResult struct {
	OK          bool
	Status      string
	Message     string
	TargetDir   string
	LandedNames []string
	Reused      bool
	IdemKey     string
}

// ShareTransferSelectedFunc executes a manual 选集转存.
type ShareTransferSelectedFunc func(ctx context.Context, req SelectedTransferRequest) (SelectedTransferResult, error)

// ShareAutoTransferFunc executes the automatic 只转缺集 path
// for one unlocked/radar share link: preview, annotate against
// missing/have, transfer only missing episodes when flat, else
// whole-pack fallback with an explicit note in Message.
type ShareAutoTransferFunc func(ctx context.Context, req SelectedTransferRequest,
	season int, missing, have []int) (SelectedTransferResult, error)

// Options bundles the injected dependencies. Every field is optional;
// a zero Options engine can CRUD and judge missing episodes against
// an empty library, but cannot search TMDB or resources.
type Options struct {
	Searcher        Searcher
	Source          CandidateSource
	LibraryEpisodes LibraryEpisodesFunc
	OnCandidate     OnCandidateFunc
	BriefSender     BriefSenderFunc
	// PaidConfirmNotifier is called once per candidate when a
	// paid candidate is deferred for confirmation/budget (C3).
	PaidConfirmNotifier func(ctx context.Context, sub Subscription, cand Candidate) error
	// ShareTransfer executes radar direct-link candidates through
	// the self-wired OnCandidate, and share links obtained by
	// unlocking a subscription candidate (115/光鸭). Ignored
	// when OnCandidate is injected explicitly.
	ShareTransfer ShareTransferFunc
	// A4 选集 paths (preview / manual selected / auto
	// missing-only). Nil keeps whole-pack behaviour.
	SharePreview          SharePreviewFunc
	ShareTransferSelected ShareTransferSelectedFunc
	ShareAutoTransfer     ShareAutoTransferFunc
	// MagnetAdd executes a magnet link obtained by unlocking a
	// subscription candidate (qBittorrent, category tesee, so
	// the qb-archive pipeline ingests it). Already-present must
	// be reported as success by the implementation.
	MagnetAdd func(ctx context.Context, magnet string) error

	// SourceWeights overrides/adds per-source score bonuses
	// (clamped to [-10, 15]). See DefaultSourceWeights.
	SourceWeights map[string]float64
	// MinScore is the score a candidate needs before it is offered
	// to OnCandidate. 0 uses the default (60); negative disables
	// the threshold. Candidates below it are still recorded.
	MinScore float64
	// CheckInterval is the recheck delay after a successful check
	// that found usable candidates. 0 uses 6h.
	CheckInterval time.Duration
	// BatchLimit caps subscriptions processed per RunOnce. 0 uses 100.
	BatchLimit int

	// Now overrides the clock (tests).
	Now func() time.Time
	// Jitter transforms a backoff delay before it is applied
	// (tests inject identity). Default adds up to +10% random.
	Jitter func(time.Duration) time.Duration
	// Location is the timezone for the brief's local date.
	// Default Asia/Shanghai, falling back to time.Local.
	Location *time.Location
}

const (
	defaultMinScore      = 60.0
	defaultCheckInterval = 6 * time.Hour
	defaultBatchLimit    = 100

	// Backoff bounds: first retry after 30m, doubling, capped 24h.
	backoffBase = 30 * time.Minute
	backoffMax  = 24 * time.Hour
)

// Engine is the subscription engine. Safe for concurrent use;
// RunOnce and SendDailyBrief are additionally mutually exclusive
// with themselves (a second concurrent RunOnce gets
// ErrAlreadyRunning instead of double-checking, mirroring the
// scheduler rule that restarts/redeploys must not duplicate work).
type Engine struct {
	pool     *pgxpool.Pool
	settings *store.Settings
	opts     Options
	wiring   *cloudWiring // batch-6 default source/unlock wiring, if used

	runMu   sync.Mutex
	briefMu sync.Mutex
}

// New builds an engine over the store pool. settings may be nil only
// if the daily brief is never used.
//
// Batch-6 wiring: when settings is present and the caller did not
// inject Source/OnCandidate, the engine self-wires the production
// candidate sources (HDHaven/聚影 search from settings secrets)
// and the gated unlock hand-off (cloud_write_enabled + unlock gate,
// both gated, so a closed gate stays record-only).
// Explicitly injected Source/OnCandidate always win (tests).
func New(st *store.Store, settings *store.Settings, opts Options) *Engine {
	e := &Engine{pool: st.Pool(), settings: settings, opts: opts}
	if settings != nil && (opts.Source == nil || opts.OnCandidate == nil ||
		opts.ShareAutoTransfer != nil) {
		e.wiring = newCloudWiring(st.Pool(), settings)
		e.wiring.shareTransfer = opts.ShareTransfer
		e.wiring.shareAutoTransfer = opts.ShareAutoTransfer
		e.wiring.magnetAdd = opts.MagnetAdd
		if e.opts.Source == nil {
			e.opts.Source = e.wiring
		}
		if e.opts.OnCandidate == nil {
			e.opts.OnCandidate = e.wiring.OnCandidate
		}
	}
	return e
}

func (e *Engine) now() time.Time {
	if e.opts.Now != nil {
		return e.opts.Now()
	}
	return time.Now()
}

func (e *Engine) jitter(d time.Duration) time.Duration {
	if e.opts.Jitter != nil {
		if j := e.opts.Jitter(d); j > 0 {
			return j
		}
		return d
	}
	// Up to +10%, so many subscriptions failing together (source
	// down) do not all retry in the same minute.
	return d + time.Duration(rand.Float64()*float64(d)/10)
}

func (e *Engine) location() *time.Location {
	if e.opts.Location != nil {
		return e.opts.Location
	}
	if loc, err := time.LoadLocation("Asia/Shanghai"); err == nil {
		return loc
	}
	return time.Local
}

func (e *Engine) minScore() float64 {
	if e.opts.MinScore == 0 {
		return defaultMinScore
	}
	return e.opts.MinScore
}

func (e *Engine) checkInterval() time.Duration {
	if e.opts.CheckInterval > 0 {
		return e.opts.CheckInterval
	}
	return defaultCheckInterval
}

// BackoffDelay is the retry delay for a failure streak (streak >= 1):
// 30m, 1h, 2h, 4h, 8h, 16h, then capped at 24h. Pure; jitter is
// applied by the engine on top.
func BackoffDelay(streak int) time.Duration {
	if streak < 1 {
		streak = 1
	}
	d := backoffBase
	for i := 1; i < streak && d < backoffMax; i++ {
		d *= 2
	}
	if d > backoffMax {
		d = backoffMax
	}
	return d
}

// --- validation / normalization -------------------------------------------

func normalizeSub(s *Subscription) error {
	s.Title = strings.TrimSpace(s.Title)
	// Regex rules are only trimmed, never validated here: an
	// invalid pattern must not block saving the subscription nor
	// veto candidates — scoring ignores it and debug reports it.
	s.IncludeRegex = strings.TrimSpace(s.IncludeRegex)
	s.ExcludeRegex = strings.TrimSpace(s.ExcludeRegex)
	if s.Title == "" {
		return fmt.Errorf("%w: 缺少标题", ErrInvalid)
	}
	if s.MediaType == "" {
		if s.Season > 0 || s.TotalEpisodes > 1 {
			s.MediaType = MediaTV
		} else {
			s.MediaType = MediaMovie
		}
	}
	if s.MediaType != MediaMovie && s.MediaType != MediaTV {
		return fmt.Errorf("%w: media_type must be movie|tv", ErrInvalid)
	}
	if s.Status == "" {
		s.Status = StatusFollowing
	}
	switch s.Status {
	case StatusFollowing, StatusDone, StatusPaused:
	default:
		return fmt.Errorf("%w: status must be following|done|paused", ErrInvalid)
	}
	if s.MediaType == MediaTV && s.Season <= 0 {
		s.Season = 1
	}
	if s.EpisodeFrom < 0 || s.EpisodeTo < 0 ||
		(s.EpisodeFrom > 0 && s.EpisodeTo > 0 && s.EpisodeTo < s.EpisodeFrom) {
		return fmt.Errorf("%w: 集数范围不对（E%d-E%d）", ErrInvalid, s.EpisodeFrom, s.EpisodeTo)
	}
	if s.MediaType == MediaMovie {
		s.Season = 0
		s.EpisodeFrom, s.EpisodeTo = 0, 0
		if s.TotalEpisodes <= 0 {
			s.TotalEpisodes = 1
		}
	}
	switch s.Origin {
	case "", "manual", "hot", "library":
		if s.Origin == "" {
			s.Origin = "manual"
		}
	default:
		return fmt.Errorf("%w: origin must be manual|hot|library", ErrInvalid)
	}
	if s.Year < 0 || s.TotalEpisodes < 0 || s.TmdbID < 0 {
		return fmt.Errorf("%w: negative year/total_episodes/tmdb_id", ErrInvalid)
	}
	return nil
}

// --- CRUD -------------------------------------------------------------------

// subCols requires schema v28 (include_regex/exclude_regex, see
// MIGRATION-v28.md): do not deploy this package against a v27
// database — every subscription query would fail on the missing
// columns.
const subCols = `id, title, tmdb_id, media_type, year, season, total_episodes,
	status, last_checked_at, next_check_at, fail_streak, created_at, updated_at,
	include_regex, exclude_regex, episode_from, episode_to, wait_streak,
	last_outcome_code, last_outcome_detail, last_outcome_at, origin`

func scanSub(row pgx.Row) (Subscription, error) {
	var s Subscription
	err := row.Scan(&s.ID, &s.Title, &s.TmdbID, &s.MediaType, &s.Year,
		&s.Season, &s.TotalEpisodes, &s.Status, &s.LastCheckedAt,
		&s.NextCheckAt, &s.FailStreak, &s.CreatedAt, &s.UpdatedAt,
		&s.IncludeRegex, &s.ExcludeRegex, &s.EpisodeFrom, &s.EpisodeTo, &s.WaitStreak,
		&s.LastOutcomeCode, &s.LastOutcomeDetail, &s.LastOutcomeAt, &s.Origin)
	if err == nil && s.LastOutcomeCode != "" {
		s.LastOutcomeLabel = OutcomeLabel(s.LastOutcomeCode)
	}
	return s, err
}

// Create inserts a subscription directly, deduplicated: the same
// work+season (tmdb_id>0: tmdb/media_type/season; otherwise
// normalized title/media_type/season/year) returns the existing
// row instead of creating a duplicate that would double-search
// and double-offer candidates. A following request reactivates a
// paused/done row (the user clicking 订阅 again means follow it).
// The check+insert runs under an advisory lock so concurrent
// creates (double click, discover re-enable race) cannot both
// insert. A following subscription is due immediately unless the
// caller set next_check_at. Regex rules: a deduplicated create
// carrying a non-empty include/exclude rule updates the existing
// row's rules (both, as provided) so re-subscribing with a rule
// takes effect; an empty rule leaves the stored rules untouched
// (TMDB/hot re-subscribes must not wipe them) — clearing a rule
// goes through Update.
func (e *Engine) Create(ctx context.Context, s Subscription) (Subscription, error) {
	if err := normalizeSub(&s); err != nil {
		return Subscription{}, err
	}
	var next any
	if s.NextCheckAt != nil {
		next = *s.NextCheckAt
	} else if s.Status == StatusFollowing {
		next = e.now()
	}
	tx, err := e.pool.Begin(ctx)
	if err != nil {
		return Subscription{}, err
	}
	defer tx.Rollback(ctx)
	// Lock identity must match the existing-row identity below:
	// with a TMDB id that is tmdb+media+season only — including
	// title/year let concurrent creates with different titles
	// take different locks and insert duplicates.
	identity := fmt.Sprintf("subs-create:%d:%s:%d:%s:%d",
		s.TmdbID, s.MediaType, s.Season,
		strings.ToLower(strings.TrimSpace(s.Title)), s.Year)
	if s.TmdbID > 0 {
		identity = fmt.Sprintf("subs-create:%d:%s:%d",
			s.TmdbID, s.MediaType, s.Season)
	}
	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, identity); err != nil {
		return Subscription{}, err
	}
	existing, err := scanSub(tx.QueryRow(ctx, `
SELECT `+subCols+` FROM subscriptions
WHERE media_type=$2 AND season=$3
  AND CASE WHEN $1 > 0 THEN tmdb_id=$1
           ELSE tmdb_id=0 AND lower(btrim(title))=lower(btrim($4)) AND year=$5 END
ORDER BY id LIMIT 1`, s.TmdbID, s.MediaType, s.Season, s.Title, s.Year))
	if err == nil {
		reactivate := s.Status == StatusFollowing && existing.Status != StatusFollowing
		rulesProvided := s.IncludeRegex != "" || s.ExcludeRegex != ""
		rangeProvided := s.EpisodeFrom > 0 || s.EpisodeTo > 0
		// A row created before its season total was known
		// (search hits carried total=0) adopts the total a
		// later create learned from TMDB details; without it
		// missing judgement stayed nil forever (never
		// complete, owned episodes re-searched).
		totalBackfill := s.TotalEpisodes > 0 && existing.TotalEpisodes <= 0
		if reactivate || rulesProvided || rangeProvided || totalBackfill {
			existing, err = scanSub(tx.QueryRow(ctx, `
UPDATE subscriptions SET
  status=CASE WHEN $5 THEN 'following' ELSE status END,
  fail_streak=CASE WHEN $5 THEN 0 ELSE fail_streak END,
  total_episodes=CASE WHEN $11 THEN $10 ELSE total_episodes END,
  next_check_at=CASE WHEN $5 THEN COALESCE($2, now())
    WHEN ($6 OR $7 OR $11) AND status='following' THEN now() ELSE next_check_at END,
  include_regex=CASE WHEN $6 THEN $3 ELSE include_regex END,
  exclude_regex=CASE WHEN $6 THEN $4 ELSE exclude_regex END,
  episode_from=CASE WHEN $7 THEN $8 ELSE episode_from END,
  episode_to=CASE WHEN $7 THEN $9 ELSE episode_to END,
  updated_at=now()
WHERE id=$1 RETURNING `+subCols,
				existing.ID, next, s.IncludeRegex, s.ExcludeRegex,
				reactivate, rulesProvided, rangeProvided, s.EpisodeFrom, s.EpisodeTo,
				s.TotalEpisodes, totalBackfill))
			if err != nil {
				return Subscription{}, err
			}
		}
		if err := tx.Commit(ctx); err != nil {
			return Subscription{}, err
		}
		return existing, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return Subscription{}, err
	}
	created, err := scanSub(tx.QueryRow(ctx, `
INSERT INTO subscriptions(title, tmdb_id, media_type, year, season,
	total_episodes, status, next_check_at, include_regex, exclude_regex,
	episode_from, episode_to, origin)
VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)
RETURNING `+subCols,
		s.Title, s.TmdbID, s.MediaType, s.Year, s.Season,
		s.TotalEpisodes, s.Status, next, s.IncludeRegex, s.ExcludeRegex,
		s.EpisodeFrom, s.EpisodeTo, s.Origin))
	if err != nil {
		return Subscription{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Subscription{}, err
	}
	return created, nil
}

// CreateFromTMDB builds a subscription from a TMDB search hit the
// user picked. Season defaults to 1 for TV when the hit carries
// none; the card may carry any season the user picked. For TV the
// season total is resolved from TMDB details here — search hits
// never carry it, and a total=0 row judges missing as nil
// (unknown): it never completes and its candidate offer ignores
// episodes already in the library, so re-subscribing an owned
// season could re-unlock it. A details failure (other than a dead
// id) does not block subscribing; the daily totals refresh now
// also covers subscription-only series and backfills later.
func (e *Engine) CreateFromTMDB(ctx context.Context, r TMDBResult) (Subscription, error) {
	if r.Season < 0 {
		return Subscription{}, fmt.Errorf("%w: 季号不对", ErrInvalid)
	}
	if r.MediaType == MediaTV && r.ID > 0 && e.settings != nil {
		season := r.Season
		if season <= 0 {
			season = 1
		}
		if client := tmdb.FromSettings(ctx, e.settings); client != nil {
			meta, err := client.Details(ctx, MediaTV, r.ID)
			switch {
			case err == nil:
				found := false
				for _, sn := range meta.Seasons {
					if sn.SeasonNumber == season {
						found = true
						if sn.EpisodeCount > 0 {
							r.TotalEpisodes = sn.EpisodeCount
						}
					}
				}
				if len(meta.Seasons) > 0 && !found {
					// Not a hard reject: discover's Douban
					// path derives the season from the title
					// （第2季） while TMDB may carry that season
					// as its own 1-season entry — rejecting
					// would break a subscribe that worked.
					// Total stays unknown; totals sync judges
					// only seasons TMDB knows.
					slog.Default().Warn("subs: 订阅季号不在 TMDB 季列表内，总集数按未知处理",
						"tmdb", r.ID, "season", season, "total_seasons", meta.TotalSeasons)
				}
				e.cacheTVTotals(ctx, r.ID, meta)
				// A3: cache this season's airdates so the
				// calendar shows real air events at once.
				e.cacheEpisodeAirdates(ctx, client, r.ID, season)
				if meta.NextEpisodeSeason > 0 &&
					meta.NextEpisodeSeason != season {
					e.cacheEpisodeAirdates(ctx, client, r.ID,
						meta.NextEpisodeSeason)
				}
			case errors.Is(err, tmdb.ErrNotFound):
				return Subscription{}, fmt.Errorf(
					"%w: TMDB 条目不存在，可能已合并或删除", ErrInvalid)
			default:
				slog.Default().Warn("subs: 订阅时拉 TMDB 详情补总集数失败，先按未知总集数订阅",
					"tmdb", r.ID, "err", err)
			}
		}
	}
	return e.Create(ctx, Subscription{
		Title: r.Title, TmdbID: r.ID, MediaType: r.MediaType,
		Year: r.Year, Season: r.Season, TotalEpisodes: r.TotalEpisodes,
		EpisodeFrom: r.EpisodeFrom, EpisodeTo: r.EpisodeTo,
		Status: StatusFollowing,
	})
}

// cacheTVTotals upserts one series into tmdb_tv_totals (same shape
// as RefreshGapTotals) so SyncSubscriptionTotals / tmdbReturning
// see a search-subscribed show before it enters the library.
func (e *Engine) cacheTVTotals(ctx context.Context, tmdbID int64, meta *tmdb.Meta) {
	seasons := map[string]int{}
	for _, sn := range meta.Seasons {
		if sn.SeasonNumber > 0 && sn.EpisodeCount > 0 {
			seasons[fmt.Sprint(sn.SeasonNumber)] = sn.EpisodeCount
		}
	}
	raw, _ := json.Marshal(seasons)
	if _, err := e.pool.Exec(ctx, `
INSERT INTO tmdb_tv_totals(tmdb_id,title,status,total_episodes,seasons,fetched_at,
  next_air_date,next_season_no,next_episode_no)
VALUES($1,$2,$3,$4,$5,now(),$6,$7,$8)
ON CONFLICT(tmdb_id) DO UPDATE SET title=EXCLUDED.title,
  status=EXCLUDED.status,total_episodes=EXCLUDED.total_episodes,
  seasons=EXCLUDED.seasons,fetched_at=now(),
  next_air_date=EXCLUDED.next_air_date,
  next_season_no=EXCLUDED.next_season_no,
  next_episode_no=EXCLUDED.next_episode_no`,
		tmdbID, meta.Title, meta.Status, meta.TotalEpisodes, raw,
		meta.NextEpisodeAirDate, meta.NextEpisodeSeason, meta.NextEpisodeNumber); err != nil {
		slog.Default().Warn("subs: 缓存 TMDB 总集数失败", "tmdb", tmdbID, "err", err)
	}
}

// SearchTMDB passes through to the injected searcher (选片) and
// marks each hit's in-library / subscribed state for the card.
// An empty query never reaches TMDB (it answered an English
// 422 the UI showed raw).
func (e *Engine) SearchTMDB(ctx context.Context, query, mediaType string) ([]TMDBResult, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, fmt.Errorf("%w: 请输入关键词", ErrInvalid)
	}
	if e.opts.Searcher == nil {
		return nil, ErrNoSearcher
	}
	out, err := e.opts.Searcher.SearchTMDB(ctx, query, mediaType)
	if out == nil {
		out = []TMDBResult{}
	}
	if err != nil {
		return out, err
	}
	if err := e.markSearchState(ctx, out); err != nil {
		return nil, err
	}
	return out, nil
}

// markSearchState fills InLibrary/Subscribed(/Seasons) on search
// hits with two batch queries keyed by media_type+tmdb_id (the
// movie/tv id spaces overlap). A query failure is an error, never
// a fake all-false (discover flags口径).
func (e *Engine) markSearchState(ctx context.Context, out []TMDBResult) error {
	ids := make([]int64, 0, len(out))
	seen := map[int64]bool{}
	for _, r := range out {
		if r.ID > 0 && !seen[r.ID] {
			seen[r.ID] = true
			ids = append(ids, r.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	type key struct {
		mediaType string
		id        int64
	}
	inLib := map[key]bool{}
	rows, err := e.pool.Query(ctx, `
SELECT type, tmdb_id FROM items
WHERE tmdb_id = ANY($1) AND type IN ('movie','series') AND missing_rounds=0`, ids)
	if err != nil {
		return fmt.Errorf("在库状态查询失败: %w", err)
	}
	for rows.Next() {
		var typ string
		var id int64
		if err := rows.Scan(&typ, &id); err != nil {
			rows.Close()
			return fmt.Errorf("在库状态查询失败: %w", err)
		}
		mt := MediaTV
		if typ == "movie" {
			mt = MediaMovie
		}
		inLib[key{mt, id}] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("在库状态查询失败: %w", err)
	}
	subSeasons := map[key][]int{}
	subStatus := map[key]map[int]string{}
	rows, err = e.pool.Query(ctx, `
SELECT media_type, tmdb_id, season, status FROM subscriptions
WHERE tmdb_id = ANY($1) ORDER BY season`, ids)
	if err != nil {
		return fmt.Errorf("订阅状态查询失败: %w", err)
	}
	for rows.Next() {
		var mt string
		var id int64
		var season int
		var status string
		if err := rows.Scan(&mt, &id, &season, &status); err != nil {
			rows.Close()
			return fmt.Errorf("订阅状态查询失败: %w", err)
		}
		k := key{mt, id}
		subSeasons[k] = append(subSeasons[k], season)
		if subStatus[k] == nil {
			subStatus[k] = map[int]string{}
		}
		subStatus[k][season] = status
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("订阅状态查询失败: %w", err)
	}
	for i := range out {
		k := key{out[i].MediaType, out[i].ID}
		out[i].InLibrary = inLib[k]
		if seasons, ok := subSeasons[k]; ok {
			out[i].Subscribed = true
			out[i].SubscribedSeasonStatus = subStatus[k]
			if out[i].MediaType == MediaTV {
				out[i].SubscribedSeasons = seasons
			}
		}
	}
	return nil
}

// Get returns one subscription or ErrNotFound.
func (e *Engine) Get(ctx context.Context, id int64) (Subscription, error) {
	s, err := scanSub(e.pool.QueryRow(ctx,
		`SELECT `+subCols+` FROM subscriptions WHERE id=$1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return Subscription{}, ErrNotFound
	}
	return s, err
}

// List returns subscriptions, optionally filtered by status ("" =
// all), newest first.
func (e *Engine) List(ctx context.Context, status string) ([]Subscription, error) {
	rows, err := e.pool.Query(ctx, `
SELECT `+subCols+` FROM subscriptions
WHERE ($1='' OR status=$1) ORDER BY created_at DESC, id DESC`, status)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Subscription{}
	for rows.Next() {
		s, err := scanSub(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// Update rewrites the editable fields of a subscription (regex
// rules included: empty clears them). Check bookkeeping
// (last/next/fail_streak) is engine-owned and untouched, except
// that resuming a paused/done subscription to following makes it
// due immediately when no next check is scheduled. A rule change
// applies to the candidate pool at offer time (bestOfferable
// re-checks the regex), so tightening a rule excludes already
// persisted candidates without waiting for a re-search.
func (e *Engine) Update(ctx context.Context, s Subscription) (Subscription, error) {
	if s.ID <= 0 {
		return Subscription{}, fmt.Errorf("%w: id is required", ErrInvalid)
	}
	if err := normalizeSub(&s); err != nil {
		return Subscription{}, err
	}
	out, err := scanSub(e.pool.QueryRow(ctx, `
UPDATE subscriptions SET title=$2, tmdb_id=$3, media_type=$4, year=$5,
	season=$6, total_episodes=$7,
	-- Editing the episode range of a done subscription (the
	-- 集数 button sends status back unchanged) reopens it:
	-- widening the range must resume following, and the next
	-- check re-completes it if the new range is already齐.
	status=CASE WHEN status='done' AND $8='done'
		AND (episode_from IS DISTINCT FROM $12
			OR episode_to IS DISTINCT FROM $13)
		THEN 'following' ELSE $8 END,
	fail_streak=CASE WHEN status='done' AND $8='done'
		AND (episode_from IS DISTINCT FROM $12
			OR episode_to IS DISTINCT FROM $13)
		THEN 0 ELSE fail_streak END,
	include_regex=$10, exclude_regex=$11,
	episode_from=$12, episode_to=$13,
	next_check_at=CASE WHEN ($8='following' AND (next_check_at IS NULL
		OR include_regex IS DISTINCT FROM $10
		OR exclude_regex IS DISTINCT FROM $11
		OR episode_from IS DISTINCT FROM $12
		OR episode_to IS DISTINCT FROM $13))
		OR (status='done' AND $8='done'
			AND (episode_from IS DISTINCT FROM $12
				OR episode_to IS DISTINCT FROM $13))
		THEN $9 ELSE next_check_at END,
	updated_at=now()
WHERE id=$1 RETURNING `+subCols,
		s.ID, s.Title, s.TmdbID, s.MediaType, s.Year, s.Season,
		s.TotalEpisodes, s.Status, e.now(), s.IncludeRegex, s.ExcludeRegex,
		s.EpisodeFrom, s.EpisodeTo))
	if errors.Is(err, pgx.ErrNoRows) {
		return Subscription{}, ErrNotFound
	}
	return out, err
}

// SetStatus pauses/resumes/completes a subscription. Resuming to
// following clears the failure streak and makes it due now.
func (e *Engine) SetStatus(ctx context.Context, id int64, status string) (Subscription, error) {
	switch status {
	case StatusFollowing, StatusDone, StatusPaused:
	default:
		return Subscription{}, fmt.Errorf("%w: status must be following|done|paused", ErrInvalid)
	}
	out, err := scanSub(e.pool.QueryRow(ctx, `
UPDATE subscriptions SET status=$2,
	fail_streak=CASE WHEN $2='following' THEN 0 ELSE fail_streak END,
	next_check_at=CASE WHEN $2='following' THEN $3
		WHEN $2='done' THEN NULL ELSE next_check_at END,
	updated_at=now()
WHERE id=$1 RETURNING `+subCols, id, status, e.now()))
	if errors.Is(err, pgx.ErrNoRows) {
		return Subscription{}, ErrNotFound
	}
	return out, err
}

// Delete removes a subscription and (via FK cascade) its candidates.
func (e *Engine) Delete(ctx context.Context, id int64) error {
	tag, err := e.pool.Exec(ctx, `DELETE FROM subscriptions WHERE id=$1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteAll removes every subscription in one statement
// (一键清空, 2026-12-17). Candidates cascade; the hot
// auto-subscribe seen ledger is untouched, so cleared hot
// titles are not recreated by the next daily sync.
func (e *Engine) DeleteAll(ctx context.Context) (int64, error) {
	tag, err := e.pool.Exec(ctx, `DELETE FROM subscriptions`)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// --- candidates -------------------------------------------------------------

const candCols = `id, sub_id, source, resource_key, title, year, season,
	episode_from, episode_to, score, vetoed, veto_reason, status, points,
	detail, created_at, updated_at, accepted_missing_count,
	accepted_have_count, cooldown_until, fail_count, blacklisted, paid_notified_at`

func scanCand(row pgx.Row) (Candidate, error) {
	var c Candidate
	var detail []byte
	err := row.Scan(&c.ID, &c.SubID, &c.Source, &c.ResourceKey, &c.Title,
		&c.Year, &c.Season, &c.EpisodeFrom, &c.EpisodeTo, &c.Score,
		&c.Vetoed, &c.VetoReason, &c.Status, &c.Points, &detail,
		&c.CreatedAt, &c.UpdatedAt, &c.AcceptedMissingCount,
		&c.AcceptedHaveCount, &c.CooldownUntil, &c.FailCount, &c.Blacklisted, &c.PaidNotifiedAt)
	if len(detail) > 0 {
		c.Detail = json.RawMessage(detail)
	}
	return c, err
}

// ListCandidates returns a subscription's candidates best-first.
// Vetoed candidates sort last and are omitted unless includeVetoed.
func (e *Engine) ListCandidates(ctx context.Context, subID int64, includeVetoed bool) ([]Candidate, error) {
	rows, err := e.pool.Query(ctx, `
SELECT `+candCols+` FROM sub_candidates
WHERE sub_id=$1 AND ($2 OR NOT vetoed)
ORDER BY vetoed ASC, score DESC, points ASC, id ASC`, subID, includeVetoed)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Candidate{}
	for rows.Next() {
		c, err := scanCand(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// SetCandidateStatus moves a candidate between
// pending|accepted|rejected|done (e.g. wiring marks done after
// archive, or the user rejects a wrong resource so it is never
// offered again).
func (e *Engine) SetCandidateStatus(ctx context.Context, id int64, status string) (Candidate, error) {
	switch status {
	case CandidatePending, CandidateAccepted, CandidateRejected, CandidateDone:
	default:
		return Candidate{}, fmt.Errorf("%w: candidate status must be pending|accepted|rejected|done", ErrInvalid)
	}
	c, err := scanCand(e.pool.QueryRow(ctx, `
UPDATE sub_candidates SET status=$2, updated_at=now()
WHERE id=$1 RETURNING `+candCols, id, status))
	if errors.Is(err, pgx.ErrNoRows) {
		return Candidate{}, ErrNotFound
	}
	return c, err
}

// UpsertCandidates scores inputs against the subscription's missing
// episodes and persists them, deduplicated on
// (sub_id, source, resource_key): re-finding a resource refreshes its
// score/veto/points/detail but preserves its status, so a rejected or
// already-accepted resource is never resurrected to pending. Inputs
// without source/resource_key are skipped. Returns the persisted
// rows in input order.
func (e *Engine) UpsertCandidates(ctx context.Context, sub Subscription, missing []int, inputs []CandidateInput) ([]Candidate, error) {
	tx, err := e.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	weights := e.loadScoreWeights(ctx)
	out := []Candidate{}
	seen := map[string]int{} // source\x00key -> index in out
	for _, in := range inputs {
		in.Source = strings.TrimSpace(in.Source)
		in.ResourceKey = strings.TrimSpace(in.ResourceKey)
		if in.Source == "" || in.ResourceKey == "" {
			continue
		}
		in = fillFromTitle(in)
		score, vetoed, reason := e.scoreWithWeights(sub, in, missing, weights)
		detail := in.Detail
		if len(detail) == 0 {
			detail = json.RawMessage(`{}`)
		}
		c, err := scanCand(tx.QueryRow(ctx, `
INSERT INTO sub_candidates(sub_id, source, resource_key, title, year,
	season, episode_from, episode_to, score, vetoed, veto_reason,
	status, points, detail)
VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,'pending',$12,$13::jsonb)
ON CONFLICT(sub_id, source, resource_key) DO UPDATE SET
	title=EXCLUDED.title, year=EXCLUDED.year, season=EXCLUDED.season,
	episode_from=EXCLUDED.episode_from, episode_to=EXCLUDED.episode_to,
	score=EXCLUDED.score, vetoed=EXCLUDED.vetoed,
	veto_reason=EXCLUDED.veto_reason, points=EXCLUDED.points,
	detail=EXCLUDED.detail, updated_at=now()
WHERE (sub_candidates.title, sub_candidates.year,
	sub_candidates.season, sub_candidates.episode_from,
	sub_candidates.episode_to, sub_candidates.score,
	sub_candidates.vetoed, sub_candidates.veto_reason,
	sub_candidates.points, sub_candidates.detail)
	IS DISTINCT FROM (EXCLUDED.title, EXCLUDED.year,
	EXCLUDED.season, EXCLUDED.episode_from, EXCLUDED.episode_to,
	EXCLUDED.score, EXCLUDED.vetoed, EXCLUDED.veto_reason,
	EXCLUDED.points, EXCLUDED.detail)
RETURNING `+candCols,
			sub.ID, in.Source, in.ResourceKey, in.Title, in.Year, in.Season,
			in.EpisodeFrom, in.EpisodeTo, score, vetoed, reason,
			in.Points, string(detail)))
		if errors.Is(err, pgx.ErrNoRows) {
			// Unchanged candidate: touch a pending row's
			// updated_at (throttled to hourly) as its
			// last-seen stamp — the 聚影 price-freshness
			// gate (P2-3) keys off it, and a candidate
			// search keeps re-finding must stay fresh.
			// Accepted rows are not touched (expireAccepted
			// ages them from acceptance).
			c, err = scanCand(tx.QueryRow(ctx, `
UPDATE sub_candidates SET updated_at=now()
WHERE sub_id=$1 AND source=$2 AND resource_key=$3
  AND status='pending' AND updated_at < now() - interval '1 hour'
RETURNING `+candCols,
				sub.ID, in.Source, in.ResourceKey))
			if errors.Is(err, pgx.ErrNoRows) {
				c, err = scanCand(tx.QueryRow(ctx, `
SELECT `+candCols+` FROM sub_candidates
WHERE sub_id=$1 AND source=$2 AND resource_key=$3`,
					sub.ID, in.Source, in.ResourceKey))
			}
		}
		if err != nil {
			return nil, err
		}
		key := in.Source + "\x00" + in.ResourceKey
		if i, dup := seen[key]; dup {
			out[i] = c
		} else {
			seen[key] = len(out)
			out = append(out, c)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return out, nil
}

// --- missing episodes -------------------------------------------------------

// MissingEpisodes is the pure judgement: which episodes are not in
// have (classifySeason口径， absolute numbering included). Movies
// need episode 1 (any positive counts as present). A TV
// subscription with unknown total (still airing, total not yet known)
// returns nil — unknown is not "complete" and not "all missing".
func MissingEpisodes(sub Subscription, have []int) []int {
	present := map[int]bool{}
	for _, ep := range have {
		if ep > 0 {
			present[ep] = true
		}
	}
	if sub.MediaType == MediaMovie {
		if len(present) > 0 {
			return []int{}
		}
		return []int{1}
	}
	if sub.EpisodeFrom > 0 || sub.EpisodeTo > 0 {
		lo := sub.EpisodeFrom
		if lo <= 0 {
			lo = 1
		}
		hi := sub.EpisodeTo
		if hi <= 0 {
			hi = sub.TotalEpisodes
		}
		if hi <= 0 {
			return nil // from N, total unknown: still following
		}
		out := []int{}
		for ep := lo; ep <= hi; ep++ {
			if !present[ep] {
				out = append(out, ep)
			}
		}
		return out
	}
	if sub.TotalEpisodes <= 0 {
		return nil
	}
	// Unified judgement with classifySeason (2026-12-18 audit
	// P3-9): an absolute-numbered season (S02 carrying
	// E31-E59 for a 29-episode season) is complete there but
	// the old 1..total diff here called E1-E29 missing
	// forever, so the subscription never completed.
	kind, missing := classifySeason(sub.TotalEpisodes, have)
	switch kind {
	case "complete":
		return []int{}
	case "missing":
		if missing == nil {
			return []int{}
		}
		return missing
	}
	// anomaly (partial absolute numbering / misidentification):
	// never complete; keep the 1..total holes as the search
	// target rather than guessing an absolute offset.
	out := []int{}
	for ep := 1; ep <= sub.TotalEpisodes; ep++ {
		if !present[ep] {
			out = append(out, ep)
		}
	}
	return out
}

// complete reports whether missing judgement proves the subscription
// is finished (unknown TV total never does).
func complete(sub Subscription, missing []int) bool {
	if sub.MediaType == MediaTV && sub.TotalEpisodes <= 0 && sub.EpisodeTo <= 0 {
		return false
	}
	if hasUnairedTail(sub) {
		return false // aired-complete is not season-complete
	}
	return len(missing) == 0
}

// parkReturning reports whether a complete subscription should
// stay following on a long recheck because the show is still
// returning. A bounded range (episode_to set) the user chose
// explicitly is done once齐, even if the show continues.
func parkReturning(sub Subscription) bool {
	return sub.MediaType == MediaTV && sub.EpisodeTo <= 0
}

// Missing asks the injected library lookup what is already入库 and
// returns the missing episodes. Without a lookup the library counts
// as empty.
func (e *Engine) Missing(ctx context.Context, sub Subscription) ([]int, error) {
	missing, _, err := e.missingAndHave(ctx, sub)
	return missing, err
}

// missingAndHave also returns the distinct in-library episode
// count, the progress signal for unknown-total subscriptions
// (missing=nil there, so a landed pack shows as have growth).
func (e *Engine) missingAndHave(ctx context.Context, sub Subscription) ([]int, int, error) {
	missing, have, err := e.missingHaveLists(ctx, sub)
	return missing, len(have), err
}

// missingHaveLists also returns the distinct in-library episode
// list (episode state machine input).
func (e *Engine) missingHaveLists(ctx context.Context, sub Subscription) ([]int, []int, error) {
	_, missing, have, err := e.missingHaveSub(ctx, sub)
	return missing, have, err
}

// missingHaveSub also returns the airing-enriched subscription
// (A1: missing capped at aired episodes).
func (e *Engine) missingHaveSub(ctx context.Context, sub Subscription) (Subscription, []int, []int, error) {
	e.loadAiring(ctx, &sub)
	var have []int
	if e.opts.LibraryEpisodes != nil {
		var err error
		have, err = e.opts.LibraryEpisodes(ctx, sub.TmdbID, sub.Season)
		if err != nil {
			return sub, nil, nil, err
		}
	}
	distinct := map[int]bool{}
	uniq := []int{}
	for _, ep := range have {
		if ep > 0 && !distinct[ep] {
			distinct[ep] = true
			uniq = append(uniq, ep)
		}
	}
	sort.Ints(uniq)
	return sub, capMissingToAired(sub, uniq, MissingEpisodes(sub, have)), uniq, nil
}

// --- run --------------------------------------------------------------------

// RunResult summarizes one RunOnce pass. Errors holds per-subscription
// failures (isolated: one bad subscription never stops the rest).
type RunResult struct {
	Checked    int              `json:"checked"`
	Done       int              `json:"done"`
	Waiting    int              `json:"waiting"`    // no usable candidate yet （等待资源）
	Candidates int              `json:"candidates"` // candidate rows persisted this run
	Offered    int              `json:"offered"`    // handed to OnCandidate
	Deferred   int              `json:"deferred"`   // best candidate gated off (record-only)
	Failed     int              `json:"failed"`
	Errors     map[int64]string `json:"errors,omitempty"`
	Error      string           `json:"error,omitempty"` // set when every checked sub failed
}

// ErrAllFailed: every subscription checked in a RunOnce failed.
// The RunResult is still returned; the error keeps the scheduler
// job (and the manual API) from reporting a fake success.
var ErrAllFailed = errors.New("subs: 本轮订阅检查全部失败")

// RunOnce checks every due following subscription once: judge missing
// episodes (complete -> done), otherwise search candidates via the
// injected source, score/persist them (vetoed included), and offer
// the best usable one to OnCandidate if configured. Failures back
// off exponentially; "no resource yet" backs off too but does not
// count as a failure and never marks the subscription done.
func (e *Engine) RunOnce(ctx context.Context) (RunResult, error) {
	if !e.runMu.TryLock() {
		return RunResult{}, ErrAlreadyRunning
	}
	defer e.runMu.Unlock()
	// Let the wiring reset its per-run unlock budget counter.
	if e.wiring != nil {
		e.wiring.beginRun()
	}

	// 入库对账 (MpTtdLink 回写， adapted to single-app): before the
	// due checks, reconcile subscriptions with accepted candidates
	// against the library — landed coverage becomes done and a
	// now-complete subscription closes without waiting for its
	// next due check (poll cadence ~30m). Best effort: a reconcile
	// error never blocks the round.
	reconciledDone := e.reconcileAcceptedSubs(ctx)
	// 全自动: zombie paid-confirmations (episodes already in
	// library) void themselves; never催用户 for landed eps.
	if n, err := e.CleanupZombiePaid(ctx); err != nil {
		slog.Default().Warn("subs: 僵尸待确认清理失败", "err", err)
	} else if n > 0 {
		slog.Default().Info("subs: 僵尸待确认已作废", "count", n)
	}

	limit := e.opts.BatchLimit
	if limit <= 0 {
		limit = defaultBatchLimit
	}
	rows, err := e.pool.Query(ctx, `
SELECT `+subCols+` FROM subscriptions
WHERE status='following' AND (next_check_at IS NULL OR next_check_at <= $1)
ORDER BY next_check_at ASC NULLS FIRST, id ASC LIMIT $2`, e.now(), limit)
	if err != nil {
		return RunResult{}, err
	}
	var due []Subscription
	for rows.Next() {
		s, err := scanSub(rows)
		if err != nil {
			rows.Close()
			return RunResult{}, err
		}
		due = append(due, s)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return RunResult{}, err
	}

	res := RunResult{Done: reconciledDone, Errors: map[int64]string{}}
	for _, sub := range due {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		res.Checked++
		outcome, nCand, err := e.checkOne(ctx, sub)
		res.Candidates += nCand
		if err != nil {
			res.Failed++
			res.Errors[sub.ID] = err.Error()
			continue
		}
		switch outcome {
		case outcomeDone:
			res.Done++
		case outcomeWaiting:
			res.Waiting++
		case outcomeOffered:
			res.Offered++
		case outcomeDeferred:
			res.Deferred++
		}
	}
	if len(res.Errors) == 0 {
		res.Errors = nil
	}
	if res.Checked > 0 && res.Failed == res.Checked {
		res.Error = fmt.Sprintf("本轮 %d 个订阅检查全部失败", res.Checked)
		return res, fmt.Errorf("%w（%d 个）", ErrAllFailed, res.Checked)
	}
	return res, nil
}

// CheckOne forces a check of one subscription regardless of its
// schedule (admin "立即检查"): it bypasses next_check_at / the
// fail-streak backoff entirely, but nothing else — the same
// candidate sources (HDHaven/聚影， restricted sources skipped
// by their search cooldown), the same unlock gate
// (auto_unlock + daily/per-run budgets, direct points caps with
// paid-above-cap needing confirmation) and the same
// cloud_write_enabled write gate apply. It takes the same run
// mutex as RunOnce (a concurrent scheduled round yields
// ErrAlreadyRunning instead of a double offer) and resets the
// per-run unlock budget, so a manual round gets its own
// unlock_max_per_run allowance instead of inheriting whatever a
// previous scheduled round consumed. Paused/done subscriptions
// are refused.
func (e *Engine) CheckOne(ctx context.Context, id int64) (Subscription, error) {
	return e.CheckOneStream(ctx, id, "", nil)
}

// CheckOneSource is CheckOne restricted to one search source
// （只重试此源）. It skips the other sources only: the source's
// 风控 cooldown, 聚影 search budget and every unlock gate
// (cloud_write_enabled, auto_unlock, daily/per-run budgets,
// points caps) apply exactly as in a full check — a retry can
// never spend past a gate or hammer a cooling source.
func (e *Engine) CheckOneSource(ctx context.Context, id int64, source string) (Subscription, error) {
	return e.CheckOneStream(ctx, id, source, nil)
}

// CheckOneStream is CheckOne with per-source events emitted as
// each source settles (NDJSON streaming UI). Validation errors
// (not found / paused / already running) return before any
// event, so the HTTP layer can still answer with a status code;
// once the start event fires, failures arrive as error events.
func (e *Engine) CheckOneStream(ctx context.Context, id int64,
	onlySource string, emit func(CheckEvent)) (Subscription, error) {
	sub, err := e.Get(ctx, id)
	if err != nil {
		return Subscription{}, err
	}
	if sub.Status != StatusFollowing {
		label := map[string]string{StatusPaused: "已暂停", StatusDone: "已完成"}[sub.Status]
		if label == "" {
			label = sub.Status
		}
		return sub, fmt.Errorf("%w: 订阅%s，请先恢复再搜索", ErrInvalid, label)
	}
	if !e.runMu.TryLock() {
		return sub, ErrAlreadyRunning
	}
	defer e.runMu.Unlock()
	if e.wiring != nil {
		e.wiring.beginRun()
	}
	if emit != nil {
		emit(CheckEvent{Type: "start", SubID: sub.ID,
			Title: sub.Title, OnlySource: onlySource})
	}
	_, _, err = e.checkOneOpts(ctx, sub, checkOptions{
		onlySource: onlySource, emit: emit})
	fresh, gerr := e.Get(ctx, id)
	if gerr == nil {
		sub = fresh
	}
	if err != nil {
		if emit != nil {
			emit(CheckEvent{Type: "error", SubID: sub.ID,
				OutcomeCode:  sub.LastOutcomeCode,
				OutcomeLabel: sub.LastOutcomeLabel,
				Detail:       sub.LastOutcomeDetail,
				Error:        trimErr(err), Subscription: &sub})
		}
		return sub, err
	}
	if emit != nil {
		emit(CheckEvent{Type: "done", SubID: sub.ID,
			OutcomeCode:  sub.LastOutcomeCode,
			OutcomeLabel: sub.LastOutcomeLabel,
			Detail:       sub.LastOutcomeDetail, Subscription: &sub})
	}
	return sub, nil
}

// WakeSub clears a following subscription's search backoff
// (fail_streak=0, due now). The radar calls it when a usable
// candidate lands out-of-band, so the next subs round offers it
// promptly instead of after the 等待资源 wait delay (Tesee parity:
// a radar hit cleared search_backoff_streak/next_search_at).
func (e *Engine) WakeSub(ctx context.Context, id int64) error {
	_, err := e.pool.Exec(ctx, `
UPDATE subscriptions SET fail_streak=0, wait_streak=0, next_check_at=$2, updated_at=now()
WHERE id=$1 AND status='following'`, id, e.now())
	return err
}

// WakeByTMDB wakes following subscriptions for a work whose
// episodes just landed (C2 partial入库唤醒）.
func (e *Engine) WakeByTMDB(ctx context.Context, tmdbID int64, season int) error {
	if tmdbID <= 0 {
		return nil
	}
	_, err := e.pool.Exec(ctx, `
UPDATE subscriptions SET next_check_at=$3, updated_at=now()
WHERE tmdb_id=$1 AND media_type='tv' AND status='following'
  AND ($2=0 OR season=$2)`, tmdbID, season, e.now())
	return err
}

type outcome int

const (
	outcomeChecked outcome = iota // usable candidates recorded, none offered
	outcomeDone
	outcomeWaiting
	outcomeOffered
	outcomeDeferred // best candidate exists but execution is gated off
)

// checkOne runs the per-subscription pipeline and advances its state.
// On error the failure backoff has already been recorded (best
// effort) and the error is returned for the caller's summary.
// Every run persists its classified outcome (last_outcome_*).
func (e *Engine) checkOne(ctx context.Context, sub Subscription) (outcome, int, error) {
	return e.checkOneOpts(ctx, sub, checkOptions{})
}

func (e *Engine) checkOneOpts(ctx context.Context, sub Subscription,
	opts checkOptions) (outcome, int, error) {
	tr := &checkTrace{}
	out, n, err := e.checkOneInner(ctx, sub, opts, tr)
	if e.wiring != nil {
		e.wiring.clearOfferContext()
	}
	code, detail := classifyOutcome(out, err, tr)
	e.recordOutcome(ctx, sub.ID, code, detail)
	return out, n, err
}

func (e *Engine) checkOneInner(ctx context.Context, sub Subscription,
	opts checkOptions, tr *checkTrace) (outcome, int, error) {
	now := e.now()
	sub, missing, have, err := e.missingHaveSub(ctx, sub)
	haveCount := len(have)
	if err != nil {
		e.recordFailure(ctx, sub, now)
		return outcomeChecked, 0, fmt.Errorf("library episodes: %w", err)
	}
	e.reconcileAccepted(ctx, sub, missing)
	e.expireAccepted(ctx, sub, missing, haveCount)
	e.syncEpisodeStates(ctx, sub, have, missing)
	if len(missing) == 0 && hasUnairedTail(sub) {
		tr.waitingAir = true
		// A1/A2: aired-complete, unaired tail remains. Park
		// until the next air checkpoint (<=24h, B2); never
		// search, never count a failure for unaired eps.
		parkFor := 24 * time.Hour
		if sub.NextAirDate == "" ||
			sub.NextAirDate <= now.In(e.location()).Format("2006-01-02") {
			parkFor = 6 * time.Hour // align with TMDB following refresh
		}
		next := e.scheduleNextCheck(ctx, sub, now.Add(parkFor), missing)
		if next.After(now.Add(24 * time.Hour)) {
			next = now.Add(24 * time.Hour)
		}
		return outcomeWaiting, 0, e.advance(ctx, sub.ID, now, &next, 0, StatusFollowing)
	}
	if complete(sub, missing) {
		// A still-returning show at today's total is not done:
		// next season/episode growth must reopen it. Park it
		// on a long recheck instead of closing forever.
		if parkReturning(sub) && e.tmdbReturning(ctx, sub.TmdbID) {
			next := e.scheduleNextCheck(ctx, sub, now.Add(24*time.Hour), missing) // B2 park <=24h
			err := e.advance(ctx, sub.ID, now, &next, 0, StatusFollowing)
			return outcomeChecked, 0, err
		}
		err := e.advance(ctx, sub.ID, now, nil, 0, StatusDone)
		return outcomeDone, 0, err
	}
	var cands []Candidate
	var searchErr error
	if e.opts.Source != nil {
		inputs, results, err := e.searchCandidates(ctx, sub, missing, opts)
		tr.sourceResults = results
		e.recordSourceHealth(ctx, results)
		if err != nil {
			// 全自动: a search-source budget/cooldown must not
			// block offering candidates already in the pool
			// (明日乐园 E10-E11 5分候选曾被聚影搜索预算挡住).
			// Only fail the check when nothing is offerable.
			tr.searchFailed = true
			searchErr = err
			slog.Default().Warn("subs: 候选搜索失败，改用存量候选池",
				"sub", sub.ID, "err", err)
		} else {
			cands, err = e.UpsertCandidates(ctx, sub, missing, inputs)
			if err != nil {
				e.recordFailure(ctx, sub, now)
				return outcomeChecked, 0, fmt.Errorf("persist candidates: %w", err)
			}
		}
	}

	usable := 0
	for _, c := range cands {
		if !c.Vetoed {
			usable++
		}
	}
	tr.usable = usable
	// The offer pool is the DB, not just this round's search:
	// candidates can land out-of-band (radar) while every search
	// source returns nothing usable, and they must still be
	// offered instead of the subscription waiting forever.
	e.reconcileLedgerUnlocked(ctx, sub)
	e.expireAccepted(ctx, sub, missing, haveCount)
	best, offerable, err := e.bestOfferable(ctx, sub, missing)
	if err != nil {
		return outcomeChecked, len(cands), err
	}
	if searchErr != nil && !offerable {
		e.recordFailure(ctx, sub, now)
		return outcomeChecked, 0, fmt.Errorf("candidate search: %w", searchErr)
	}
	if usable == 0 && !offerable {
		// 等待资源： the check itself succeeded, so the failure
		// streak clears; the wait still backs off (see
		// recordWaiting) and the subscription stays following.
		return outcomeWaiting, len(cands), e.recordWaiting(ctx, sub, now)
	}

	// Successful check: clear streak, schedule the normal
	// recheck, capped by the next air date when known.
	next := e.scheduleNextCheck(ctx, sub, now.Add(e.checkInterval()), missing)
	if err := e.advance(ctx, sub.ID, now, &next, 0, StatusFollowing); err != nil {
		return outcomeChecked, len(cands), err
	}

	if !offerable || e.opts.OnCandidate == nil {
		return outcomeChecked, len(cands), nil
	}
	// Set-cover execution (MpTtdLink 缺集补全， adapted): one check
	// may hand off several non-overlapping candidates — after each
	// accept, bestOfferable recomputes uncovered missing episodes
	// from accepted coverage, so disjoint packs (E1-3 + E10-12)
	// fill in the same round instead of one pack per 6h interval.
	// The unlock gate still bounds spending (daily/per-run caps,
	// direct points caps): a gated paid candidate defers pre-spend
	// and the loop tries the next, never forcing past the gate.
	// Capped at 5 hand-offs per check to bound transfer work.
	if e.wiring != nil {
		// A4 auto-select context: missing/have for 只转缺集.
		// Serialized by runMu; cleared by checkOneOpts.
		e.wiring.setOfferContext(sub.ID, missing, have)
	}
	tried := map[int64]bool{}
	deferredAny := false
	offered, paidOffered := 0, 0
	// C4: 0-point candidates exempt from the per-check cap;
	// paid hand-offs cap at 5, total at 20 (transfer bound).
	for attempt := 0; attempt < 50 && paidOffered < 5 && offered < 20; attempt++ {
		if attempt > 0 {
			var err error
			best, offerable, err = e.bestOfferableExcluding(ctx, sub, missing, tried)
			if err != nil {
				if offered > 0 {
					return outcomeOffered, len(cands), nil
				}
				return outcomeChecked, len(cands), err
			}
			if !offerable {
				break
			}
		}
		tried[best.ID] = true
		if opts.onlySource != "" && best.Source != opts.onlySource {
			// 单源重试只执行该源候选：池里其他来源的候选
			// 不在本轮解锁/转存（门控不变也不越界）。
			tr.onlySourceSkipped++
			continue
		}
		err := e.opts.OnCandidate(ctx, sub, best)
		if err == nil {
			if err := e.markAccepted(ctx, best.ID, missing, haveCount); err != nil {
				return outcomeChecked, len(cands), err
			}
			offered++
			tr.offered = offered
			if best.Points > 0 {
				paidOffered++
			}
			e.syncEpisodeStates(ctx, sub, have, missing)
			continue
		}
		if errors.Is(err, ErrCandidateDeferredPreSpend) {
			// Deferred before spending (needs confirmation /
			// gate / budget): try the next candidate instead
			// of letting it block the queue.
			deferredAny = true
			if best.Points > 5 {
				// Only over-budget candidates interrupt the user;
				// ≤5分 deferrals are budget timing, self-healing.
				e.notifyPaidConfirmOnce(ctx, sub, best) // C3
				if tr.deferredCode == "" {
					tr.deferredCode = OutcomeDeferredPaid
					tr.deferredDetail = fmt.Sprintf(
						"%s 候选需 %d 积分，待确认/预算放行（未扣分）",
						SourceLabel(best.Source), best.Points)
				}
			} else if tr.deferredCode == "" {
				tr.deferredCode = OutcomeDeferredGate
				tr.deferredDetail = "执行门控未放行（云盘写入/自动解锁/预算），候选保留待处理"
			}
			continue
		}
		if errors.Is(err, ErrCandidateDeferred) {
			// Execution gated off post-unlock: candidate stays
			// pending, no failure backoff, stop the round.
			if offered > 0 {
				return outcomeOffered, len(cands), nil
			}
			tr.deferredCode = OutcomeDeferredTransfer
			tr.deferredDetail = "候选已解锁/已接受但转存未完成，保留待重试：" + trimErr(err)
			return outcomeDeferred, len(cands), nil
		}
		if offered > 0 {
			// Partial set-cover success: do not back the whole
			// subscription off for a later candidate's failure.
			slog.Default().Warn("subs: 组合补全部分成功，后续候选失败",
				"sub", sub.ID, "offered", offered, "err", err)
			return outcomeOffered, len(cands), nil
		}
		e.recordFailure(ctx, sub, now)
		return outcomeChecked, len(cands), fmt.Errorf("on candidate: %w", err)
	}
	if offered > 0 {
		// C2: reconcile landed coverage promptly instead of
		// waiting the full check interval.
		soon := now.Add(30 * time.Minute)
		_ = e.advance(ctx, sub.ID, now, &soon, 0, StatusFollowing)
		return outcomeOffered, len(cands), nil
	}
	if deferredAny {
		// C2: wake at cooldown expiry / daily budget reset,
		// whichever the schedule alignment yields first.
		next := e.alignToCooldown(ctx, sub, now.Add(e.checkInterval()))
		loc := e.location()
		midnight := time.Date(now.In(loc).Year(), now.In(loc).Month(), now.In(loc).Day()+1, 0, 5, 0, 0, loc)
		if next.After(midnight) {
			next = midnight
		}
		_ = e.advance(ctx, sub.ID, now, &next, 0, StatusFollowing)
		return outcomeDeferred, len(cands), nil
	}
	return outcomeChecked, len(cands), nil
}

// notifyPaidConfirmOnce sends the C3 immediate paid-confirm
// notice at most once per candidate (paid_notified_at claim).
func (e *Engine) notifyPaidConfirmOnce(ctx context.Context, sub Subscription, cand Candidate) {
	if e.opts.PaidConfirmNotifier == nil {
		return
	}
	tag, err := e.pool.Exec(ctx, `
UPDATE sub_candidates SET paid_notified_at=now()
WHERE id=$1 AND paid_notified_at IS NULL`, cand.ID)
	if err != nil || tag.RowsAffected() == 0 {
		return
	}
	if err := e.opts.PaidConfirmNotifier(ctx, sub, cand); err != nil {
		// Allow a later retry: clear the claim on send failure.
		_, _ = e.pool.Exec(ctx,
			`UPDATE sub_candidates SET paid_notified_at=NULL WHERE id=$1`, cand.ID)
		slog.Default().Warn("subs: 付费待确认通知失败", "sub", sub.ID, "cand", cand.ID, "err", err)
	}
}

// tmdbReturning reports whether the cached TMDB status says
// the show is still airing (unknown status = not returning).
func (e *Engine) tmdbReturning(ctx context.Context, tmdbID int64) bool {
	if tmdbID <= 0 {
		return false
	}
	var status string
	if err := e.pool.QueryRow(ctx,
		`SELECT status FROM tmdb_tv_totals WHERE tmdb_id=$1`,
		tmdbID).Scan(&status); err != nil {
		return false
	}
	switch status {
	case "Returning Series", "In Production", "Planned", "Pilot":
		return true
	}
	return false
}

// reconcileAccepted marks accepted candidates done once every
// episode they cover is in the library (disjoint from missing).
// Unknown-total subscriptions (missing=nil) cannot be judged and
// are left alone; range0 packs likewise (no coverage to verify).
func (e *Engine) reconcileAccepted(ctx context.Context, sub Subscription, missing []int) {
	if missing == nil {
		return
	}
	miss := map[int]bool{}
	for _, ep := range missing {
		miss[ep] = true
	}
	all, err := e.ListCandidates(ctx, sub.ID, false)
	if err != nil {
		return
	}
	for _, c := range all {
		if c.Status != CandidateAccepted || c.EpisodeFrom <= 0 {
			continue
		}
		landed := true
		for ep := c.EpisodeFrom; ep <= c.EpisodeTo; ep++ {
			if miss[ep] {
				landed = false
				break
			}
		}
		if landed {
			_, _ = e.SetCandidateStatus(ctx, c.ID, CandidateDone)
		}
	}
}

// reconcileAcceptedSubs runs reconcileAccepted for every following
// subscription holding an accepted candidate and closes the ones
// the library now proves complete (still-returning shows stay
// following, same口径 as checkOne). Returns subscriptions closed.
func (e *Engine) reconcileAcceptedSubs(ctx context.Context) int {
	rows, err := e.pool.Query(ctx, `
SELECT `+subCols+` FROM subscriptions s
WHERE s.status='following' AND EXISTS (
  SELECT 1 FROM sub_candidates c
  WHERE c.sub_id=s.id AND c.status='accepted')
ORDER BY s.id LIMIT 200`)
	if err != nil {
		return 0
	}
	var subs []Subscription
	for rows.Next() {
		s, err := scanSub(rows)
		if err != nil {
			rows.Close()
			return 0
		}
		subs = append(subs, s)
	}
	rows.Close()
	if rows.Err() != nil {
		return 0
	}
	done := 0
	for _, sub := range subs {
		sub, missing, have, err := e.missingHaveSub(ctx, sub)
		if err != nil {
			continue
		}
		haveCount := len(have)
		e.reconcileAccepted(ctx, sub, missing)
		e.expireAccepted(ctx, sub, missing, haveCount)
		e.syncEpisodeStates(ctx, sub, have, missing)
		if complete(sub, missing) &&
			!(parkReturning(sub) && e.tmdbReturning(ctx, sub.TmdbID)) {
			if err := e.advance(ctx, sub.ID, e.now(), nil, 0, StatusDone); err == nil {
				done++
			}
		}
	}
	return done
}

// range0ReconcileAfter is how long an accepted range0 whole
// pack gets to land before the入库对账 judges it; cooldownAfter
// is how long an expired pack stays out of the offer pool so the
// same pack is not immediately re-picked and re-blocking.
const (
	range0ReconcileAfter = inflightTimeout
	acceptedCooldown     = 24 * time.Hour
)

// reconcileLedgerUnlocked closes the TG/manual-confirm gap: a
// candidate unlocked outside the engine (paid-confirm reply,
// manual link) has an unlocked ledger row but stayed pending,
// so coverage never saw it and the engine kept re-offering it
// (ledger reuse prevented a second spend). Recent unlocks
// (inside the inflight window) become accepted with the ledger
// time as the accept time, so expire/reconcile ageing stays
// truthful; older stock is left to the normal offer path,
// which reuses the ledger and marks accepted itself.
func (e *Engine) reconcileLedgerUnlocked(ctx context.Context, sub Subscription) {
	tag, err := e.pool.Exec(ctx, `
UPDATE sub_candidates c
SET status='accepted', updated_at=l.updated_at, cooldown_until=NULL
FROM unlock_ledger l
WHERE c.sub_id=$1 AND c.status='pending'
  AND l.source=c.source AND l.resource_key=c.resource_key
  AND l.status='unlocked'
  AND l.updated_at > $2`,
		sub.ID, e.now().Add(-inflightTimeout))
	if err == nil && tag.RowsAffected() > 0 {
		slog.Default().Info("subs: 台账已解锁候选对账标 accepted",
			"sub", sub.ID, "rows", tag.RowsAffected())
	}
}

// markAccepted records the accept-time snapshot the range0
// reconcile compares against (missing count, or have count for
// unknown totals) and clears any cooldown.
func (e *Engine) markAccepted(ctx context.Context, id int64, missing []int, haveCount int) error {
	missSnap := -1
	if missing != nil {
		missSnap = len(missing)
	}
	_, err := e.pool.Exec(ctx, `
UPDATE sub_candidates SET status='accepted', updated_at=$2,
	accepted_missing_count=$3, accepted_have_count=$4,
	cooldown_until=NULL
WHERE id=$1`, id, e.now(), missSnap, haveCount)
	return err
}

// expireAccepted unblocks stale accepted candidates:
//
//   - range0 whole pack (TV) older than range0ReconcileAfter:
//     compare against the accept-time snapshot. Progress
//     (missing shrank / library grew) marks it done — the pack
//     landed what it could and the tail is offerable again.
//     No progress (or a legacy row with no snapshot) returns
//     it to pending with a cooldown, so other packs get their
//     turn instead of this one re-blocking for 7 days.
//   - anything else accepted for 7+ days (ranged pack, movie):
//     back to pending with cooldown, as before — the transfer
//     chain died silently and its coverage must not block
//     forever. Re-offering is safe: the unlock ledger reuses
//     the recorded link instead of spending again.
func (e *Engine) expireAccepted(ctx context.Context, sub Subscription, missing []int, haveCount int) {
	now := e.now()
	all, err := e.ListCandidates(ctx, sub.ID, false)
	if err != nil {
		return
	}
	for _, c := range all {
		if c.Status != CandidateAccepted {
			continue
		}
		age := now.Sub(c.UpdatedAt)
		if sub.MediaType != MediaMovie && c.EpisodeFrom <= 0 {
			if age < range0ReconcileAfter {
				continue
			}
			progressed := false
			if missing != nil && c.AcceptedMissingCount >= 0 {
				progressed = len(missing) < c.AcceptedMissingCount
			} else if missing == nil && c.AcceptedHaveCount >= 0 {
				progressed = haveCount > c.AcceptedHaveCount
			}
			// A3: no aired missing left = pack has nothing
			// new to land; mark done instead of recycling
			// it into repeated whole-pack transfers.
			if progressed || (missing != nil && len(missing) == 0) {
				if _, err := e.SetCandidateStatus(ctx, c.ID, CandidateDone); err == nil {
					slog.Default().Info("subs: 整包已部分入库，对账标 done 释放尾巴",
						"sub", sub.ID, "cand", c.ID)
				}
				continue
			}
			e.expireToPending(ctx, sub.ID, c.ID, now,
				"整包在途超时无进展")
			continue
		}
		if age >= inflightTimeout {
			// Episode-level recycling: partial landing marks
			// the candidate done and releases the tail; no
			// landing at all recycles it with a fail count.
			if c.EpisodeFrom > 0 && missing != nil {
				miss := map[int]bool{}
				for _, ep := range missing {
					miss[ep] = true
				}
				landed, still, unaired := 0, 0, 0
				capEp := airedCap(sub)
				for ep := c.EpisodeFrom; ep <= c.EpisodeTo; ep++ {
					switch {
					case capEp >= 0 && ep > capEp:
						unaired++ // A2: unaired never counts as fail
					case miss[ep]:
						still++
					default:
						landed++
					}
				}
				if still == 0 && unaired > 0 {
					// Aired part landed (or nothing aired yet):
					// done without fail; tail re-searches
					// after it airs.
					_, _ = e.SetCandidateStatus(ctx, c.ID, CandidateDone)
					continue
				}
				if landed > 0 && still > 0 {
					if _, err := e.SetCandidateStatus(ctx, c.ID, CandidateDone); err == nil {
						slog.Default().Info("subs: 在途候选部分入库，标 done 释放尾巴",
							"sub", sub.ID, "cand", c.ID, "landed", landed, "still", still)
					}
					continue
				}
			}
			e.expireToPending(ctx, sub.ID, c.ID, now, "在途超时未入库")
		}
	}
}

func (e *Engine) expireToPending(ctx context.Context, subID, candID int64, now time.Time, why string) {
	// Fail count + blacklist: a candidate whose packs never
	// land three times is never offered again.
	if _, err := e.pool.Exec(ctx, `
UPDATE sub_candidates SET
	status=CASE WHEN fail_count+1>=3 THEN 'rejected' ELSE 'pending' END,
	blacklisted=(fail_count+1>=3),
	fail_count=fail_count+1,
	updated_at=$2, cooldown_until=$3
WHERE id=$1 AND status='accepted'`,
		candID, now, now.Add(acceptedCooldown)); err == nil {
		slog.Default().Warn("subs: accepted 候选在途超时回收（冷却+失败计数）",
			"sub", subID, "cand", candID, "why", why)
	}
}

// bestOfferable picks the highest-scored pending, non-vetoed
// candidate at/above MinScore that covers at least one missing
// episode not already covered by an accepted/done candidate (so a
// partial pack already handed off does not trigger a second unlock
// for the same episodes, while the still-missing tail can).
func (e *Engine) bestOfferable(ctx context.Context, sub Subscription, missing []int) (Candidate, bool, error) {
	return e.bestOfferableExcluding(ctx, sub, missing, nil)
}

func (e *Engine) bestOfferableExcluding(ctx context.Context, sub Subscription, missing []int, exclude map[int64]bool) (Candidate, bool, error) {
	all, err := e.ListCandidates(ctx, sub.ID, false)
	if err != nil {
		return Candidate{}, false, err
	}
	_, pick, _ := pickOfferableWeighted(sub, missing, all, e.minScore(), exclude, e.now(), e.sourceHealthWeights(ctx))
	if pick < 0 {
		return Candidate{}, false, nil
	}
	return all[pick], true, nil
}

// pickOfferable is the pure offer-pool judgement behind
// bestOfferable, shared with the subscription debug view
// (debug.go) so "why was this candidate not picked" can never
// drift from the real selection. all must be ordered score-desc,
// points-asc (ListCandidates order). It returns per-candidate
// eligibility (pending, non-vetoed, regex rules pass, score at
// or above minScore, covers uncovered missing episodes or is a
// range0/low-yield fallback), the index checkOne would offer
// first (-1 = none), and the missing episodes not already
// covered by an accepted/done candidate.
//
// The regex rules are re-checked here against the subscription's
// current patterns, not only at scoring time: tightening a rule
// must exclude pool candidates persisted before the rule existed,
// without waiting for a re-search to re-score them. An invalid
// pattern never excludes (see evalRegexRules).
func pickOfferable(sub Subscription, missing []int, all []Candidate, minScore float64, exclude map[int64]bool) (eligible []bool, pick int, uncovered map[int]bool) {
	return pickOfferableAt(sub, missing, all, minScore, exclude, time.Now())
}

func pickOfferableAt(sub Subscription, missing []int, all []Candidate, minScore float64, exclude map[int64]bool, now time.Time) (eligible []bool, pick int, uncovered map[int]bool) {
	return pickOfferableWeighted(sub, missing, all, minScore, exclude, now, nil)
}

func pickOfferableWeighted(sub Subscription, missing []int, all []Candidate, minScore float64, exclude map[int64]bool, now time.Time, health map[string]float64) (eligible []bool, pick int, uncovered map[int]bool) {
	eligible = make([]bool, len(all))
	pick = -1
	uncovered = map[int]bool{}
	for _, ep := range missing {
		uncovered[ep] = true
	}
	hasAccepted := false
	acceptedBlocksAll := false
	acceptedRange0 := false
	for _, c := range all {
		if c.Status == CandidateAccepted || c.Status == CandidateDone {
			hasAccepted = true
			if sub.MediaType == MediaMovie {
				acceptedBlocksAll = true // film already handed off
				continue
			}
			if c.EpisodeFrom <= 0 {
				// Accepted whole pack (unknown range): it
				// must not block ranged candidates that
				// provably cover missing episodes (the
				// pack may never land its tail), but a
				// second whole pack would double-unlock
				// the season, so range0 stays blocked
				// until the inflight reconcile expires it.
				if c.Status == CandidateAccepted {
					acceptedRange0 = true
				}
				continue
			}
			for ep := c.EpisodeFrom; ep >= 1 && ep <= c.EpisodeTo; ep++ {
				delete(uncovered, ep)
			}
		}
	}
	if acceptedBlocksAll || complete(sub, missing) {
		return eligible, -1, uncovered
	}
	if sub.MediaType != MediaMovie {
		if len(missing) > 0 && len(uncovered) == 0 {
			// Accepted coverage already handles every missing
			// episode: range0/low-yield fallbacks must not
			// re-offer a duplicate unlock.
			return eligible, -1, uncovered
		}
		if len(missing) == 0 && hasAccepted && !acceptedRange0 {
			// Unknown total with an accepted ranged pack: no
			// basis to offer another one. An accepted range0
			// pack only blocks other range0 packs (loop
			// below); ranged candidates still offer.
			// (Known total with nothing missing is
			// complete() above.)
			return eligible, -1, uncovered
		}
	}
	// Two passes: candidates with a known range that adds
	// missing episodes first; unknown-range (range0) packs
	// only when nothing ranged qualifies — a whole-series
	// pack (完美世界 1-288 / 牧神记 1-112) must not beat a
	// targeted tail pack and re-unlock episodes already in
	// the library. A ranged pack whose new-episode share is
	// tiny (<10% of its span, span>20) is likewise deferred
	// behind range0: it is a duplicate unlock in disguise.
	range0, lowYield := -1, -1
	bestVal, range0Val, lowYieldVal := -1.0, -1.0, -1.0
	// valueOf ranks by new coverage per point (coverageValue),
	// score as tiebreak — greedy set-cover over episodes, not
	// first-by-score pack wins.
	valueOf := func(c *Candidate, newEps int) float64 {
		return coverageValue(*c, newEps, len(missing), health)*1000 + c.Score
	}
	for i := range all { // already score-desc, points-asc
		c := &all[i]
		if c.Status != CandidatePending || c.Vetoed || c.Blacklisted || c.Score < minScore || exclude[c.ID] {
			continue
		}
		if c.CooldownUntil != nil && c.CooldownUntil.After(now) {
			continue // expired pack cooling down, others first
		}
		if veto, _ := evalRegexRules(sub, c.Title); veto != nil {
			continue
		}
		// Pool rows persisted before the range was set/tightened
		// carry no range veto; never offer one lying entirely
		// outside the followed range (matters when missing is
		// nil and the best candidate would otherwise win).
		if candidateOutsideRange(sub, c.EpisodeFrom, c.EpisodeTo) {
			continue
		}
		if sub.MediaType == MediaMovie || len(missing) == 0 {
			if acceptedRange0 && c.EpisodeFrom <= 0 {
				continue // one whole pack at a time
			}
			eligible[i] = true
			if sub.MediaType == MediaMovie {
				if pick < 0 {
					pick = i // movie: best score wins (single item)
				}
				continue
			}
			// Unknown total: ranged candidates ranked by
			// coverage value; range0 packs are the fallback
			// tier (expected coverage discounted).
			if c.EpisodeFrom <= 0 {
				if v := valueOf(c, 0); v > range0Val {
					range0, range0Val = i, v
				}
				continue
			}
			span := c.EpisodeTo - c.EpisodeFrom + 1
			if span < 1 {
				span = 1
			}
			if v := valueOf(c, span); v > bestVal {
				pick, bestVal = i, v
			}
			continue
		}
		if c.EpisodeFrom <= 0 {
			if acceptedRange0 {
				continue // one whole pack at a time
			}
			eligible[i] = true
			if v := valueOf(c, 0); v > range0Val {
				range0, range0Val = i, v
			}
			continue
		}
		span := c.EpisodeTo - c.EpisodeFrom + 1
		if span < 1 {
			span = 1
		}
		newEps := 0
		for ep := c.EpisodeFrom; ep <= c.EpisodeTo; ep++ {
			if uncovered[ep] {
				newEps++
			}
		}
		if newEps == 0 {
			continue
		}
		eligible[i] = true
		if span > 20 && newEps*10 < span {
			if v := valueOf(c, newEps); v > lowYieldVal {
				lowYield, lowYieldVal = i, v
			}
			continue
		}
		if v := valueOf(c, newEps); v > bestVal {
			pick, bestVal = i, v
		}
	}
	if pick < 0 {
		pick = range0
	}
	if pick < 0 {
		pick = lowYield
	}
	return eligible, pick, uncovered
}

// advance writes check bookkeeping. next=nil clears the schedule.
func (e *Engine) advance(ctx context.Context, id int64, checkedAt time.Time, next *time.Time, failStreak int, status string) error {
	return e.advanceWait(ctx, id, checkedAt, next, failStreak, 0, status)
}

func (e *Engine) advanceWait(ctx context.Context, id int64, checkedAt time.Time, next *time.Time, failStreak, waitStreak int, status string) error {
	var nextArg any
	if next != nil {
		nextArg = *next
	}
	tag, err := e.pool.Exec(ctx, `
UPDATE subscriptions SET last_checked_at=$2, next_check_at=$3,
	fail_streak=$4, wait_streak=$6, status=$5, updated_at=now()
WHERE id=$1 AND status='following'`,
		id, checkedAt, nextArg, failStreak, status, waitStreak)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		// Paused/done/deleted while the check ran: do not
		// resurrect it, and let checkOne stop before offering.
		return fmt.Errorf("%w: subscription %d no longer following", ErrInvalid, id)
	}
	return nil
}

// recordFailure bumps the streak and schedules the exponential retry.
func (e *Engine) recordFailure(ctx context.Context, sub Subscription, now time.Time) {
	streak := sub.FailStreak + 1
	next := e.alignToCooldown(ctx, sub,
		e.scheduleNextCheck(ctx, sub, now.Add(e.jitter(BackoffDelay(streak))), nil))
	// Best effort: the original error is what the caller reports.
	_ = e.advance(ctx, sub.ID, now, &next, streak, StatusFollowing)
}

// recordWaiting schedules the 等待资源 retry. Waiting is not a
// failure: fail_streak clears (the check succeeded) and the status
// stays following. The delay escalates 30m -> 1h -> ... -> 24h across
// consecutive waits via the explicit wait_streak column, so an
// unreleased film is not
// searched every half hour forever.
func (e *Engine) recordWaiting(ctx context.Context, sub Subscription, now time.Time) error {
	// B3: explicit wait streak (v54), not derived from the
	// previous interval that air-date caps distort.
	streak := sub.WaitStreak + 1
	delay := BackoffDelay(streak)
	next := e.alignToCooldown(ctx, sub,
		e.scheduleNextCheck(ctx, sub, now.Add(e.jitter(delay)), []int{1}))
	return e.advanceWait(ctx, sub.ID, now, &next, 0, streak, StatusFollowing)
}

// --- daily brief --------------------------------------------------------------

// BuildBrief renders the daily summary text: totals over all
// subscriptions plus one line per subscription with candidates
// first seen in the last 24h, length-capped for Telegram. It does
// not send or mark anything.
func (e *Engine) BuildBrief(ctx context.Context) (string, error) {
	now := e.now()
	subs, err := e.List(ctx, StatusFollowing)
	if err != nil {
		return "", err
	}
	// New (pending, non-vetoed) candidates per subscription, 24h.
	type fresh struct {
		count int
		best  Candidate
	}
	freshBySub := map[int64]*fresh{}
	rows, err := e.pool.Query(ctx, `
SELECT `+candCols+` FROM sub_candidates
WHERE status='pending' AND NOT vetoed AND created_at >= $1
ORDER BY score DESC, points ASC`, now.Add(-24*time.Hour))
	if err != nil {
		return "", err
	}
	for rows.Next() {
		c, err := scanCand(rows)
		if err != nil {
			rows.Close()
			return "", err
		}
		f := freshBySub[c.SubID]
		if f == nil {
			f = &fresh{best: c}
			freshBySub[c.SubID] = f
		}
		f.count++
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return "", err
	}

	// Summary + only subscriptions with fresh candidates, hard
	// length cap: listing all ~730 subscriptions overflowed
	// Telegram's 4096-char limit and the brief failed every retry
	// (2026-12-17). Totals still cover every subscription.
	totalMissing, totalFresh := 0, 0
	lines := []string{}
	// Oldest first reads better in a brief than List's newest-first.
	sort.Slice(subs, func(i, j int) bool { return subs[i].ID < subs[j].ID })
	for _, sub := range subs {
		missing, err := e.Missing(ctx, sub)
		switch {
		case err != nil:
		case sub.MediaType == MediaMovie:
			if len(missing) > 0 {
				totalMissing++
			}
		case sub.TotalEpisodes > 0:
			totalMissing += len(missing)
		}
		fr := freshBySub[sub.ID]
		if fr == nil {
			continue
		}
		totalFresh += fr.count
		var sb strings.Builder
		sb.WriteString("• 《" + sub.Title + "》")
		if sub.MediaType == MediaTV {
			fmt.Fprintf(&sb, " S%02d", sub.Season)
		}
		switch {
		case err != nil:
			sb.WriteString(" 缺集未知")
		case sub.MediaType == MediaMovie:
			if len(missing) == 0 {
				sb.WriteString(" 已入库")
			} else {
				sb.WriteString(" 等待资源")
			}
		case sub.TotalEpisodes <= 0:
			sb.WriteString(" 跟更中（总集数未知）")
		case len(missing) == 0:
			sb.WriteString(" 已齐")
		default:
			fmt.Fprintf(&sb, " 缺 %d 集（%s）", len(missing), episodeList(missing))
		}
		fmt.Fprintf(&sb, " · 新候选 %d 个（最佳 %.0f 分，%s，%d 积分）",
			fr.count, fr.best.Score, fr.best.Source, fr.best.Points)
		lines = append(lines, sb.String())
	}
	// 全自动预算包: only over-budget paid candidates (>5分)
	// still need the user; ≤5分 auto-unlocks and zombie rows
	// whose episodes already landed are excluded by the
	// missing-episode intersection.
	waitLines := []string{}
	if wrows, werr := e.pool.Query(ctx, `
SELECT s.title, c.source, c.points, c.episode_from, c.episode_to
FROM sub_candidates c JOIN subscriptions s ON s.id=c.sub_id
WHERE c.status='pending' AND NOT c.vetoed AND c.points>5
  AND s.status='following'
  AND EXISTS (SELECT 1 FROM sub_episodes se
              WHERE se.sub_id=s.id AND se.state='missing'
                AND (c.episode_from<=0
                     OR se.episode BETWEEN c.episode_from AND c.episode_to))
ORDER BY c.points ASC, c.score DESC LIMIT 20`); werr == nil {
		for wrows.Next() {
			var title, source string
			var points, from, to int
			if err := wrows.Scan(&title, &source, &points, &from, &to); err == nil {
				rng := "整包"
				if from > 0 {
					rng = fmt.Sprintf("E%d-%d", from, to)
				}
				waitLines = append(waitLines, fmt.Sprintf(
					"⏳ 《%s》%s %s %d 积分超预算待确认", title, source, rng, points))
			}
		}
		wrows.Close()
	}
	header := fmt.Sprintf("📺 订阅简报 %s\n跟进中 %d 部，缺集共 %d，新候选 %d 个",
		now.In(e.location()).Format("2006-01-02"), len(subs), totalMissing, totalFresh)
	if arows, aerr := e.pool.Query(ctx, `
SELECT origin, count(*) FROM subscriptions
WHERE origin IN ('hot','library')
  AND created_at > now() - interval '24 hours'
GROUP BY origin`); aerr == nil {
		for arows.Next() {
			var origin string
			var n int
			if err := arows.Scan(&origin, &n); err == nil && n > 0 {
				label := "热播自动订阅"
				if origin == "library" {
					label = "库内缺集自动追更"
				}
				lines = append(lines, fmt.Sprintf("🤖 %s新增 %d 部（只追缺集）", label, n))
			}
		}
		arows.Close()
	}
	lines = append(lines, waitLines...)
	if len(lines) == 0 {
		return header + "\n近 24 小时无新候选。", nil
	}
	return capBrief(header+"\n近 24 小时有新候选/待确认：", lines), nil
}

// briefMaxRunes stays safely under Telegram's 4096-char message
// limit (counted in runes here, the conservative unit for CJK).
const briefMaxRunes = 3800

// capBrief joins header + lines, dropping trailing lines (with an
// omitted-count note) until the text fits briefMaxRunes.
func capBrief(header string, lines []string) string {
	for keep := len(lines); keep >= 0; keep-- {
		text := header
		if keep > 0 {
			text += "\n" + strings.Join(lines[:keep], "\n")
		}
		if omitted := len(lines) - keep; omitted > 0 {
			text += fmt.Sprintf("\n…其余 %d 部有新候选未列", omitted)
		}
		if len([]rune(text)) <= briefMaxRunes {
			return text
		}
	}
	// Header alone over the cap (pathological): hard-truncate.
	r := []rune(header)
	return string(r[:briefMaxRunes])
}

func episodeList(missing []int) string {
	if len(missing) <= 8 {
		parts := make([]string, len(missing))
		for i, ep := range missing {
			parts[i] = fmt.Sprintf("E%d", ep)
		}
		return strings.Join(parts, "、")
	}
	return fmt.Sprintf("E%d–E%d 等", missing[0], missing[len(missing)-1])
}

// SendDailyBrief sends today's brief at most once: the
// subs_brief_sent_date setting is marked only after the sender
// succeeds, so a failed send retries on the next call and a restart
// never resends a delivered brief. force=true resends regardless.
// Returns (sent, text, err); when already sent today it returns
// (false, "", nil) without building or sending.
func (e *Engine) SendDailyBrief(ctx context.Context, force bool) (bool, string, error) {
	if e.settings == nil {
		return false, "", errors.New("subs: settings not configured")
	}
	e.briefMu.Lock()
	defer e.briefMu.Unlock()

	today := e.now().In(e.location()).Format("2006-01-02")
	if !force {
		sent, err := e.settings.Get(ctx, SettingBriefSentDate, "")
		if err != nil {
			return false, "", err
		}
		if sent == today {
			return false, "", nil
		}
	}
	if e.opts.BriefSender == nil {
		return false, "", ErrNoBriefSender
	}
	text, err := e.BuildBrief(ctx)
	if err != nil {
		return false, "", err
	}
	if err := e.opts.BriefSender(ctx, text); err != nil {
		return false, text, err // not marked: retry next call
	}
	if err := e.settings.Set(ctx, SettingBriefSentDate, today); err != nil {
		// Delivered but unmarked: a later call may resend. Report
		// both facts rather than pretending it did not send.
		return true, text, fmt.Errorf("mark brief sent: %w", err)
	}
	return true, text, nil
}
