package subs

// Batch-6 wiring: production candidate sources and the gated unlock
// hand-off, built from settings secrets.
//
// Candidate search (HDHaven / RE0 / 聚影） runs whenever the
// corresponding login state is present in settings; it only searches
// and records — scoring/vetoes stay in the engine. Unlock execution
// (OnCandidate) is gated twice, both default-off during parallel
// running with Tesee: cloud_write_enabled must be 1 AND the unlock
// gate (auto_unlock + daily/per-run budgets, 0 = paused) must allow
// it. While gated, OnCandidate returns ErrCandidateDeferred and the
// candidate simply stays pending (record-only mode, no points can
// be spent twice).
//
// Login-state setting keys (secrets, encrypted at rest, same names
// as Tesee so the batch-6 importer can carry them over):
//   - HDHaven: hdhaven_app_key + hdhaven_access_token
//   - RE0:     re0_session (JSON with cookies) or re0_cookie;
//     re0_api_base overrides the host. NOTE: RE0's secure-session
//     signing transport is not ported yet (unlock package scope);
//     without it RE0 calls carry only cookies and will typically
//     fail auth — the source then degrades per-source (logged,
//     other sources still searched) instead of failing the round.
//   - 聚影：    jying_token,
//     jying_host overrides the host. A rotated token reported by
//     the client is persisted back to jying_token.

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/cpx8906115/Tesee/core/episodemark"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cpx8906115/Tesee/core/boolx"
	"github.com/cpx8906115/Tesee/internal/store"
	"github.com/cpx8906115/Tesee/internal/unlock"
)

// Setting keys for the cloud wiring.
const (
	KeyWriteEnabled       = "cloud_write_enabled"
	KeyAutoUnlock         = "auto_unlock"
	KeyUnlockDailyMax     = "unlock_daily_max"
	KeyUnlockMaxPerRun    = "unlock_max_per_run"
	KeyHDHavenMaxPoints   = "hdhaven_direct_max_points"
	KeyRE0MaxPoints       = "re0_direct_max_points"
	KeyUnlockMaxPerItem   = "unlock_max_points_per_item"
	KeyUnlockMinReserve   = "unlock_min_balance_reserve"
	KeyHDHavenAppKey      = "hdhaven_app_key"
	KeyHDHavenAccessToken = "hdhaven_access_token"
	KeyRE0Session         = "re0_session"
	KeyRE0Cookie          = "re0_cookie"
	KeyRE0APIBase         = "re0_api_base"
	KeyJyingToken         = "jying_token"
	KeyJyingHost          = "jying_host"
)

// WriteEnabled reports the cloud_write_enabled gate.
func WriteEnabled(ctx context.Context, settings *store.Settings) bool {
	if settings == nil {
		return false
	}
	v, _ := settings.Get(ctx, KeyWriteEnabled, "0")
	return boolx.Parse(v, false)
}

func settingInt(ctx context.Context, settings *store.Settings, key string, def int) int {
	if settings == nil {
		return def
	}
	v, _ := settings.Get(ctx, key, "")
	if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
		return n
	}
	return def
}

func settingStr(ctx context.Context, settings *store.Settings, key string) string {
	if settings == nil {
		return ""
	}
	v, _ := settings.Get(ctx, key, "")
	return strings.TrimSpace(v)
}

// GateConfigFromSettings reads the unlock gate settings with
// Tesee's defaults (auto off, daily 0 = paused, per-run 3, direct
// caps 0 = free-only).
func GateConfigFromSettings(ctx context.Context, settings *store.Settings) unlock.GateConfig {
	cfg := unlock.DefaultGateConfig()
	if settings == nil {
		return cfg
	}
	auto, _ := settings.Get(ctx, KeyAutoUnlock, "0")
	cfg.AutoUnlock = boolx.Parse(auto, false)
	cfg.DailyMax = settingInt(ctx, settings, KeyUnlockDailyMax, cfg.DailyMax)
	cfg.PerRunMax = settingInt(ctx, settings, KeyUnlockMaxPerRun, cfg.PerRunMax)
	cfg.HDHavenDirectMaxPoints = settingInt(ctx, settings, KeyHDHavenMaxPoints, 0)
	cfg.RE0DirectMaxPoints = settingInt(ctx, settings, KeyRE0MaxPoints, 0)
	cfg.MaxPointsPerItem = settingInt(ctx, settings, KeyUnlockMaxPerItem, 0)
	cfg.MinBalanceReserve = settingInt(ctx, settings, KeyUnlockMinReserve, 0)
	return cfg
}

