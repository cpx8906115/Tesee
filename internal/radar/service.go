package radar

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/cpx8906115/Tesee/core/episodemark"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cpx8906115/Tesee/core/httpx"
	"github.com/cpx8906115/Tesee/internal/store"
	"github.com/cpx8906115/Tesee/internal/subs"
)

// Setting keys (same names as Tesee, so imported settings carry
// over). radar_state is new: per-channel last_id/status JSON,
// kept in settings instead of a table so no schema migration is
// needed; it is internal state, hidden from the settings UI.
const (
	KeyChannels = "radar_channels"
	KeyState    = "radar_state"
	KeyInterval = "radar_poll_interval_sec"
	// KeyPendingNotify persists matched-post notifications whose
	// TG send failed, retried next round (candidates are already
	// recorded and posts marked done, so retrying the text can
	// neither duplicate candidates nor re-notify successes).
	KeyPendingNotify = "radar_pending_notify"
	// KeyAliasCache caches TMDB alternative titles per
	// subscription TMDB id (JSON map id -> {titles, fetched_at,
	// try_at}) so alias matching costs one TMDB call per
	// subscription per month, not one per poll. Internal state,
	// hidden from the settings UI (not in its whitelist).
	KeyAliasCache = "radar_alias_cache"

	// Legacy Tesee keys, unified into the canonical keys above by
	// CleanupLegacyKeys and then deleted: radar_channel_names
	// (plain name list) -> radar_channels, radar_interval_sec ->
	// radar_poll_interval_sec, radar_dead_channels (channel ->
	// date) -> radar_state unavailable marks.
	KeyLegacyNames    = "radar_channel_names"
	KeyLegacyInterval = "radar_interval_sec"
	KeyLegacyDead     = "radar_dead_channels"

	// DefaultChannel is Tesee's built-in default when
	// radar_channels is unset. Setting radar_channels to "[]"
	// disables the radar entirely.
	DefaultChannel = "hdhavenpd"
)

// Channel statuses reported to the UI. "never" = configured but
// not scanned yet (never shown as healthy); "unavailable" = no
// public preview / does not exist, with Reason; "error" =
// transient fetch failure, with Reason.
const (
	StatusOK          = "ok"
	StatusUnavailable = "unavailable"
	StatusError       = "error"
	StatusNever       = "never"
)

var ErrAlreadyRunning = errors.New("radar scan already running")

// Channel is one configured radar channel.
type Channel struct {
	Name    string `json:"name"`
	Label   string `json:"label,omitempty"`
	Enabled bool   `json:"enabled"`
	// Group is the Sy-style channel bucket: multi （多盘聚合）,
	// 115 （115网盘） or guangya （光鸭云盘）. Empty = inferred.
	Group string `json:"group,omitempty"`
}

// ChannelGroup normalizes/infers a channel bucket.
func ChannelGroup(c Channel) string {
	switch c.Group {
	case "multi", "115", "guangya":
		return c.Group
	}
	hay := strings.ToLower(c.Name + " " + c.Label)
	switch {
	case strings.Contains(hay, "guangya") || strings.Contains(hay, "光鸭"):
		return "guangya"
	case strings.Contains(hay, "115") || strings.Contains(hay, "oneonefive"):
		return "115"
	default:
		return "multi"
	}
}

// channelState is the persisted per-channel state (radar_state).
type channelState struct {
	LastID    int64      `json:"last_id"`
	Status    string     `json:"status"`
	Reason    string     `json:"reason,omitempty"`
	CheckedAt *time.Time `json:"checked_at,omitempty"`
	LastPosts int        `json:"last_posts"`
	// DoneIDs are posts already processed successfully above
	// LastID (P2-4): when a failed post or an unconnected
	// fetch gap blocks watermark advance, the next poll
	// re-fetches them and must neither re-process nor
	// re-notify. Pruned once LastID passes them.
	DoneIDs []int64 `json:"done_ids,omitempty"`
}

// ChannelStatus is one channel + its state, for the admin API/UI.
type ChannelStatus struct {
	Name      string     `json:"name"`
	Label     string     `json:"label,omitempty"`
	Enabled   bool       `json:"enabled"`
	Group     string     `json:"group"`
	Status    string     `json:"status"`
	Reason    string     `json:"reason,omitempty"`
	LastID    int64      `json:"last_id"`
	CheckedAt *time.Time `json:"checked_at,omitempty"`
	LastPosts int        `json:"last_posts"`
}

// ChannelResult is one channel's outcome in a run.
type ChannelResult struct {
	Channel    string `json:"channel"`
	Status     string `json:"status"`
	Reason     string `json:"reason,omitempty"`
	Posts      int    `json:"posts"`
	Matched    int    `json:"matched"`
	Candidates int    `json:"candidates"`
	Unmatched  int    `json:"unmatched"`
	Skipped    bool   `json:"skipped,omitempty"`
}

// Summary is one RunOnce outcome.
type Summary struct {
	Channels   int             `json:"channels"` // attempted (not skipped)
	Posts      int             `json:"posts"`
	Matched    int             `json:"matched"`
	Candidates int             `json:"candidates"`
	Unmatched  int             `json:"unmatched"`
	Note       string          `json:"note,omitempty"`
	Errors     []string        `json:"errors,omitempty"`
	Results    []ChannelResult `json:"results,omitempty"`
	Error      string          `json:"error,omitempty"` // set when every attempted channel failed
}

// ErrAllFailed: every attempted channel failed/unavailable. The
// Summary is still returned; the error keeps the job honest.
var ErrAllFailed = errors.New("radar: 全部频道扫描失败")

// Options bundles the service dependencies. Subs may be nil
// (fetch + notify only, nothing enters the candidate flow);
// Notify may be nil. Only posts matching a subscription are
// notified (one aggregate per round); unmatched posts are only
// counted and visible on the radar page, never pushed.
type Options struct {
	Settings *store.Settings
	Subs     *subs.Engine
	Client   *Client
	Notify   func(ctx context.Context, text string) error
	Logger   *slog.Logger
	Now      func() time.Time
	// AliasFetcher returns a work's TMDB alternative titles
	// (English/original/regional names) for alias matching.
	// Nil disables alias matching; title/TMDB-id matching is
	// unaffected. Results are cached in settings
	// (KeyAliasCache), so this is called rarely.
	AliasFetcher func(ctx context.Context, mediaType string, tmdbID int64) ([]string, error)
	// OnMatch fires after a post matched a following
	// subscription (C1: trigger subs-run, debounced by caller).
	OnMatch func()
}

