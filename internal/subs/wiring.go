package subs

// Batch-6 wiring: production candidate sources and the gated unlock
// hand-off, built from settings secrets.
//
// Candidate search (HDHaven / 聚影） runs whenever the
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
//   - 聚影：    jying_api_key (personal API Key, queries +
//     check-in) and/or jying_token (login token, unlock POSTs);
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
	KeyUnlockMaxPerItem   = "unlock_max_points_per_item"
	KeyUnlockUnlimited    = "unlock_max_points_unlimited"
	KeyUnlockMinReserve   = "unlock_min_balance_reserve"
	KeyHDHavenAppKey      = "hdhaven_app_key"
	KeyHDHavenAccessToken = "hdhaven_access_token"
	KeyJyingToken         = "jying_token"
	KeyJyingAPIKey        = "jying_api_key"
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
// the defaults (auto off, daily 0 = paused, per-run 1, direct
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
	cfg.MaxPointsPerItem = settingInt(ctx, settings, KeyUnlockMaxPerItem, 0)
	unlim, _ := settings.Get(ctx, KeyUnlockUnlimited, "0")
	cfg.MaxPointsUnlimited = boolx.Parse(unlim, false)
	cfg.MinBalanceReserve = settingInt(ctx, settings, KeyUnlockMinReserve, 0)
	return cfg
}

// UnlockClients bundles the resource-site clients built from
// settings, plus which of them actually have login state. Shared by
// subs (search/unlock), checkin (daily sign-in) and tgbot (link
// unlock) wiring.
type UnlockClients struct {
	HDHaven *unlock.HDHaven
	Jying   *unlock.Jying

	configured map[string]bool
	// Hash fingerprints the secret material the clients were built
	// from, so callers can cache and rebuild on re-login.
	Hash string
	// sourceHash fingerprints each source's own secret material
	// (P2-7): search cooldowns bind to it, so rotating one
	// source's key does not clear another source's 风控 cooldown.
	sourceHash map[string]string
}