// UnlockClients bundles the three resource-site clients built from
// settings, plus which of them actually have login state. Shared by
// subs (search/unlock), checkin (daily sign-in) and tgbot (link
// unlock) wiring.
type UnlockClients struct {
	HDHaven *unlock.HDHaven
	RE0     *unlock.RE0
	Jying   *unlock.Jying

	configured map[string]bool
	// Hash fingerprints the secret material the clients were built
	// from, so callers can cache and rebuild on re-login.
	Hash string
}

// Client returns the unlock.Client for a source name, or nil.
func (c *UnlockClients) Client(source string) unlock.Client {
	if c == nil {
		return nil
	}
	switch source {
	case unlock.SourceHDHaven:
		if c.HDHaven != nil {
			return c.HDHaven
		}
	case unlock.SourceRE0:
		if c.RE0 != nil {
			return c.RE0
		}
	case unlock.SourceJying:
		if c.Jying != nil {
			return c.Jying
		}
	}
	return nil
}

// Configured reports whether login state for source is present.
func (c *UnlockClients) Configured(source string) bool {
	return c != nil && c.configured[source]
}

// Sources lists configured source names in search order.
func (c *UnlockClients) Sources() []string {
	var out []string
	for _, s := range []string{unlock.SourceHDHaven, unlock.SourceRE0, unlock.SourceJying} {
		if c.Configured(s) {
			out = append(out, s)
		}
	}
	return out
}

// NewUnlockClients builds the site clients from settings secrets.
// Clients are always constructed (so endpoints can be probed), but
// Configured() gates actual use. Base-URL overrides for mocks can
// be applied to the returned clients by the caller.
func NewUnlockClients(ctx context.Context, settings *store.Settings) *UnlockClients {
	appKey := settingStr(ctx, settings, KeyHDHavenAppKey)
	accessToken := settingStr(ctx, settings, KeyHDHavenAccessToken)
	re0Session := settingStr(ctx, settings, KeyRE0Session)
	re0Cookie := settingStr(ctx, settings, KeyRE0Cookie)
	if re0Cookie == "" {
		re0Cookie = cookieFromRE0Session(re0Session)
	}
	jyingToken := settingStr(ctx, settings, KeyJyingToken)

	clients := &UnlockClients{configured: map[string]bool{}}
	clients.HDHaven = unlock.NewHDHaven(appKey, accessToken)
	if base := settingStr(ctx, settings, "hdhaven_api_base"); base != "" {
		clients.HDHaven.BaseURL = base
	}
	clients.configured[unlock.SourceHDHaven] = appKey != "" && accessToken != ""

	headers := http.Header{}
	if re0Cookie != "" {
		headers.Set("Cookie", re0Cookie)
	}
	clients.RE0 = unlock.NewRE0(headers)
	clients.RE0.SessionJSON = re0Session
	clients.RE0.Username = settingStr(ctx, settings, "re0_username")
	clients.RE0.Password = settingStr(ctx, settings, "re0_password")
	if settings != nil {
		clients.RE0.OnSession = func(sessionJSON string) {
			bg, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = settings.SetSecret(bg, KeyRE0Session, sessionJSON)
		}
	}
	if base := settingStr(ctx, settings, KeyRE0APIBase); base != "" {
		clients.RE0.BaseURL = base
	}
	clients.configured[unlock.SourceRE0] = re0Cookie != "" || re0Session != "" ||
		(clients.RE0.Username != "" && clients.RE0.Password != "")

	clients.Jying = unlock.NewJying(jyingToken)
	if host := settingStr(ctx, settings, KeyJyingHost); host != "" {
		clients.Jying.BaseURL = host
	}
	if settings != nil {
		clients.Jying.OnTokenRefresh = func(token string) {
			// Persist rotation so the next construction does not
			// present a dead token. Best effort, short deadline.
			bg, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = settings.SetSecret(bg, KeyJyingToken, token)
		}
	}
	clients.configured[unlock.SourceJying] = jyingToken != ""

	// Hash every construction parameter: a change to any of them
	// (RE0 session/username/password, HDHaven base, ...) must
	// rebuild the cached clients, not silently keep the old ones.
	sum := sha1.Sum([]byte(strings.Join([]string{
		appKey, accessToken, clients.HDHaven.BaseURL,
		re0Session, re0Cookie, clients.RE0.Username,
		clients.RE0.Password, clients.RE0.BaseURL,
		jyingToken, clients.Jying.BaseURL,
	}, "\x00")))
	clients.Hash = hex.EncodeToString(sum[:])
	return clients
}