// Service is the radar engine. Safe for concurrent use; RunOnce
// is mutually exclusive with itself.
type Service struct {
	settings     *store.Settings
	subs         *subs.Engine
	client       *Client
	notify       func(ctx context.Context, text string) error
	log          *slog.Logger
	nowFn        func() time.Time
	aliasFetcher func(ctx context.Context, mediaType string, tmdbID int64) ([]string, error)
	onMatch      func()

	runMu  sync.Mutex
	logMu  sync.Mutex
	logged map[string]bool // channel|status|date already logged
}

func New(opts Options) *Service {
	s := &Service{
		settings: opts.Settings, subs: opts.Subs, client: opts.Client,
		notify: opts.Notify, log: opts.Logger, nowFn: opts.Now,
		aliasFetcher: opts.AliasFetcher, onMatch: opts.OnMatch,
		logged: map[string]bool{},
	}
	if s.client == nil {
		s.client = &Client{}
	}
	if s.log == nil {
		s.log = slog.Default()
	}
	return s
}

func (s *Service) now() time.Time {
	if s.nowFn != nil {
		return s.nowFn()
	}
	return time.Now()
}

func (s *Service) location() *time.Location {
	if loc, err := time.LoadLocation("Asia/Shanghai"); err == nil {
		return loc
	}
	return time.Local
}

// --- channel config -----------------------------------------------------------

// Channels reads radar_channels: a JSON array of
// {"name","label","enabled"} (or bare strings), or a
// comma/newline separated list (Tesee parity). Unset/empty falls
// back to the Tesee default channel; "[]" means no channels.
func (s *Service) Channels(ctx context.Context) []Channel {
	raw := ""
	if s.settings != nil {
		raw, _ = s.settings.Get(ctx, KeyChannels, "")
	}
	return ParseChannels(raw)
}

// ParseChannels is the pure config parser (exported for tests).
func ParseChannels(raw string) []Channel {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return []Channel{{Name: DefaultChannel, Label: DefaultChannel, Enabled: true}}
	}
	var out []Channel
	seen := map[string]bool{}
	add := func(name, label string, enabled bool, group ...string) {
		name = NormalizeChannel(name)
		if name == "" || seen[name] {
			return
		}
		seen[name] = true
		if label == "" {
			label = name
		}
		g := ""
		if len(group) > 0 {
			g = group[0]
		}
		ch := Channel{Name: name, Label: label, Enabled: enabled, Group: g}
		ch.Group = ChannelGroup(ch)
		out = append(out, ch)
	}
	if strings.HasPrefix(raw, "[") {
		var items []json.RawMessage
		if err := json.Unmarshal([]byte(raw), &items); err == nil {
			for _, item := range items {
				var name string
				if json.Unmarshal(item, &name) == nil {
					add(name, "", true)
					continue
				}
				var obj struct {
					Name    string          `json:"name"`
					Channel string          `json:"channel"`
					Label   string          `json:"label"`
					Group   string          `json:"group"`
					Enabled json.RawMessage `json:"enabled"`
				}
				if json.Unmarshal(item, &obj) == nil {
					n := obj.Name
					if n == "" {
						n = obj.Channel
					}
					enabled := true
					if len(obj.Enabled) > 0 {
						var b bool
						var n float64
						var str string
						switch {
						case json.Unmarshal(obj.Enabled, &b) == nil:
							enabled = b
						case json.Unmarshal(obj.Enabled, &n) == nil:
							enabled = n != 0
						case json.Unmarshal(obj.Enabled, &str) == nil:
							enabled = str != "0" && !strings.EqualFold(str, "false")
						}
					}
					add(n, obj.Label, enabled, obj.Group)
				}
			}
			return out // "[]" deliberately yields no channels
		}
	}
	for _, part := range strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == '，' || r == '\n' || r == ';' || r == '；'
	}) {
		add(part, "", true)
	}
	if len(out) == 0 {
		return []Channel{{Name: DefaultChannel, Label: DefaultChannel, Enabled: true}}
	}
	return out
}

func (s *Service) saveChannels(ctx context.Context, channels []Channel) error {
	if s.settings == nil {
		return errors.New("radar: settings not configured")
	}
	if channels == nil {
		channels = []Channel{}
	}
	b, err := json.Marshal(channels)
	if err != nil {
		return err
	}
	return s.settings.Set(ctx, KeyChannels, string(b))
}

// AddChannel appends a channel (idempotent). It does not fetch:
// the channel shows 未扫描 until the next scan proves whether it
// has a public preview.
func (s *Service) AddChannel(ctx context.Context, name, label string) error {
	return s.AddChannelGroup(ctx, name, label, "")
}

// strictChannelName strips only the known dressings (@, t.me URL),
// then the whole remainder must be a channel name —
// NormalizeChannel truncating at the first space would silently
// accept garbage.
func strictChannelName(name string) (string, error) {
	raw := strings.TrimSpace(name)
	for _, p := range []string{"https://t.me/s/", "http://t.me/s/",
		"https://t.me/", "http://t.me/", "t.me/s/", "t.me/", "@"} {
		raw = strings.TrimPrefix(raw, p)
	}
	if !ValidChannel(raw) {
		return "", fmt.Errorf("频道名不合法：%q（字母/数字/下划线，3-64 位）", name)
	}
	return raw, nil
}

// AddChannelGroup is AddChannel with a Sy-style bucket.
func (s *Service) AddChannelGroup(ctx context.Context, name, label, group string) error {
	name, err := strictChannelName(name)
	if err != nil {
		return err
	}
	channels := s.Channels(ctx)
	for _, c := range channels {
		if c.Name == name {
			return nil
		}
	}
	if label == "" {
		label = name
	}
	ch := Channel{Name: name, Label: label, Enabled: true, Group: group}
	ch.Group = ChannelGroup(ch)
	return s.saveChannels(ctx, append(channels, ch))
}

// RemoveChannel drops a channel from the config (its state row is
// kept, so re-adding resumes from the same last_id).
func (s *Service) RemoveChannel(ctx context.Context, name string) error {
	name = NormalizeChannel(name)
	var kept []Channel
	for _, c := range s.Channels(ctx) {
		if c.Name != name {
			kept = append(kept, c)
		}
	}
	return s.saveChannels(ctx, kept)
}

