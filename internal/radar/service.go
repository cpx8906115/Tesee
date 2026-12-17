package radar

import (
	"context"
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
}

// channelState is the persisted per-channel state (radar_state).
type channelState struct {
	LastID    int64      `json:"last_id"`
	Status    string     `json:"status"`
	Reason    string     `json:"reason,omitempty"`
	CheckedAt *time.Time `json:"checked_at,omitempty"`
	LastPosts int        `json:"last_posts"`
}

// ChannelStatus is one channel + its state, for the admin API/UI.
type ChannelStatus struct {
	Name      string     `json:"name"`
	Label     string     `json:"label,omitempty"`
	Enabled   bool       `json:"enabled"`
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
}

// Service is the radar engine. Safe for concurrent use; RunOnce
// is mutually exclusive with itself.
type Service struct {
	settings *store.Settings
	subs     *subs.Engine
	client   *Client
	notify   func(ctx context.Context, text string) error
	log      *slog.Logger
	nowFn    func() time.Time

	runMu  sync.Mutex
	logMu  sync.Mutex
	logged map[string]bool // channel|status|date already logged
}

func New(opts Options) *Service {
	s := &Service{
		settings: opts.Settings, subs: opts.Subs, client: opts.Client,
		notify: opts.Notify, log: opts.Logger, nowFn: opts.Now,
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
	add := func(name, label string, enabled bool) {
		name = NormalizeChannel(name)
		if name == "" || seen[name] {
			return
		}
		seen[name] = true
		if label == "" {
			label = name
		}
		out = append(out, Channel{Name: name, Label: label, Enabled: enabled})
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
					add(n, obj.Label, enabled)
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
	// Strict: strip only the known dressings (@, t.me URL), then
	// the whole remainder must be a channel name — NormalizeChannel
	// truncating at the first space would silently accept garbage.
	raw := strings.TrimSpace(name)
	for _, p := range []string{"https://t.me/s/", "http://t.me/s/",
		"https://t.me/", "http://t.me/", "t.me/s/", "t.me/", "@"} {
		raw = strings.TrimPrefix(raw, p)
	}
	if !ValidChannel(raw) {
		return fmt.Errorf("频道名不合法：%q（字母/数字/下划线，3-64 位）", name)
	}
	name = raw
	channels := s.Channels(ctx)
	for _, c := range channels {
		if c.Name == name {
			return nil
		}
	}
	if label == "" {
		label = name
	}
	return s.saveChannels(ctx, append(channels,
		Channel{Name: name, Label: label, Enabled: true}))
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
		cs := ChannelStatus{Name: c.Name, Label: c.Label, Enabled: c.Enabled,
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
		posts, maxID, err := s.client.FetchNew(ctx, ch.Name, st.LastID)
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
		batchOK := true
		for _, post := range posts {
			matchedTitles, cands, err := s.processPost(ctx, post, following)
			matched := len(matchedTitles)
			if err != nil {
				batchOK = false
				sum.Errors = append(sum.Errors,
					fmt.Sprintf("%s/%d: %v", ch.Name, post.PostID, err))
				s.log.Warn("radar post processing failed",
					"channel", ch.Name, "post", post.PostID, "err", err)
				continue
			}
			if len(post.Links) == 0 {
				continue
			}
			if matched == 0 {
				res.Unmatched++
				sum.Unmatched++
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
		if batchOK && maxID > st.LastID {
			st.LastID = maxID
		}
		state[ch.Name] = st
		s.saveState(ctx, state)
		sum.Results = append(sum.Results, res)
	}

	if len(matchedPosts) > 0 && s.notify != nil {
		if err := s.notify(ctx, matchedText(matchedPosts)); err != nil {
			s.log.Warn("radar matched notify failed", "err", err)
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

type matchedPost struct {
	post   Post
	titles []string
}

// processPost matches one post against following subscriptions
// and upserts its links as radar candidates. Returns the matched
// subscription titles and how many candidate rows were written.
func (s *Service) processPost(ctx context.Context, post Post,
	following []subs.Subscription) ([]string, int, error) {
	if len(post.Links) == 0 || s.subs == nil {
		return nil, 0, nil
	}
	var matched []string
	written := 0
	for _, sub := range following {
		if !TitlesMatch(sub.Title, post) {
			continue
		}
		matched = append(matched, sub.Title)
		missing, err := s.subs.Missing(ctx, sub)
		if err != nil {
			return matched, written, err
		}
		cands, err := s.subs.UpsertCandidates(ctx, sub, missing,
			PostCandidates(post))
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
	return matched, written, nil
}

// TitlesMatch is Tesee's titles_match: normalized subscription
// title contained in the post title candidate (either way) or in
// the full post text.
func TitlesMatch(subTitle string, post Post) bool {
	subNorm := subs.NormalizeTitle(subTitle)
	if len([]rune(subNorm)) < 2 {
		return false
	}
	titleNorm := subs.NormalizeTitle(post.TitleCandidate)
	if strings.Contains(titleNorm, subNorm) ||
		(titleNorm != "" && strings.Contains(subNorm, titleNorm)) {
		return true
	}
	return strings.Contains(subs.NormalizeTitle(post.Text), subNorm)
}

// candidateDetail mirrors subs' persisted detail shape so the
// gated hand-off can reconstruct the link (pan_type carries the
// tgbot link kind: 115/guangya/123 share, or hdhaven/re0/jying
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

// PostCandidates converts a post's links to subscription
// candidate inputs (source "radar", 0 points, direct link).
func PostCandidates(post Post) []subs.CandidateInput {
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
	out := make([]subs.CandidateInput, 0, len(post.Links))
	for i, link := range post.Links {
		key := fmt.Sprintf("radar:%s:%d:%d", post.Channel, post.PostID, i)
		detail, _ := json.Marshal(candidateDetail{
			Slug: key, PanType: link.Kind, Link: link.URL,
			AccessCode: link.Code, NeedsUnlock: false,
			EpisodeRange: epText, Channel: post.Channel,
			PostID: post.PostID, PostURL: post.URL(),
		})
		out = append(out, subs.CandidateInput{
			Source: "radar", ResourceKey: key, Title: title,
			Season: season, EpisodeFrom: from, EpisodeTo: to,
			Points: 0, Detail: detail,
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
// variants preserved there).
var (
	seasonCNRe   = episodemark.SeasonCN
	seasonSRe    = episodemark.RadarSeason
	epCNRangeRe  = episodemark.CNRangePlain
	epAllRe      = episodemark.All
	epCNSingleRe = episodemark.CNSingle
)

// parseSeasonEpisodes extracts (season, epFrom, epTo) claims from
// post text; zeros mean unknown (scoring treats them as such).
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
	if season == 0 {
		if m := seasonCNRe.FindStringSubmatch(text); m != nil {
			season = parseCNNumber(m[1])
		}
	}
	if from == 0 {
		switch {
		case epCNRangeRe.MatchString(text):
			m := epCNRangeRe.FindStringSubmatch(text)
			from, to = atoi(m[1]), atoi(m[2])
		case epAllRe.MatchString(text):
			from, to = 1, atoi(epAllRe.FindStringSubmatch(text)[1])
		case epCNSingleRe.MatchString(text):
			from = atoi(epCNSingleRe.FindStringSubmatch(text)[1])
			to = from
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
		if r == '十' {
			if current == 0 {
				current = 1
			}
			total += current * 10
			current = 0
		} else if d, ok := digits[r]; ok {
			current = d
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
		}
		if !httpx.DecodeJSON(w, r, &body) {
			return
		}
		if err := s.AddChannel(r.Context(), body.Name, body.Label); err != nil {
			httpx.WriteJSON(w, http.StatusBadRequest,
				map[string]string{"error": err.Error()})
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{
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