// cookieFromRE0Session extracts a Cookie header value from the
// Tesee re0_session JSON ({cookies:{name:value,...}}).
func cookieFromRE0Session(raw string) string {
	if raw == "" {
		return ""
	}
	var s struct {
		Cookies map[string]string `json:"cookies"`
	}
	if err := json.Unmarshal([]byte(raw), &s); err != nil || len(s.Cookies) == 0 {
		return ""
	}
	names := make([]string, 0, len(s.Cookies))
	for name := range s.Cookies {
		names = append(names, name)
	}
	// Deterministic order for stable hashing.
	for i := 1; i < len(names); i++ {
		for j := i; j > 0 && names[j] < names[j-1]; j-- {
			names[j], names[j-1] = names[j-1], names[j]
		}
	}
	parts := make([]string, 0, len(names))
	for _, name := range names {
		if v := s.Cookies[name]; v != "" {
			parts = append(parts, name+"="+v)
		}
	}
	return strings.Join(parts, "; ")
}

// PGLedger aliases unlock.PGLedger (single ledger implementation).
type PGLedger = unlock.PGLedger

// UnlockUsage computes today's gate usage from the ledger (local
// date boundary; only paid unlocks count toward the daily quota).
func UnlockUsage(ctx context.Context, ledger unlock.Ledger, loc *time.Location, thisRun int) (unlock.Usage, error) {
	if loc == nil {
		if l, err := time.LoadLocation("Asia/Shanghai"); err == nil {
			loc = l
		} else {
			loc = time.Local
		}
	}
	now := time.Now().In(loc)
	midnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	today, err := ledger.CountSince(ctx, midnight)
	if err != nil {
		return unlock.Usage{}, err
	}
	return unlock.Usage{Today: today, ThisRun: thisRun}, nil
}

// --- candidate source + gated unlock -----------------------------------------

type cloudWiring struct {
	pool     *pgxpool.Pool
	settings *store.Settings
	log      *slog.Logger

	mu      sync.Mutex
	clients *UnlockClients
	thisRun int // unlocks performed in the current RunOnce
	// clientOverride lets tests inject mock clients.
	clientOverride *UnlockClients
	// shareTransfer executes radar direct-link candidates
	// (Options.ShareTransfer); nil = record-only.
	shareTransfer ShareTransferFunc
	// magnetAdd executes unlocked magnet links (Options.MagnetAdd).
	magnetAdd func(ctx context.Context, magnet string) error
}

func newCloudWiring(pool *pgxpool.Pool, settings *store.Settings) *cloudWiring {
	return &cloudWiring{pool: pool, settings: settings, log: slog.Default()}
}

func (w *cloudWiring) beginRun() {
	w.mu.Lock()
	w.thisRun = 0
	w.mu.Unlock()
}

// clientsFor returns cached clients, rebuilding when the stored
// secrets changed (re-login takes effect without restart; rate
// limiter state otherwise survives across subscriptions).
func (w *cloudWiring) clientsFor(ctx context.Context) *UnlockClients {
	if w.clientOverride != nil {
		return w.clientOverride
	}
	fresh := NewUnlockClients(ctx, w.settings)
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.clients != nil && w.clients.Hash == fresh.Hash {
		return w.clients
	}
	w.clients = fresh
	return fresh
}

// sourceCooldownDuration is how long a restricted source
// （风控： 操作行为异常/页面过期/权限受限） is paused for SEARCH.
// Check-in and manual unlock are unaffected (they do not go
// through SearchCandidates). Persisted in settings so a restart
// does not resume hammering a restricted account; a re-login
// (client hash change) clears it immediately.
const sourceCooldownDuration = 6 * time.Hour

func sourceCooldownKey(source string) string {
	return "source_cooldown_until_" + source
}