// ChannelImportResult reports one import round.
type ChannelImportResult struct {
	Added   int              `json:"added"`
	Updated int              `json:"updated"`
	Skipped []map[string]any `json:"skipped"`
	Mode    string           `json:"mode"`
}

// parseChannelImport decodes an import body: a bare JSON array or
// {"channels":[...], "mode":"merge"|"replace"}. Items are bare
// names or {name|channel,label,group,enabled} (enabled defaults
// true; bool/number/string spellings as in ParseChannels).
// Invalid items are collected as skipped, not fatal.
func parseChannelImport(raw []byte) (items []Channel, mode string, skipped []map[string]any, err error) {
	mode = "merge"
	raw = []byte(strings.TrimSpace(string(raw)))
	var list []json.RawMessage
	if len(raw) > 0 && raw[0] == '{' {
		var obj struct {
			Channels []json.RawMessage `json:"channels"`
			Mode     string            `json:"mode"`
		}
		if err := json.Unmarshal(raw, &obj); err != nil {
			return nil, mode, nil, fmt.Errorf("请求无效：需要频道数组或 {channels:[...]}")
		}
		list = obj.Channels
		if obj.Mode != "" {
			mode = strings.ToLower(strings.TrimSpace(obj.Mode))
		}
	} else if err := json.Unmarshal(raw, &list); err != nil {
		return nil, mode, nil, fmt.Errorf("请求无效：需要频道数组或 {channels:[...]}")
	}
	if mode != "merge" && mode != "replace" {
		return nil, mode, nil, fmt.Errorf("mode 必须是 merge 或 replace")
	}
	if len(list) > 500 {
		return nil, mode, nil, fmt.Errorf("一次最多导入 500 个频道")
	}
	seen := map[string]bool{}
	for _, item := range list {
		var name, label, group string
		enabled := true
		var bare string
		if json.Unmarshal(item, &bare) == nil {
			name = bare
		} else {
			var obj struct {
				Name    string          `json:"name"`
				Channel string          `json:"channel"`
				Label   string          `json:"label"`
				Group   string          `json:"group"`
				Enabled json.RawMessage `json:"enabled"`
			}
			if json.Unmarshal(item, &obj) != nil {
				skipped = append(skipped, map[string]any{
					"name": string(item), "error": "频道条目无效"})
				continue
			}
			name, label, group = obj.Name, obj.Label, obj.Group
			if name == "" {
				name = obj.Channel
			}
			if len(obj.Enabled) > 0 {
				var b bool
				var n float64
				var str string
				switch {
				case json.Unmarshal(obj.Enabled, &b) == nil:
					enabled = b
				case json.Unmarshal(obj.Enabled, &n) == nil:
					enabled = n != 0
				case json.Unmarshal(obj.Enabled, &str) == nil:
					enabled = str != "0" && !strings.EqualFold(str, "false")
				}
			}
		}
		clean, cerr := strictChannelName(name)
		if cerr != nil {
			skipped = append(skipped, map[string]any{
				"name": name, "error": cerr.Error()})
			continue
		}
		if seen[clean] {
			skipped = append(skipped, map[string]any{
				"name": clean, "error": "重复频道"})
			continue
		}
		seen[clean] = true
		if label == "" {
			label = clean
		}
		ch := Channel{Name: clean, Label: label, Enabled: enabled, Group: group}
		ch.Group = ChannelGroup(ch)
		items = append(items, ch)
	}
	return items, mode, skipped, nil
}

// ImportChannels merges (default: add new, refresh label/group/
// enabled of existing) or replaces the channel config. It does
// not fetch; new channels show 未扫描 until the next scan.
func (s *Service) ImportChannels(ctx context.Context, items []Channel, mode string) (ChannelImportResult, error) {
	res := ChannelImportResult{Mode: mode, Skipped: []map[string]any{}}
	if mode == "replace" {
		res.Added = len(items)
		return res, s.saveChannels(ctx, items)
	}
	channels := s.Channels(ctx)
	byName := map[string]int{}
	for i, c := range channels {
		byName[c.Name] = i
	}
	for _, ch := range items {
		if i, ok := byName[ch.Name]; ok {
			channels[i] = ch
			res.Updated++
		} else {
			byName[ch.Name] = len(channels)
			channels = append(channels, ch)
			res.Added++
		}
	}
	return res, s.saveChannels(ctx, channels)
}

// CleanupLegacyKeys unifies the legacy Tesee radar keys into the
// canonical ones and deletes the legacy rows, so the two spellings
// cannot drift apart (the imported radar_channel_names still named
// the dead default channel while radar_channels had moved on).
// Canonical values always win; a legacy value is only adopted when
// the canonical key is unset. Dead-channel marks for still-
// configured channels become radar_state unavailable entries;
// marks for channels no longer configured are stale and dropped.
// Idempotent: with no legacy keys present it is a no-op. Returns
// how many legacy keys were removed.
func (s *Service) CleanupLegacyKeys(ctx context.Context) (int, error) {
	if s.settings == nil {
		return 0, nil
	}
	removed := 0
	drop := func(key string) error {
		if err := s.settings.Delete(ctx, key); err != nil {
			return err
		}
		removed++
		return nil
	}
	if legacy, _ := s.settings.Get(ctx, KeyLegacyNames, ""); strings.TrimSpace(legacy) != "" {
		if cur, _ := s.settings.Get(ctx, KeyChannels, ""); strings.TrimSpace(cur) == "" {
			if err := s.saveChannels(ctx, ParseChannels(legacy)); err != nil {
				return removed, err
			}
		}
		if err := drop(KeyLegacyNames); err != nil {
			return removed, err
		}
	}
	if legacy, _ := s.settings.Get(ctx, KeyLegacyInterval, ""); strings.TrimSpace(legacy) != "" {
		if cur, _ := s.settings.Get(ctx, KeyInterval, ""); strings.TrimSpace(cur) == "" {
			if err := s.settings.Set(ctx, KeyInterval, strings.TrimSpace(legacy)); err != nil {
				return removed, err
			}
		}
		if err := drop(KeyLegacyInterval); err != nil {
			return removed, err
		}
	}
	if legacy, _ := s.settings.Get(ctx, KeyLegacyDead, ""); strings.TrimSpace(legacy) != "" {
		var dead map[string]string
		_ = json.Unmarshal([]byte(legacy), &dead)
		if len(dead) > 0 {
			configured := map[string]bool{}
			for _, c := range s.Channels(ctx) {
				configured[c.Name] = true
			}
			state := s.loadState(ctx)
			changed := false
			for name, date := range dead {
				name = NormalizeChannel(name)
				if !configured[name] {
					continue // stale: channel no longer configured
				}
				if _, ok := state[name]; ok {
					continue // canonical state already knows better
				}
				checked := s.now()
				if t, err := time.ParseInLocation("2006-01-02", date, s.location()); err == nil {
					checked = t
				}
				state[name] = channelState{Status: StatusUnavailable,
					Reason:    "频道无公开预览（旧 radar_dead_channels 记录）",
					CheckedAt: &checked}
				changed = true
			}
			if changed {
				s.saveState(ctx, state)
			}
		}
		if err := drop(KeyLegacyDead); err != nil {
			return removed, err
		}
	}
	if removed > 0 {
		s.log.Info("radar: legacy keys unified into canonical keys",
			"removed", removed)
	}
	return removed, nil
}