// SourceHash returns the per-source secret fingerprint (falls
// back to the global Hash for hand-built test clients).
func (c *UnlockClients) SourceHash(source string) string {
	if c == nil {
		return ""
	}
	if h := c.sourceHash[source]; h != "" {
		return h
	}
	return c.Hash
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
	for _, s := range []string{unlock.SourceHDHaven, unlock.SourceJying} {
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
	jyingToken := settingStr(ctx, settings, KeyJyingToken)
	jyingAPIKey := settingStr(ctx, settings, KeyJyingAPIKey)

	clients := &UnlockClients{configured: map[string]bool{}}
	clients.HDHaven = unlock.NewHDHaven(appKey, accessToken)
	if base := settingStr(ctx, settings, "hdhaven_api_base"); base != "" {
		clients.HDHaven.BaseURL = base
	}
	clients.configured[unlock.SourceHDHaven] = appKey != "" && accessToken != ""

	clients.Jying = unlock.NewJying(jyingToken)
	clients.Jying.APIKey = jyingAPIKey
	if host := settingStr(ctx, settings, KeyJyingHost); host != "" {
		clients.Jying.BaseURL = host
	}
	if settings != nil {
		clients.Jying.OnTokenRefresh = func(token string) {
			// Persist rotation so the next construction does not
			// present a dead token. Best effort, short deadline.
			bg, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := settings.SetSecret(bg, KeyJyingToken, token); err != nil {
				slog.Default().Warn("jying token rotation: 落盘失败，令牌将在过期后失效", "err", err)
			}
		}
	}
	clients.configured[unlock.SourceJying] = jyingToken != "" || jyingAPIKey != ""

	// Hash every construction parameter: a change to any of them
	// (HDHaven token/base, 聚影 token/host, ...) must rebuild the
	// cached clients, not silently keep the old ones.
	sum := sha1.Sum([]byte(strings.Join([]string{
		appKey, accessToken, clients.HDHaven.BaseURL,
		jyingToken, jyingAPIKey, clients.Jying.BaseURL,
	}, "\x00")))
	clients.Hash = hex.EncodeToString(sum[:])
	fingerprint := func(parts ...string) string {
		h := sha1.Sum([]byte(strings.Join(parts, "\x00")))
		return hex.EncodeToString(h[:])
	}
	clients.sourceHash = map[string]string{
		unlock.SourceHDHaven: fingerprint(appKey, accessToken,
			clients.HDHaven.BaseURL),
		unlock.SourceJying: fingerprint(jyingToken, jyingAPIKey, clients.Jying.BaseURL),
	}
	return clients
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
	// jyingSearchAt is the rolling-window 聚影 search budget
	// (C1): max 6 searches per 30 minutes across runs, so
	// radar-triggered runs cannot burst the personal Key.
	// The 6s pacing / 65m cooldown are unchanged.
	jyingSearchAt []time.Time
	// clientOverride lets tests inject mock clients.
	clientOverride *UnlockClients
	// shareTransfer executes radar direct-link candidates
	// (Options.ShareTransfer); nil = record-only.
	shareTransfer ShareTransferFunc
	// shareAutoTransfer is the A4 只转缺集 path (Options);
	// nil = whole-pack only.
	shareAutoTransfer ShareAutoTransferFunc
	// magnetAdd executes unlocked magnet links (Options.MagnetAdd).
	magnetAdd func(ctx context.Context, magnet string) error
	// offerSubID/offerMissing/offerHave: the check round's
	// missing/have for A4 只转缺集 (runMu-serialized).
	offerSubID   int64
	offerMissing []int
	offerHave    []int
}

func (w *cloudWiring) setOfferContext(subID int64, missing, have []int) {
	w.mu.Lock()
	w.offerSubID, w.offerMissing, w.offerHave = subID, missing, have
	w.mu.Unlock()
}

func (w *cloudWiring) clearOfferContext() {
	w.mu.Lock()
	w.offerSubID, w.offerMissing, w.offerHave = 0, nil, nil
	w.mu.Unlock()
}

func (w *cloudWiring) offerContext(subID int64) (missing, have []int, ok bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.offerSubID != subID {
		return nil, nil, false
	}
	return w.offerMissing, w.offerHave, true
}

func newCloudWiring(pool *pgxpool.Pool, settings *store.Settings) *cloudWiring {
	return &cloudWiring{pool: pool, settings: settings, log: slog.Default()}
}

func (w *cloudWiring) beginRun() {
	w.mu.Lock()
	w.thisRun = 0 // jying window intentionally survives runs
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

// SourceCooldownDuration is how long a risk-restricted source
// （风控： 操作行为异常/已暂时限制） is paused, shared by every path
// that can hit the upstream account: subscription search,
// subscription unlock, check-in, TG-forwarded links, radar and
// the manual transfer endpoint. Before 2026-12-18 only search
// consulted it, so repeated TG forwards kept hammering a
// restricted account and extended the restriction. Persisted in
// settings so a restart does not resume hammering; a re-login of
// THAT source (its own fingerprint change, P2-7) clears it
// immediately — rotating another source's key must not.
const SourceCooldownDuration = 6 * time.Hour

// ThrottleCooldownDuration is for a plain HTTP 429 （请求过于频繁）
// with no explicit risk-restriction wording: a short pause, not
// the 6h 风控 cooldown.
const ThrottleCooldownDuration = 30 * time.Minute

// JyingThrottleCooldownDuration is the floor for any 聚影
// throttle / personal-Key cooldown without a declared recovery
// time. 2026-12-23 the upstream Key cooldown ran a full hour
// (07:12 → 08:12:28, "短时间内请求过于密集"); the previous 30m
// local pause would have retried mid-cooldown and risked
// escalation ("再次触发会升级处理"). 65m clears a 1h upstream
// window with buffer. When upstream declares a recovery time,
// that time + 5m wins instead (see MaybeStartSourceCooldown).
const JyingThrottleCooldownDuration = 65 * time.Minute

// maxJyingSearchesPerRun caps 聚影 candidate searches in one
// subscription round (poll is 30m): at most 6 subscriptions ×
// ≤5 paced requests per round; the rest wait for the next round
// (HDHaven still searches). Manual CheckOne is a single
// subscription and unaffected in practice.
const maxJyingSearchesPerRun = 6

// cooldownReasonMarker tags rows written with the current
// duration policy, so the legacy plain-429 migration cap in
// SourceCooldownUntil (which assumed a 6h row) never shortens a
// fresh 65m 聚影 row back into the upstream cooldown window.
const cooldownReasonMarker = " [cooldown-v2]"

// isPlainThrottleReason reports whether a cooldown reason is a
// plain rate-limit (429/请求过于频繁） rather than an explicit
// restriction or a declared personal-Key cooldown
// （冷静期/请求过于密集/异常调用）.
func isPlainThrottleReason(reason string) bool {
	for _, kw := range []string{
		"操作行为异常", "暂时限制", "账号受限", "风控限制",
		"冷静期", "请求过于密集", "异常调用", "暂时暂停",
	} {
		if strings.Contains(reason, kw) {
			return false
		}
	}
	return strings.Contains(reason, "429") || strings.Contains(reason, "请求过于频繁")
}

// isKeyCooldownReason reports a declared API-key cooldown
// （冷静期/请求过于密集/异常调用）: auto-recovering, ~1h upstream.
func isKeyCooldownReason(reason string) bool {
	for _, kw := range []string{"冷静期", "请求过于密集", "异常调用", "暂时暂停"} {
		if strings.Contains(reason, kw) {
			return true
		}
	}
	return false
}

func cooldownDurationFor(source, reason string) time.Duration {
	if isKeyCooldownReason(reason) {
		return JyingThrottleCooldownDuration
	}
	if isPlainThrottleReason(reason) {
		if source == unlock.SourceJying {
			return JyingThrottleCooldownDuration
		}
		return ThrottleCooldownDuration
	}
	return SourceCooldownDuration
}

func sourceCooldownKey(source string) string {
	return "source_cooldown_until_" + source
}

// SourceCooldownUntil returns the persisted shared-cooldown expiry
// for source, or zero when not cooling down / that source's login
// state changed. Legacy rows bound to the old global client hash
// are migrated to the per-source fingerprint in place, so
// deploying P2-7 does not itself clear a live 风控 cooldown.
//
// When no cooldown row exists yet, the latest unlock-ledger row
// for the source is consulted (pool may be nil): a failed
// restriction within the window seeds the cooldown from that
// failure time. This covers restrictions hit before this shared
// cooldown existed and any path that recorded the failure
// without starting the cooldown.
func SourceCooldownUntil(ctx context.Context, settings *store.Settings,
	clients *UnlockClients, source string, pool *pgxpool.Pool) time.Time {
	if settings == nil {
		return time.Time{}
	}
	v, _ := settings.Get(ctx, sourceCooldownKey(source), "")
	parts := strings.SplitN(v, "|", 3)
	if len(parts) < 2 {
		return seedCooldownFromLedger(ctx, settings, clients, source, pool)
	}
	hash := clients.SourceHash(source)
	if parts[1] != hash {
		globalHash := ""
		if clients != nil {
			globalHash = clients.Hash
		}
		if !(globalHash != "" && parts[1] == globalHash) {
			ClearSourceCooldown(ctx, settings, source)
			return time.Time{} // that source re-logged in; stale row gone
		}
		reason := ""
		if len(parts) > 2 {
			reason = parts[2]
		}
		bg, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		_ = settings.Set(bg, sourceCooldownKey(source),
			parts[0]+"|"+hash+"|"+reason)
		cancel()
	}
	until, err := time.Parse(time.RFC3339, parts[0])
	if err != nil || !until.After(time.Now()) {
		return time.Time{}
	}
	// Migrate pre-fix plain-429 rows: they were written with the
	// 6h duration, so start = until-6h and the effective expiry
	// is start+30m. Rows written under the current policy carry
	// cooldownReasonMarker and are never capped — a fresh 65m
	// 聚影 row must not be shortened into the upstream window.
	reason := ""
	if len(parts) > 2 {
		reason = parts[2]
	}
	if isPlainThrottleReason(reason) &&
		!strings.Contains(reason, cooldownReasonMarker) &&
		time.Until(until) > ThrottleCooldownDuration {
		capped := until.Add(-SourceCooldownDuration).Add(ThrottleCooldownDuration)
		if !capped.After(time.Now()) {
			return time.Time{}
		}
		return capped
	}
	return until
}

func seedCooldownFromLedger(ctx context.Context, settings *store.Settings,
	clients *UnlockClients, source string, pool *pgxpool.Pool) time.Time {
	if pool == nil {
		return time.Time{}
	}
	var status, detail string
	var updated time.Time
	err := pool.QueryRow(ctx, `
SELECT status, detail::text, updated_at FROM unlock_ledger
WHERE source=$1 ORDER BY updated_at DESC, id DESC LIMIT 1`,
		source).Scan(&status, &detail, &updated)
	if err != nil || status != unlock.StatusFailed {
		// The restriction may have been hit by check-in first,
		// with no ledger row at all.
		var success bool
		err = pool.QueryRow(ctx, `
SELECT success, detail, updated_at FROM checkin_records
WHERE source=$1 ORDER BY updated_at DESC, id DESC LIMIT 1`,
			source).Scan(&success, &detail, &updated)
		if err != nil || success {
			return time.Time{}
		}
	}
	until := updated.Add(cooldownDurationFor(source, detail))
	if !until.After(time.Now()) || !unlock.IsCooldownRestrictionText(detail) {
		return time.Time{}
	}
	seedReason := "ledger: 操作行为异常，已暂时限制"
	if isKeyCooldownReason(detail) {
		seedReason = "ledger: 个人 API Key 冷静期，短时间内请求过于密集"
	} else if isPlainThrottleReason(detail) {
		seedReason = "ledger: 请求过于频繁（429）"
	}
	bg, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_ = settings.Set(bg, sourceCooldownKey(source),
		until.Format(time.RFC3339)+"|"+clients.SourceHash(source)+
			"|"+seedReason+cooldownReasonMarker)
	slog.Default().Warn("source cooldown seeded from unlock ledger",
		"source", source, "until", until.Format("01-02 15:04"))
	return until
}

// ClearSourceCooldown drops any persisted cooldown row for
// source (re-bind success / stale fingerprint). Best effort.
func ClearSourceCooldown(ctx context.Context, settings *store.Settings, source string) {
	if settings == nil {
		return
	}
	bg, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_ = settings.Set(bg, sourceCooldownKey(source), "")
}

// StartSourceCooldown persists a fresh shared cooldown for source
// and returns its expiry. An already-active cooldown is extended
// only when the new expiry is later (never shortened).
func StartSourceCooldown(ctx context.Context, settings *store.Settings,
	clients *UnlockClients, source, reason string) time.Time {
	return startSourceCooldownUntil(ctx, settings, clients, source,
		time.Now().Add(cooldownDurationFor(source, reason)), reason)
}

// startSourceCooldownUntil persists a cooldown ending at until
// (never shortening an already-active one).
func startSourceCooldownUntil(ctx context.Context, settings *store.Settings,
	clients *UnlockClients, source string, until time.Time, reason string) time.Time {
	if settings == nil {
		return until
	}
	if cur := SourceCooldownUntil(ctx, settings, clients, source, nil); cur.After(until) {
		return cur
	}
	if !strings.Contains(reason, cooldownReasonMarker) {
		reason += cooldownReasonMarker
	}
	bg, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_ = settings.Set(bg, sourceCooldownKey(source),
		until.Format(time.RFC3339)+"|"+clients.SourceHash(source)+"|"+reason)
	slog.Default().Warn("source cooldown started", "source", source,
		"until", until.Format("01-02 15:04"), "reason", reason)
	return until
}

// MaybeStartSourceCooldown starts the shared cooldown when err is
// an explicit risk restriction; returns (until, true) then. An
// upstream-declared recovery time (Error.CooldownUntil) is
// honoured with a 5m buffer and never undercut by the local
// duration policy.
func MaybeStartSourceCooldown(ctx context.Context, settings *store.Settings,
	clients *UnlockClients, source string, err error) (time.Time, bool) {
	if !unlock.IsCooldownRestriction(err) {
		return time.Time{}, false
	}
	if e := unlock.AsError(err); e != nil && e.CooldownUntil.After(time.Now()) {
		until := e.CooldownUntil.Add(5 * time.Minute)
		// The local floor still applies if upstream declared a
		// shorter window than this source's throttle policy.
		if floor := time.Now().Add(cooldownDurationFor(source, err.Error())); floor.After(until) &&
			(isPlainThrottleReason(err.Error()) || isKeyCooldownReason(err.Error())) {
			until = floor
		}
		return startSourceCooldownUntil(ctx, settings, clients, source,
			until, err.Error()), true
	}
	return StartSourceCooldown(ctx, settings, clients, source, err.Error()), true
}

func (w *cloudWiring) cooldownUntil(ctx context.Context, source string, clients *UnlockClients) time.Time {
	return SourceCooldownUntil(ctx, w.settings, clients, source, w.pool)
}

// SearchCandidates implements CandidateSource over the sites.
func (w *cloudWiring) SearchCandidates(ctx context.Context, sub Subscription, missing []int) ([]CandidateInput, error) {
	inputs, _, err := w.SearchCandidatesStructured(ctx, sub, missing, "", nil)
	return inputs, err
}

// SearchCandidatesStructured is SearchCandidates with per-source
// structured results (P0 A1). Per-source failures are isolated:
// one dead login never blocks the other sources; only when every
// searched source fails does the search fail (subscription backs
// off). No configured source means "waiting", not an error —
// unless a single-source retry named that source, which is an
// explicit request and fails honestly. A restricted source
// （风控） enters a persisted search cooldown. When every
// searched source is in cooldown / restricted / failed, the
// search returns an error — never an empty success, which used
// to clear the fail streak and report "no resource yet" for a
// search that never ran. onlySource skips the other sources
// only: cooldown, the 聚影 window budget and all unlock gates
// downstream apply unchanged.
func (w *cloudWiring) SearchCandidatesStructured(ctx context.Context,
	sub Subscription, missing []int, onlySource string,
	emit func(SourceResult)) ([]CandidateInput, []SourceResult, error) {
	clients := w.clientsFor(ctx)
	var results []SourceResult
	report := func(r SourceResult) {
		r.Label = SourceLabel(r.Source)
		if r.Code == "" {
			r.Code = r.Status
		}
		results = append(results, r)
		if emit != nil {
			emit(r)
		}
	}
	if onlySource != "" && !ValidSearchSource(onlySource) {
		return nil, nil, fmt.Errorf("%w: 未知来源 %q（可选 hdhaven/jying）",
			ErrInvalid, onlySource)
	}
	sources := clients.Sources()
	if onlySource != "" {
		if !clients.Configured(onlySource) {
			report(SourceResult{Source: onlySource, Status: "not_configured",
				Message: SourceLabel(onlySource) + " 未配置登录，无法重试该源"})
			return nil, results, fmt.Errorf("%s 未配置登录", SourceLabel(onlySource))
		}
		sources = []string{onlySource}
	} else if len(sources) == 0 {
		for _, source := range knownSources {
			report(SourceResult{Source: source, Status: "not_configured",
				Message: SourceLabel(source) + " 未配置登录"})
		}
		return nil, results, nil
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
		started := time.Now()
		if until := w.cooldownUntil(ctx, source, clients); !until.IsZero() {
			w.log.Debug("subs source in search cooldown, skipping",
				"source", source, "until", until.Format("01-02 15:04"))
			msg := SourceLabel(source) + " 风控冷却中（至 " +
				until.Format("01-02 15:04:05") + "），本轮跳过"
			failures = append(failures, source+": 风控冷却中（至 "+
				until.Format("01-02 15:04:05")+"）")
			report(SourceResult{Source: source, Status: "cooldown",
				Message: msg, CooldownUntil: &until,
				DurationMS: time.Since(started).Milliseconds()})
			continue
		}
		if source == unlock.SourceJying {
			// Batch cap: bound 聚影 searches per round so a large
			// due batch cannot turn into a request burst against
			// the personal Key. Skipped subscriptions keep their
			// HDHaven results and rotate in next round. A
			// single-source retry consumes the same budget —
			// it never bypasses it.
			w.mu.Lock()
			cutoff := time.Now().Add(-30 * time.Minute)
			kept := w.jyingSearchAt[:0]
			for _, at := range w.jyingSearchAt {
				if at.After(cutoff) {
					kept = append(kept, at)
				}
			}
			w.jyingSearchAt = kept
			if len(w.jyingSearchAt) >= maxJyingSearchesPerRun {
				w.mu.Unlock()
				w.log.Debug("subs jying window budget reached, skipping",
					"sub", sub.ID, "cap", maxJyingSearchesPerRun)
				failures = append(failures, source+
					": 聚影搜索时间窗预算已满（30分钟6次），稍后再搜")
				report(SourceResult{Source: source, Status: "budget",
					Message:    "聚影搜索时间窗预算已满（30分钟6次），稍后再搜",
					DurationMS: time.Since(started).Milliseconds()})
				continue
			}
			w.jyingSearchAt = append(w.jyingSearchAt, time.Now())
			w.mu.Unlock()
		}
		cands, err := clients.Client(source).Search(ctx, query)
		dur := time.Since(started).Milliseconds()
		if err != nil {
			if unlock.IsSourceRestricted(err) {
				if until, startedCooldown := MaybeStartSourceCooldown(ctx, w.settings,
					clients, source, err); startedCooldown {
					failures = append(failures, source+": 来源受限（风控），已进入风控冷却")
					r := SourceResult{Source: source, Status: "restricted",
						Message: SourceLabel(source) +
							" 来源受限（风控/限流），已进入冷却（至 " +
							until.Format("01-02 15:04:05") + "）",
						DurationMS: dur}
					if !until.IsZero() {
						r.CooldownUntil = &until
					}
					// Plain 429 / key cooldown reads as
					// rate-limited, not 风控.
					if isPlainThrottleReason(err.Error()) ||
						isKeyCooldownReason(err.Error()) {
						r.Status = "rate_limited"
						r.Message = SourceLabel(source) +
							" 请求限流/冷静期，已暂停搜索（至 " +
							until.Format("01-02 15:04:05") + "）"
					}
					report(r)
				} else {
					// Dead login / recoverable session state: needs
					// re-binding, NOT a timed 风控 cooldown (2026-12-27:
					// a 401 was mislabelled 风控冷却 for 6h).
					failures = append(failures, source+": 登录失效，需重新绑定/登录（未启动风控冷却）: "+err.Error())
					report(SourceResult{Source: source, Status: "auth_expired",
						Message: SourceLabel(source) +
							" 登录失效，需重新绑定/登录（未启动风控冷却）",
						DurationMS: dur})
				}
				continue
			}
			w.log.Warn("subs candidate search failed", "source", source,
				"sub", sub.ID, "err", err)
			failures = append(failures, source+": "+err.Error())
			status := "error"
			msg := SourceLabel(source) + " 搜索失败：" + trimErr(err)
			if e := unlock.AsError(err); e != nil {
				switch e.Kind {
				case unlock.KindAuth:
					status = "auth_expired"
					msg = SourceLabel(source) + " 登录失效，需重新绑定/登录"
				case unlock.KindThrottle:
					status = "rate_limited"
					msg = SourceLabel(source) + " 请求限流，稍后再搜"
				case unlock.KindNotConfigured:
					status = "not_configured"
					msg = SourceLabel(source) + " 未配置登录"
				}
			}
			report(SourceResult{Source: source, Status: status,
				Message: msg, DurationMS: dur})
			continue
		}
		succeeded++
		n := 0
		for _, cand := range cands {
			if in, ok := candidateInput(cand); ok {
				out = append(out, in)
				n++
			}
		}
		if n > 0 {
			report(SourceResult{Source: source, Status: "ok",
				Message:        fmt.Sprintf("%s 找到 %d 个候选", SourceLabel(source), n),
				CandidateCount: n, DurationMS: dur})
		} else {
			report(SourceResult{Source: source, Status: "empty",
				Message:    SourceLabel(source) + " 暂无候选",
				DurationMS: dur})
		}
	}
	if succeeded == 0 {
		return nil, results, fmt.Errorf("candidate sources all unavailable: %s",
			strings.Join(failures, "; "))
	}
	return out, results, nil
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
		SubCandidateID: cand.ID,
	}
	if uc.Slug == "" && uc.ResourceID == "" {
		uc.Slug = cand.ResourceKey
	}
	return uc
}

// UnlockCandidateForConfirm reconstructs the unlock
// candidate for the TG paid-confirmation stash (C3).
func UnlockCandidateForConfirm(cand Candidate) unlock.Candidate {
	return unlockCandidate(cand)
}

// jyingCandidateMaxAge bounds how old a persisted 聚影
// candidate may be before its price is trusted for an unlock
// (no detail endpoint to re-check against, P2-3). Search
// re-finds touch updated_at, so a live candidate stays fresh;
// only pool candidates search no longer returns go stale.
const jyingCandidateMaxAge = 48 * time.Hour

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
	// 聚影 has no detail endpoint for the pre-spend price
	// re-check (P2-3), so a stale persisted candidate defers
	// until a fresh search re-sees it (UpsertCandidates
	// touches updated_at on re-find). Only NeedsUnlock
	// candidates can spend; free/link candidates proceed.
	if cand.Source == unlock.SourceJying && !cand.UpdatedAt.IsZero() &&
		time.Since(cand.UpdatedAt) > jyingCandidateMaxAge {
		var d candidateDetail
		_ = json.Unmarshal(cand.Detail, &d)
		if d.NeedsUnlock {
			w.log.Info("subs unlock deferred: stale jying candidate awaiting re-search",
				"sub", sub.ID, "updated_at", cand.UpdatedAt.Format("01-02 15:04"))
			return ErrCandidateDeferredPreSpend
		}
	}
	// Shared 风控 cooldown: a restricted source is not called
	// again from the subscription path either (search already
	// skips it). Ledger-reuse candidates (already unlocked, link
	// in hand) need no upstream call and proceed.
	if until := w.cooldownUntil(ctx, cand.Source, clients); !until.IsZero() {
		uc := unlockCandidate(cand)
		reused := false
		if uc.NeedsUnlock || uc.Link == "" {
			ledger0 := &PGLedger{Pool: w.pool}
			if e, ok, err := ledger0.Get(ctx, cand.Source, uc.ResourceKey()); err == nil &&
				ok && e.Status == unlock.StatusUnlocked && e.Link != "" {
				reused = true
			}
		} else {
			reused = true // visible link, no upstream unlock call
		}
		if !reused {
			w.log.Info("subs unlock deferred: source in cooldown",
				"source", cand.Source, "sub", sub.ID,
				"until", until.Format("01-02 15:04"))
			return ErrCandidateDeferredPreSpend
		}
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
	if err != nil {
		// Explicit 风控 restriction on unlock starts the shared
		// cooldown, so search/TG/manual stop calling too.
		MaybeStartSourceCooldown(ctx, w.settings, clients, cand.Source, err)
	}
	if err != nil && res.Link == "" {
		var gateErr *unlock.GateError
		var confirmErr *unlock.NeedsConfirmError
		switch {
		case errors.As(err, &gateErr), errors.As(err, &confirmErr),
			errors.Is(err, unlock.ErrUnlockPending),
			errors.Is(err, unlock.ErrPriceRecheckFailed),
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
	if !res.Reused && res.Status != "already_owned" && cand.Points > 0 {
		// C4: 0-point unlocks do not consume the per-run budget.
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
		case "115", "guangya":
			if w.shareTransfer == nil && w.shareAutoTransfer == nil {
				w.log.Warn("subs unlocked share link not transferred: chain not wired",
					"sub", sub.ID, "pan", pan)
				return ErrCandidateDeferred
			}
			if err := w.executeShareLink(ctx, sub, cand, link, pan, ""); err != nil {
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
	if w.shareTransfer == nil && w.shareAutoTransfer == nil {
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
	// A4: a visible 115/光鸭 share link goes through 只转缺集
	// when wired; resource pages (hdhaven/jying) still go
	// through the gated unlock chain whole-pack — the share
	// tree is only visible after unlock there.
	if pan := unlock.NormalizePan(uc.PanType, uc.Link); (pan == "115" || pan == "guangya") &&
		w.shareAutoTransfer != nil && sub.MediaType == MediaTV {
		if _, _, ok := w.offerContext(sub.ID); ok {
			if err := w.executeShareLink(ctx, sub, cand, uc.Link, pan, uc.AccessCode); err != nil {
				if errors.Is(err, ErrCandidateDeferred) {
					return ErrCandidateDeferred
				}
				return err
			}
			w.log.Info("subs radar candidate transferred (auto-select)",
				"sub", sub.ID, "pan", pan)
			return nil
		}
	}
	if w.shareTransfer == nil {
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

// executeShareLink transfers one 115/光鸭 share link for a
// subscription candidate. TV subscriptions with a known missing
// list go through A4 只转缺集 (flat selection, nested/unknown
// whole-pack fallback明示 in the result message); everything
// else keeps the whole-pack ShareTransfer chain. The
// cloud_write_enabled gate was already checked by OnCandidate;
// points gates live upstream of this (unlock already happened
// or the link was already visible).
func (w *cloudWiring) executeShareLink(ctx context.Context, sub Subscription,
	cand Candidate, link, pan, accessCode string) error {
	if w.shareAutoTransfer != nil && sub.MediaType == MediaTV {
		if missing, have, ok := w.offerContext(sub.ID); ok && len(missing) > 0 {
			res, err := w.shareAutoTransfer(ctx, SelectedTransferRequest{
				Title: cand.Title, Link: link, PanType: pan,
				AccessCode: accessCode, CandidateID: cand.ID, SubID: sub.ID,
			}, sub.Season, missing, have)
			if err != nil {
				return err
			}
			w.log.Info("subs auto-select transfer", "sub", sub.ID,
				"pan", pan, "status", res.Status, "message", res.Message)
			switch res.Status {
			case "ok", "exists":
				return nil
			case "deferred":
				return fmt.Errorf("%w: %s", ErrCandidateDeferred, res.Message)
			default:
				return fmt.Errorf("auto-select transfer: %s", res.Message)
			}
		}
	}
	if w.shareTransfer == nil {
		return ErrCandidateDeferred
	}
	return w.shareTransfer(ctx, cand.Title, link, pan, accessCode)
}