// cooldownUntil returns the persisted search-cooldown expiry for
// source, or zero when not cooling down / login state changed.
func (w *cloudWiring) cooldownUntil(ctx context.Context, source, hash string) time.Time {
	if w.settings == nil {
		return time.Time{}
	}
	v, _ := w.settings.Get(ctx, sourceCooldownKey(source), "")
	parts := strings.SplitN(v, "|", 3)
	if len(parts) < 2 || parts[1] != hash {
		return time.Time{}
	}
	until, err := time.Parse(time.RFC3339, parts[0])
	if err != nil || !until.After(time.Now()) {
		return time.Time{}
	}
	return until
}

func (w *cloudWiring) startCooldown(ctx context.Context, source, hash, reason string) {
	if w.settings == nil {
		return
	}
	until := time.Now().Add(sourceCooldownDuration)
	bg, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_ = w.settings.Set(bg, sourceCooldownKey(source),
		until.Format(time.RFC3339)+"|"+hash+"|"+reason)
	w.log.Warn("subs source search cooldown started", "source", source,
		"until", until.Format("01-02 15:04"), "reason", reason)
}

// SearchCandidates implements CandidateSource over the three sites.
// Per-source failures are isolated: one dead login never blocks the
// other sources; only when every configured source fails does the
// search fail (subscription backs off). No configured source means
// "waiting", not an error. A restricted source (RE0 风控） enters
// a persisted search cooldown. When every configured source is in
// cooldown / restricted / failed, the search returns an error —
// never an empty success, which used to clear the fail streak and
// report "no resource yet" for a search that never ran.
func (w *cloudWiring) SearchCandidates(ctx context.Context, sub Subscription, missing []int) ([]CandidateInput, error) {
	clients := w.clientsFor(ctx)
	sources := clients.Sources()
	if len(sources) == 0 {
		return nil, nil
	}
	query := unlock.SearchQuery{
		MediaType:       sub.MediaType,
		Title:           sub.Title,
		IncludeUnlocked: true, // already-owned resources cost 0 to reuse
	}
	if sub.TmdbID > 0 {
		query.TMDBID = strconv.FormatInt(sub.TmdbID, 10)
	}
	var out []CandidateInput
	var failures []string
	succeeded := 0
	for _, source := range sources {
		if until := w.cooldownUntil(ctx, source, clients.Hash); !until.IsZero() {
			w.log.Debug("subs source in search cooldown, skipping",
				"source", source, "until", until.Format("01-02 15:04"))
			failures = append(failures, source+": 搜索冷却中（至 "+
				until.Format("01-02 15:04")+"）")
			continue
		}
		cands, err := clients.Client(source).Search(ctx, query)
		if err != nil {
			if unlock.IsSourceRestricted(err) {
				w.startCooldown(ctx, source, clients.Hash, err.Error())
				failures = append(failures, source+": 来源受限（风控），已进入搜索冷却")
				continue
			}
			w.log.Warn("subs candidate search failed", "source", source,
				"sub", sub.ID, "err", err)
			failures = append(failures, source+": "+err.Error())
			continue
		}
		succeeded++
		for _, cand := range cands {
			if in, ok := candidateInput(cand); ok {
				out = append(out, in)
			}
		}
	}
	if succeeded == 0 {
		return nil, fmt.Errorf("candidate sources all unavailable: %s",
			strings.Join(failures, "; "))
	}
	return out, nil
}

// candidateDetail is the opaque Detail persisted with a candidate:
// everything OnCandidate needs to reconstruct the unlock candidate.
type candidateDetail struct {
	Slug         string `json:"slug,omitempty"`
	ResourceID   string `json:"resource_id,omitempty"`
	Ticket       string `json:"ticket,omitempty"`
	PanType      string `json:"pan_type,omitempty"`
	Link         string `json:"link,omitempty"`
	AccessCode   string `json:"access_code,omitempty"`
	NeedsUnlock  bool   `json:"needs_unlock,omitempty"`
	PriceUnknown bool   `json:"price_unknown,omitempty"`
	SizeBytes    int64  `json:"size_bytes,omitempty"`
	Resolution   string `json:"resolution,omitempty"`
	EpisodeRange string `json:"episode_range,omitempty"`
	TMDBID       string `json:"tmdb_id,omitempty"`
	MediaType    string `json:"media_type,omitempty"`
}