// --- state --------------------------------------------------------------------

func (s *Service) loadState(ctx context.Context) map[string]channelState {
	out := map[string]channelState{}
	if s.settings == nil {
		return out
	}
	raw, _ := s.settings.Get(ctx, KeyState, "")
	if strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &out)
	}
	return out
}

func (s *Service) loadPendingNotify(ctx context.Context) []string {
	if s.settings == nil {
		return nil
	}
	raw, _ := s.settings.Get(ctx, KeyPendingNotify, "")
	var out []string
	if strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &out)
	}
	return out
}

func (s *Service) savePendingNotify(ctx context.Context, pending []string) {
	if s.settings == nil {
		return
	}
	if len(pending) > 20 {
		pending = pending[len(pending)-20:]
	}
	b, err := json.Marshal(pending)
	if err != nil {
		return
	}
	if err := s.settings.Set(ctx, KeyPendingNotify, string(b)); err != nil {
		s.log.Warn("radar pending notify save failed", "err", err)
	}
}

// flushPendingNotify retries queued notifications; returns the
// still-undelivered remainder.
func (s *Service) flushPendingNotify(ctx context.Context) []string {
	pending := s.loadPendingNotify(ctx)
	if len(pending) == 0 || s.notify == nil {
		return pending
	}
	var remain []string
	for i, text := range pending {
		if err := s.notify(ctx, text); err != nil {
			s.log.Warn("radar matched notify retry failed", "err", err)
			remain = append(remain, pending[i:]...)
			break
		}
	}
	s.savePendingNotify(ctx, remain)
	return remain
}

func (s *Service) saveState(ctx context.Context, state map[string]channelState) {
	if s.settings == nil {
		return
	}
	b, err := json.Marshal(state)
	if err != nil {
		return
	}
	if err := s.settings.Set(ctx, KeyState, string(b)); err != nil {
		s.log.Warn("radar state save failed", "err", err)
	}
}

// Status lists configured channels with their last known state.
func (s *Service) Status(ctx context.Context) []ChannelStatus {
	state := s.loadState(ctx)
	out := []ChannelStatus{}
	for _, c := range s.Channels(ctx) {
		st, ok := state[c.Name]
		cs := ChannelStatus{Name: c.Name, Label: c.Label, Enabled: c.Enabled, Group: ChannelGroup(c),
			Status: StatusNever}
		if ok && st.Status != "" {
			cs.Status = st.Status
			cs.Reason = st.Reason
			cs.LastID = st.LastID
			cs.CheckedAt = st.CheckedAt
			cs.LastPosts = st.LastPosts
		}
		out = append(out, cs)
	}
	return out
}

// logOnce logs a channel failure at most once per local day per
// status, so a dead channel cannot spam the log every poll.
func (s *Service) logOnce(channel, status, reason string) {
	key := channel + "|" + status + "|" +
		s.now().In(s.location()).Format("2006-01-02")
	s.logMu.Lock()
	if s.logged[key] {
		s.logMu.Unlock()
		return
	}
	s.logged[key] = true
	s.logMu.Unlock()
	s.log.Warn("radar channel unavailable/failed",
		"channel", channel, "status", status, "reason", reason)
}

// --- run ----------------------------------------------------------------------