// parseEpisodeRange: episodemark.ParseCandidateRange (shared candidate-range口径).
var parseEpisodeRange = episodemark.ParseCandidateRange

func candidateInput(cand unlock.Candidate) (CandidateInput, bool) {
	key := cand.ResourceKey()
	if cand.Source == "" || key == "" {
		return CandidateInput{}, false
	}
	season, from, to := parseEpisodeRange(cand.EpisodeRange)
	detail, _ := json.Marshal(candidateDetail{
		Slug: cand.Slug, ResourceID: cand.ResourceID, Ticket: cand.Ticket,
		PanType: cand.PanType, Link: cand.Link, AccessCode: cand.AccessCode,
		NeedsUnlock: cand.NeedsUnlock, PriceUnknown: cand.PriceUnknown, SizeBytes: cand.SizeBytes,
		Resolution: cand.Resolution, EpisodeRange: cand.EpisodeRange,
		TMDBID: cand.TMDBID, MediaType: cand.MediaType,
	})
	return CandidateInput{
		Source: cand.Source, ResourceKey: key, Title: cand.Title,
		Year: cand.Year, Season: season, EpisodeFrom: from, EpisodeTo: to,
		Points: cand.Points, Detail: detail,
	}, true
}

// unlockCandidate reconstructs the unlock candidate from a persisted
// subscription candidate.
func unlockCandidate(cand Candidate) unlock.Candidate {
	var d candidateDetail
	_ = json.Unmarshal(cand.Detail, &d)
	uc := unlock.Candidate{
		Source: cand.Source, Slug: d.Slug, Title: cand.Title,
		MediaType: d.MediaType, TMDBID: d.TMDBID, Year: cand.Year,
		EpisodeRange: d.EpisodeRange, Resolution: d.Resolution,
		SizeBytes: d.SizeBytes, PanType: d.PanType, Points: cand.Points,
		Link: d.Link, AccessCode: d.AccessCode, ResourceID: d.ResourceID,
		Ticket: d.Ticket, NeedsUnlock: d.NeedsUnlock, PriceUnknown: d.PriceUnknown,
	}
	if uc.Slug == "" && uc.ResourceID == "" {
		uc.Slug = cand.ResourceKey
	}
	return uc
}