// RunOnce polls every enabled channel once. force=true (manual
// 立即扫描） retries even a channel already confirmed unavailable
// today; scheduled runs skip it until tomorrow. Matched posts
// enter the subscription candidate flow and wake the subscription
// (clearing its search backoff) so the next subs round can offer
// the candidate; execution itself stays in the subs engine's
// gated OnCandidate hand-off.
func (s *Service) RunOnce(ctx context.Context, force bool) (Summary, error) {
	if !s.runMu.TryLock() {
		return Summary{}, ErrAlreadyRunning
	}
	defer s.runMu.Unlock()

	var sum Summary
	// Retry last round's failed notifications first.
	pendingNotify := s.flushPendingNotify(ctx)
	var enabled []Channel
	for _, c := range s.Channels(ctx) {
		if c.Enabled {
			enabled = append(enabled, c)
		}
	}
	if len(enabled) == 0 {
		sum.Note = "未配置雷达频道，雷达未运行"
		return sum, nil
	}
	var following []subs.Subscription
	if s.subs != nil {
		var err error
		following, err = s.subs.List(ctx, subs.StatusFollowing)
		if err != nil {
			return sum, fmt.Errorf("list subscriptions: %w", err)
		}
	}
	aliases := s.loadAliases(ctx, following)
	state := s.loadState(ctx)
	today := s.now().In(s.location()).Format("2006-01-02")
	var matchedPosts []matchedPost

	for _, ch := range enabled {
		st := state[ch.Name]
		res := ChannelResult{Channel: ch.Name}
		if !force && st.Status == StatusUnavailable && st.CheckedAt != nil &&
			st.CheckedAt.In(s.location()).Format("2006-01-02") == today {
			res.Status = StatusUnavailable
			res.Reason = st.Reason
			res.Skipped = true
			sum.Results = append(sum.Results, res)
			continue
		}
		sum.Channels++
		posts, maxID, connected, err := s.client.FetchNew(ctx, ch.Name, st.LastID)
		now := s.now()
		st.CheckedAt = &now
		if err != nil {
			if IsUnavailable(err) {
				st.Status = StatusUnavailable
			} else {
				st.Status = StatusError
			}
			st.Reason = err.Error()
			state[ch.Name] = st // last_id deliberately not advanced
			s.saveState(ctx, state)
			s.logOnce(ch.Name, st.Status, st.Reason)
			res.Status, res.Reason = st.Status, st.Reason
			sum.Errors = append(sum.Errors, ch.Name+": "+st.Reason)
			sum.Results = append(sum.Results, res)
			continue
		}
		res.Status = StatusOK
		res.Posts = len(posts)
		sum.Posts += len(posts)
		// Per-post progress (P2-4): successes are recorded in
		// DoneIDs as they land, so one failed post no longer
		// makes the whole batch re-process and re-notify on
		// the next poll; only the failed post is retried.
		done := map[int64]bool{}
		for _, id := range st.DoneIDs {
			if id > st.LastID {
				done[id] = true
			}
		}
		failed := false
		for _, post := range posts {
			if done[post.PostID] {
				continue // processed in an earlier poll
			}
			matchedTitles, cands, err := s.processPost(ctx, post, following, aliases)
			matched := len(matchedTitles)
			if err != nil {
				failed = true
				sum.Errors = append(sum.Errors,
					fmt.Sprintf("%s/%d: %v", ch.Name, post.PostID, err))
				s.log.Warn("radar post processing failed",
					"channel", ch.Name, "post", post.PostID, "err", err)
				continue
			}
			done[post.PostID] = true
			// A matched post counts even when its only link is
			// an unexecutable 影巢 page (notify + wake, no
			// candidate); link-less posts (ads, pinned notes)
			// are not "unmatched resources".
			if matched == 0 {
				if len(post.Links) > 0 {
					res.Unmatched++
					sum.Unmatched++
				}
			} else {
				res.Matched++
				sum.Matched++
				res.Candidates += cands
				sum.Candidates += cands
				matchedPosts = append(matchedPosts, matchedPost{post: post, titles: matchedTitles})
			}
		}
		st.Status = StatusOK
		st.Reason = ""
		st.LastPosts = len(posts)
		if connected {
			// Advance only through the contiguous successful
			// prefix; a failed post blocks the watermark at
			// its predecessor (later successes stay in
			// DoneIDs). No failure: advance to maxID.
			for _, post := range posts {
				if !done[post.PostID] {
					break
				}
				if post.PostID > st.LastID {
					st.LastID = post.PostID
				}
			}
			if !failed && maxID > st.LastID {
				st.LastID = maxID
			}
		} else {
			// Unseen stretch between LastID and the oldest
			// fetched post: do not advance (P2-4), keep
			// DoneIDs so processed posts are not repeated,
			// and surface the gap instead of hiding it.
			oldest := int64(0)
			if len(posts) > 0 {
				oldest = posts[0].PostID
			}
			st.Reason = fmt.Sprintf(
				"新帖过多，翻页未接上水位（last_id=%d，最旧抓到 %d），已处理帖不重复通知，水位不推进待下轮继续",
				st.LastID, oldest)
			res.Reason = st.Reason
			s.log.Warn("radar fetch gap: watermark not advanced",
				"channel", ch.Name, "last_id", st.LastID,
				"oldest_fetched", oldest, "max_id", maxID)
		}
		st.DoneIDs = pruneDoneIDs(done, st.LastID)
		state[ch.Name] = st
		s.saveState(ctx, state)
		sum.Results = append(sum.Results, res)
	}

	if len(matchedPosts) > 0 && s.notify != nil {
		text := matchedText(matchedPosts)
		if err := s.notify(ctx, text); err != nil {
			s.log.Warn("radar matched notify failed, queued for retry", "err", err)
			s.savePendingNotify(ctx, append(pendingNotify, text))
			sum.Errors = append(sum.Errors, "雷达通知发送失败，已排队下轮重试")
		}
	}
	if sum.Channels > 0 {
		okChannels := 0
		for _, r := range sum.Results {
			if !r.Skipped && r.Status == StatusOK {
				okChannels++
			}
		}
		if okChannels == 0 {
			sum.Error = fmt.Sprintf("全部 %d 个频道扫描失败", sum.Channels)
			return sum, fmt.Errorf("%w（%d 个频道）: %s",
				ErrAllFailed, sum.Channels, strings.Join(sum.Errors, "；"))
		}
	}
	return sum, nil
}