// OnCandidate is the gated unlock hand-off. While either gate is
// closed it defers without touching upstream or the ledger.
func (w *cloudWiring) OnCandidate(ctx context.Context, sub Subscription, cand Candidate) error {
	if !WriteEnabled(ctx, w.settings) {
		return ErrCandidateDeferredPreSpend
	}
	if cand.Source == "radar" {
		return w.onRadarCandidate(ctx, sub, cand)
	}
	clients := w.clientsFor(ctx)
	client := clients.Client(cand.Source)
	if client == nil || !clients.Configured(cand.Source) {
		w.log.Warn("subs unlock deferred: source not configured",
			"source", cand.Source, "sub", sub.ID)
		return ErrCandidateDeferredPreSpend
	}
	ledger := &PGLedger{Pool: w.pool}
	w.mu.Lock()
	thisRun := w.thisRun
	w.mu.Unlock()
	usage, err := UnlockUsage(ctx, ledger, nil, thisRun)
	if err != nil {
		return fmt.Errorf("unlock usage: %w", err)
	}
	svc := &unlock.Service{Ledger: ledger, Gate: GateConfigFromSettings(ctx, w.settings)}
	res, err := svc.Unlock(ctx, client, unlockCandidate(cand), unlock.Options{Usage: usage})
	if err != nil && res.Link == "" {
		var gateErr *unlock.GateError
		var confirmErr *unlock.NeedsConfirmError
		switch {
		case errors.As(err, &gateErr), errors.As(err, &confirmErr),
			errors.Is(err, unlock.ErrUnlockPending),
			unlock.IsSourceRestricted(err):
			// Gate/pending/restricted: defer without counting a
			// subscription failure streak. A restricted source
			// （风控） must not be hammered by streak retries.
			w.log.Info("subs unlock deferred by gate", "source", cand.Source,
				"sub", sub.ID, "reason", err.Error())
			return ErrCandidateDeferredPreSpend
		default:
			return err
		}
	}
	if err != nil {
		// Unlock succeeded but the ledger Complete write failed:
		// the link is real and points were spent — keep it, do
		// not report failure (which would invite a re-unlock).
		w.log.Warn("subs unlock succeeded, ledger record failed",
			"source", cand.Source, "sub", sub.ID, "err", err)
	}
	if !res.Reused && res.Status != "already_owned" {
		w.mu.Lock()
		w.thisRun++
		w.mu.Unlock()
	}
	w.log.Info("subs candidate unlocked", "source", cand.Source, "sub", sub.ID,
		"pan", res.PanType, "points_cost", res.PointsCost, "status", res.Status)
	// Execute the unlocked link, or the subscription never
	// actually fills the gap: share links go through the same
	// transfer chain as radar/manual links, magnets go to qB
	// (category tesee -> qb-archive -> cloud STRM). A failure
	// here leaves the candidate pending; the next check reuses
	// the ledger link (no double spend) and retries execution.
	if res.Link == "" {
		return nil
	}
	// Multi-line results: execute every line, succeed only when
	// all of them did. Partial success stays pending; the retry
	// reuses the ledger link and the transfer/qB idempotency
	// anchors make re-executing landed lines harmless.
	for _, link := range unlock.SplitLinks(res.Link) {
		switch pan := unlock.NormalizePan(res.PanType, link); pan {
		case "115", "guangya", "123":
			if w.shareTransfer == nil {
				w.log.Warn("subs unlocked share link not transferred: chain not wired",
					"sub", sub.ID, "pan", pan)
				return ErrCandidateDeferred
			}
			if err := w.shareTransfer(ctx, cand.Title, link, pan, ""); err != nil {
				if errors.Is(err, ErrCandidateDeferred) {
					// Post-unlock deferral: never PreSpend,
					// or checkOne would unlock the next
					// candidate for the same episodes.
					return ErrCandidateDeferred
				}
				return fmt.Errorf("transfer unlocked link: %w", err)
			}
			w.log.Info("subs unlocked link transferred", "sub", sub.ID, "pan", pan)
		case "magnet":
			if w.magnetAdd == nil {
				w.log.Warn("subs unlocked magnet not added: qB not wired", "sub", sub.ID)
				return ErrCandidateDeferred
			}
			if err := w.magnetAdd(ctx, link); err != nil {
				return fmt.Errorf("add unlocked magnet to qB: %w", err)
			}
			w.log.Info("subs unlocked magnet added to qB", "sub", sub.ID)
		default:
			w.log.Warn("subs unlocked link has unsupported pan type",
				"sub", sub.ID, "pan", res.PanType)
			return ErrCandidateDeferred
		}
	}
	return nil
}

// onRadarCandidate executes a radar candidate: the link is already
// visible, so there is no search/unlock step here — execution is
// the injected ShareTransfer (the TG/manual link chain in
// production), which applies the direct points caps to resource
// pages (HDHaven cap 0 => paid needs confirmation => deferred)
// and transfers share links directly. It deliberately does not
// consume the unlock daily/per-run budget: no points are spent by
// this hand-off itself, and any points a resource-page unlock
// spends go through that chain's own ledger/caps. The
// cloud_write_enabled gate was already checked by OnCandidate.
func (w *cloudWiring) onRadarCandidate(ctx context.Context, sub Subscription, cand Candidate) error {
	if w.shareTransfer == nil {
		w.log.Warn("subs radar candidate deferred: share transfer not wired",
			"sub", sub.ID)
		return ErrCandidateDeferredPreSpend
	}
	uc := unlockCandidate(cand)
	if uc.Link == "" {
		w.log.Warn("subs radar candidate deferred: no link in detail",
			"sub", sub.ID)
		return ErrCandidateDeferredPreSpend
	}
	if err := w.shareTransfer(ctx, cand.Title, uc.Link, uc.PanType, uc.AccessCode); err != nil {
		if errors.Is(err, ErrCandidateDeferred) {
			w.log.Info("subs radar candidate deferred", "sub", sub.ID,
				"pan", uc.PanType, "reason", err.Error())
			return ErrCandidateDeferred
		}
		return err
	}
	w.log.Info("subs radar candidate transferred", "sub", sub.ID, "pan", uc.PanType)
	return nil
}