// pruneDoneIDs flattens the done set above lastID, capped to
// the newest 2000 ids (a longer unconnected gap would already
// be operator-visible via the channel Reason).
func pruneDoneIDs(done map[int64]bool, lastID int64) []int64 {
	var out []int64
	for id := range done {
		if id > lastID {
			out = append(out, id)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	if len(out) > 2000 {
		out = out[len(out)-2000:]
	}
	return out
}

type matchedPost struct {
	post   Post
	titles []string
}

// processPost matches one post against following subscriptions
// and upserts its executable links as radar candidates. Returns
// the matched subscription titles and how many candidate rows
// were written.
//
// Matching runs regardless of link kind (B6): both followed
// channels' 直达链接 is a 影巢 page, and the old links-required
// gate meant matching never ran at all. A match whose links are
// all unexecutable （影巢-only, or none) still notifies and wakes
// the subscription so HDHaven/聚影 search fills the gap, but
// writes no candidate — 影巢 unlock stays removed. A
// subscription with no missing episodes (missing known-empty)
// does not match: nothing to fill, no notification spam.
func (s *Service) processPost(ctx context.Context, post Post,
	following []subs.Subscription,
	aliases map[int64][]string) ([]string, int, error) {
	if s.subs == nil {
		return nil, 0, nil
	}
	var matched []string
	written := 0
	for _, sub := range following {
		match := MatchSubscription(sub, post, aliases[sub.ID])
		if !match.Matched {
			continue
		}
		missing, err := s.subs.Missing(ctx, sub)
		if err != nil {
			return matched, written, err
		}
		if missing != nil && len(missing) == 0 {
			continue // already complete in the followed range
		}
		matched = append(matched, sub.Title)
		inputs := PostCandidates(post, sub, match, aliases[sub.ID])
		if len(inputs) == 0 {
			// Matched but nothing executable: wake so the
			// gated HDHaven/聚影 search runs promptly.
			_ = s.subs.WakeSub(ctx, sub.ID)
			continue
		}
		cands, err := s.subs.UpsertCandidates(ctx, sub, missing, inputs)
		if err != nil {
			return matched, written, err
		}
		written += len(cands)
		for _, c := range cands {
			if !c.Vetoed && c.Status == subs.CandidatePending {
				// A usable radar candidate exists: clear the
				// search backoff so the next subs round offers
				// it promptly instead of after the wait delay.
				_ = s.subs.WakeSub(ctx, sub.ID)
				break
			}
		}
	}
	if len(matched) > 0 && s.onMatch != nil {
		s.onMatch()
	}
	return matched, written, nil
}

// TitlesMatch is the text-evidence title check (traditional
// folding included; see match.go). Kept as the exported
// single-name form of MatchSubscription's title path.
func TitlesMatch(subTitle string, post Post) bool {
	return titleMatches(subTitle, post)
}

// --- TMDB alternative-title aliases -------------------------------------------

type aliasCacheEntry struct {
	Titles    []string `json:"titles,omitempty"`
	FetchedAt int64    `json:"fetched_at,omitempty"` // unix, last success
	TryAt     int64    `json:"try_at,omitempty"`     // unix, last attempt
}

const (
	aliasFreshFor  = 30 * 24 * time.Hour // successful fetch
	aliasRetryWait = 24 * time.Hour      // failed/empty fetch
)

// loadAliases returns alternative titles per subscription id,
// from the settings cache, fetching (and caching) stale or
// missing entries when an AliasFetcher is wired. Fetch failures
// keep any stale titles and back off a day; alias matching is
// an enhancement, never a poll blocker.
func (s *Service) loadAliases(ctx context.Context,
	following []subs.Subscription) map[int64][]string {
	out := map[int64][]string{}
	if len(following) == 0 {
		return out
	}
	cache := map[string]aliasCacheEntry{}
	if s.settings != nil {
		if raw, _ := s.settings.Get(ctx, KeyAliasCache, ""); strings.TrimSpace(raw) != "" {
			_ = json.Unmarshal([]byte(raw), &cache)
		}
	}
	now := s.now()
	dirty := false
	for _, sub := range following {
		if sub.TmdbID <= 0 {
			continue
		}
		key := strconv.FormatInt(sub.TmdbID, 10)
		entry := cache[key]
		fresh := len(entry.Titles) > 0 &&
			now.Sub(time.Unix(entry.FetchedAt, 0)) < aliasFreshFor
		recentTry := entry.TryAt > 0 &&
			now.Sub(time.Unix(entry.TryAt, 0)) < aliasRetryWait
		if !fresh && !recentTry && s.aliasFetcher != nil {
			mediaType := sub.MediaType
			if mediaType != "movie" {
				mediaType = "tv"
			}
			titles, err := s.aliasFetcher(ctx, mediaType, sub.TmdbID)
			entry.TryAt = now.Unix()
			dirty = true
			if err != nil {
				s.log.Warn("radar alias fetch failed",
					"sub", sub.ID, "tmdb_id", sub.TmdbID, "err", err)
			} else {
				entry.Titles = titles
				entry.FetchedAt = now.Unix()
			}
			cache[key] = entry
		}
		if len(entry.Titles) > 0 {
			out[sub.ID] = entry.Titles
		}
	}
	if dirty && s.settings != nil {
		if b, err := json.Marshal(cache); err == nil {
			if err := s.settings.Set(ctx, KeyAliasCache, string(b)); err != nil {
				s.log.Warn("radar alias cache save failed", "err", err)
			}
		}
	}
	return out
}

// candidateDetail mirrors subs' persisted detail shape so the
// gated hand-off can reconstruct the link (pan_type carries the
// tgbot link kind: 115/guangya share, or hdhaven/jying
// resource page).
type candidateDetail struct {
	Slug         string `json:"slug,omitempty"`
	PanType      string `json:"pan_type,omitempty"`
	Link         string `json:"link,omitempty"`
	AccessCode   string `json:"access_code,omitempty"`
	NeedsUnlock  bool   `json:"needs_unlock"`
	EpisodeRange string `json:"episode_range,omitempty"`
	Channel      string `json:"channel,omitempty"`
	PostID       int64  `json:"post_id,omitempty"`
	PostURL      string `json:"post_url,omitempty"`
}

// executableLinkKind reports whether the gated hand-off can
// execute this link kind. 影巢 (re0) is deliberately absent:
// matched 影巢 posts notify/wake only, never become candidates.
func executableLinkKind(kind string) bool {
	switch kind {
	case "115", "guangya", "hdhaven", "jying":
		return true
	}
	return false
}

// PostCandidates converts a post's executable links to
// subscription candidate inputs (source "radar", 0 points,
// direct link). The post year rides along so the year veto can
// reject same-name wrong-year packs; identity/alias evidence
// rides along for scoring (vetoes still apply).
func PostCandidates(post Post, sub subs.Subscription,
	match MatchResult, aliases []string) []subs.CandidateInput {
	title := post.TitleCandidate
	if title == "" {
		title = firstLine(post.Text, 80)
	}
	season, from, to := parseSeasonEpisodes(post.Text)
	epText := ""
	if from > 0 {
		if to > from {
			epText = fmt.Sprintf("第%d-%d集", from, to)
		} else {
			epText = fmt.Sprintf("第%d集", from)
		}
	}
	var out []subs.CandidateInput
	for i, link := range post.Links {
		if !executableLinkKind(link.Kind) {
			continue
		}
		key := fmt.Sprintf("radar:%s:%d:%d", post.Channel, post.PostID, i)
		detail, _ := json.Marshal(candidateDetail{
			Slug: key, PanType: link.Kind, Link: link.URL,
			AccessCode: link.Code, NeedsUnlock: false,
			EpisodeRange: epText, Channel: post.Channel,
			PostID: post.PostID, PostURL: post.URL(),
		})
		out = append(out, subs.CandidateInput{
			Source: "radar", ResourceKey: key, Title: title,
			Year: post.Year, Season: season,
			EpisodeFrom: from, EpisodeTo: to,
			Points: 0, Detail: detail,
			IdentityConfirmed: match.IdentityConfirmed,
			Aliases:           aliases,
		})
	}
	return out
}

func firstLine(text string, maxRunes int) string {
	line := strings.TrimSpace(strings.SplitN(text, "\n", 2)[0])
	if r := []rune(line); len(r) > maxRunes {
		line = string(r[:maxRunes])
	}
	return line
}

// Season/episode patterns: core/episodemark (radar口径
// variants preserved there), plus radar-local forms seen in
// channel posts (B6): EP/E-only markers, 更新至N集， 第N话/期，
// Chinese-numeral episodes, N集全， multi-season packs.
var (
	seasonCNRe   = episodemark.SeasonCN
	seasonSRe    = episodemark.RadarSeason
	epCNRangeRe  = episodemark.CNRangePlain
	epAllRe      = episodemark.All
	epCNSingleRe = episodemark.CNSingle

	// S01-S02 multi-season pack: no single season claim.
	multiSeasonRe = regexp.MustCompile(`(?i)(?:^|[^A-Za-z])S[0-9]{1,2}\s*[-~至]\s*S[0-9]{1,2}\b`)
	// EP01-EP12 / E01-E12 / EP01-12 (not glued to a latin word,
	// so WEB-DL / HEVC never read as episode markers).
	epRangeRe = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])EP?\s*([0-9]{1,3})\s*[-~至]\s*(?:EP?\s*)?([0-9]{1,3})(?:[^0-9]|$)`)
	// EP05 / E05 single.
	epSingleRe = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])EP\s*([0-9]{1,3})(?:[^0-9]|$)|(?:^|[^A-Za-z0-9])E([0-9]{1,3})(?:[^0-9A-Za-z]|$)`)
	// 更新至12集 / 更新至第12集 / 连载至12集 / 更新到12集: a pack
	// updated through episode N (claims 1..N).
	epUpdatedToRe = regexp.MustCompile(`(?:更新至|更新到|连载至|连载到)\s*(?:第\s*)?([0-9]{1,3})\s*集`)
	// 第5话 / 第5期 / 第1-12话.
	epCNAltRangeRe  = regexp.MustCompile(`第\s*([0-9]{1,3})\s*[-~至]\s*([0-9]{1,3})\s*[话期]`)
	epCNAltSingleRe = regexp.MustCompile(`第\s*([0-9]{1,3})\s*[话期]`)
	// 第五集 / 第十二话 (Chinese numerals).
	epCNCnSingleRe = regexp.MustCompile(`第\s*([一二三四五六七八九十百]+)\s*[集话期]`)
	// 12集全.
	epAllSuffixRe = regexp.MustCompile(`([0-9]{1,3})\s*集全`)
	// Bare 1-12集 (no 第）.
	epBareRangeRe = regexp.MustCompile(`(?:^|[^0-9])([0-9]{1,3})\s*[-~至]\s*([0-9]{1,3})\s*集`)
)

// parseSeasonEpisodes extracts (season, epFrom, epTo) claims from
// post text; zeros mean unknown (scoring treats them as such:
// unknown range never vetoes, known range outside the followed
// range does). A whole-season pack with no episode claim
// (S01 / S01全） leaves the range unknown rather than claiming
// E1 only, which would veto it for from-N subscriptions.
func parseSeasonEpisodes(text string) (season, from, to int) {
	if m := seasonSRe.FindStringSubmatch(text); m != nil {
		season = atoi(m[1])
		if m[2] != "" {
			from = atoi(m[2])
			to = from
			if m[3] != "" {
				to = atoi(m[3])
			}
		}
	}
	if multiSeasonRe.MatchString(text) && from == 0 {
		season = 0 // S01-S02 pack: season field stays unset
	}
	if season == 0 && !multiSeasonRe.MatchString(text) {
		if m := seasonCNRe.FindStringSubmatch(text); m != nil {
			season = parseCNNumber(m[1])
		}
	}
	if from == 0 {
		switch {
		case epCNRangeRe.MatchString(text):
			m := epCNRangeRe.FindStringSubmatch(text)
			from, to = atoi(m[1]), atoi(m[2])
		case epCNAltRangeRe.MatchString(text):
			m := epCNAltRangeRe.FindStringSubmatch(text)
			from, to = atoi(m[1]), atoi(m[2])
		case epRangeRe.MatchString(text):
			m := epRangeRe.FindStringSubmatch(text)
			from, to = atoi(m[1]), atoi(m[2])
		case epUpdatedToRe.MatchString(text):
			from, to = 1, atoi(epUpdatedToRe.FindStringSubmatch(text)[1])
		case epAllRe.MatchString(text):
			from, to = 1, atoi(epAllRe.FindStringSubmatch(text)[1])
		case epAllSuffixRe.MatchString(text):
			from, to = 1, atoi(epAllSuffixRe.FindStringSubmatch(text)[1])
		case epBareRangeRe.MatchString(text):
			m := epBareRangeRe.FindStringSubmatch(text)
			from, to = atoi(m[1]), atoi(m[2])
		case epCNSingleRe.MatchString(text):
			from = atoi(epCNSingleRe.FindStringSubmatch(text)[1])
			to = from
		case epCNAltSingleRe.MatchString(text):
			from = atoi(epCNAltSingleRe.FindStringSubmatch(text)[1])
			to = from
		case epCNCnSingleRe.MatchString(text):
			from = parseCNNumber(epCNCnSingleRe.FindStringSubmatch(text)[1])
			to = from
		default:
			if m := epSingleRe.FindStringSubmatch(text); m != nil {
				n := m[1]
				if n == "" {
					n = m[2]
				}
				from, to = atoi(n), atoi(n)
			}
		}
	}
	if to < from {
		to = from
	}
	return season, from, to
}

func atoi(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}

func parseCNNumber(s string) int {
	if n, err := strconv.Atoi(s); err == nil {
		return n
	}
	digits := map[rune]int{'一': 1, '二': 2, '两': 2, '三': 3, '四': 4,
		'五': 5, '六': 6, '七': 7, '八': 8, '九': 9}
	total, current := 0, 0
	for _, r := range s {
		switch {
		case r == '百':
			if current == 0 {
				current = 1
			}
			total += current * 100
			current = 0
		case r == '十':
			if current == 0 {
				current = 1
			}
			total += current * 10
			current = 0
		default:
			if d, ok := digits[r]; ok {
				current = d
			}
		}
	}
	return total + current
}

// matchedText aggregates subscription-matching posts into ONE
// message per round. Unmatched posts are never notified.
func matchedText(posts []matchedPost) string {
	var b strings.Builder
	fmt.Fprintf(&b, "📡 雷达匹配订阅 %d 条", len(posts))
	for i, mp := range posts {
		if i >= 10 {
			fmt.Fprintf(&b, "\n…其余 %d 条略", len(posts)-10)
			break
		}
		title := mp.post.TitleCandidate
		if title == "" {
			title = firstLine(mp.post.Text, 60)
		}
		fmt.Fprintf(&b, "\n· 《%s》[%s] %s", strings.Join(mp.titles, "、"), mp.post.Channel, title)
	}
	return b.String()
}

// --- admin API ------------------------------------------------------------------

// SearchHit is one aggregate-search result from a channel's
// newest preview page （影视聚合搜索）.
type SearchHit struct {
	Channel string `json:"channel"`
	Label   string `json:"label"`
	Group   string `json:"group"`
	PostID  int64  `json:"post_id"`
	Title   string `json:"title"`
	Date    string `json:"date,omitempty"`
	Links   int    `json:"links"`
	URL     string `json:"url"`
}

// SearchPosts fetches each enabled channel's newest page and
// keeps posts whose title/text contains q (empty q = all).
// Read-only: no watermark, candidate or notify side effects.
func (s *Service) SearchPosts(ctx context.Context, q, only string) ([]SearchHit, []string) {
	q = strings.ToLower(strings.TrimSpace(q))
	hits := []SearchHit{}
	var errs []string
	for _, c := range s.Channels(ctx) {
		if !c.Enabled || (only != "" && c.Name != only) {
			continue
		}
		posts, err := s.client.FetchPage(ctx, c.Name, 0)
		if err != nil {
			errs = append(errs, "@"+c.Name+"："+err.Error())
			continue
		}
		for i := len(posts) - 1; i >= 0; i-- {
			post := posts[i]
			if q != "" && !strings.Contains(strings.ToLower(post.TitleCandidate+" "+post.Text), q) {
				continue
			}
			title := post.TitleCandidate
			if title == "" {
				title = strings.TrimSpace(strings.SplitN(post.Text, "\n", 2)[0])
			}
			hits = append(hits, SearchHit{Channel: c.Name, Label: c.Label,
				Group: ChannelGroup(c), PostID: post.PostID, Title: title,
				Date: post.Date, Links: len(post.Links), URL: post.URL()})
		}
	}
	return hits, errs
}

// RegisterAdmin mounts the radar admin API behind requireAdmin.
func (s *Service) RegisterAdmin(mux *http.ServeMux,
	requireAdmin func(http.Handler) http.Handler) {
	reg := func(pattern string, fn http.HandlerFunc) {
		mux.Handle(pattern, requireAdmin(fn))
	}
	reg("GET /api/radar", func(w http.ResponseWriter, r *http.Request) {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{
			"channels": s.Status(r.Context()),
		})
	})
	// Manual scan: force-retries channels confirmed unavailable
	// today. The summary reports per-channel status/reason as-is;
	// an unavailable channel is a 200 with status=unavailable,
	// never a fake success.
	reg("GET /api/radar/search", func(w http.ResponseWriter, r *http.Request) {
		hits, errs := s.SearchPosts(r.Context(), r.URL.Query().Get("q"), r.URL.Query().Get("channel"))
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"hits": hits, "errors": errs})
	})
	reg("POST /api/radar/run", func(w http.ResponseWriter, r *http.Request) {
		sum, err := s.RunOnce(r.Context(), true)
		if errors.Is(err, ErrAllFailed) {
			httpx.WriteJSON(w, http.StatusBadGateway, sum)
			return
		}
		if errors.Is(err, ErrAlreadyRunning) {
			httpx.WriteJSON(w, http.StatusConflict,
				map[string]string{"error": "雷达扫描正在进行"})
			return
		}
		if err != nil {
			httpx.WriteJSON(w, http.StatusInternalServerError,
				map[string]string{"error": err.Error()})
			return
		}
		httpx.WriteJSON(w, http.StatusOK, sum)
	})
	reg("POST /api/radar/channels", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Name  string `json:"name"`
			Label string `json:"label"`
			Group string `json:"group"`
		}
		if !httpx.DecodeJSON(w, r, &body) {
			return
		}
		if err := s.AddChannelGroup(r.Context(), body.Name, body.Label, body.Group); err != nil {
			httpx.WriteJSON(w, http.StatusBadRequest,
				map[string]string{"error": err.Error()})
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{
			"channels": s.Status(r.Context()),
		})
	})
	// Bulk import: JSON array or {"channels":[...],"mode":
	// "merge"|"replace"} (default merge). Invalid items are
	// reported in skipped; valid ones still import.
	reg("POST /api/radar/channels/import", func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		if err != nil {
			httpx.WriteJSON(w, http.StatusBadRequest,
				map[string]string{"error": "请求无效"})
			return
		}
		items, mode, skipped, err := parseChannelImport(raw)
		if err != nil {
			httpx.WriteJSON(w, http.StatusBadRequest,
				map[string]string{"error": err.Error()})
			return
		}
		if len(items) == 0 {
			httpx.WriteJSON(w, http.StatusBadRequest, map[string]any{
				"error": "没有可导入的频道", "skipped": skipped})
			return
		}
		res, err := s.ImportChannels(r.Context(), items, mode)
		if err != nil {
			httpx.WriteJSON(w, http.StatusInternalServerError,
				map[string]string{"error": err.Error()})
			return
		}
		res.Skipped = skipped
		if res.Skipped == nil {
			res.Skipped = []map[string]any{}
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{
			"added": res.Added, "updated": res.Updated,
			"skipped": res.Skipped, "mode": res.Mode,
			"channels": s.Status(r.Context()),
		})
	})
	reg("DELETE /api/radar/channels/{name}", func(w http.ResponseWriter, r *http.Request) {
		if err := s.RemoveChannel(r.Context(), r.PathValue("name")); err != nil {
			httpx.WriteJSON(w, http.StatusInternalServerError,
				map[string]string{"error": err.Error()})
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{
			"channels": s.Status(r.Context()),
		})
	})
}
