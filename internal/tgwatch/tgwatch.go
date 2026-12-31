// Package tgwatch is the Telegram user-account group watcher
// (用户 2026-12-26「自助添加群名或链接」): the admin fills
// api_id/api_hash on the :8220 settings page, logs in with his
// own TG account (phone+code, 2FA password, or QR scan), adds
// groups by name / @username / invite link, and new messages in
// those groups are scanned for 115/光鸭/HDHaven/聚影 links.
// Recognized links go through the existing bot link chain
// (tgbot.LinkService, confirmed=false): unlock gates, daily
// caps and the points-confirmation flow are unchanged, so a
// paid candidate above the direct cap never spends from here —
// the admin gets a bot notice with the link to forward/confirm.
//
// MTProto client is gotd/td (pure Go). Evaluated 2026-12-26
// against the container caps (0.95 CPU / 1024m, GOMAXPROCS=1):
// a minimal gotd binary is ~4.3MB stripped, so the Tesea binary
// grows by roughly 6-10MB; at runtime it is one idle MTProto
// TCP connection with 30-45s pings plus the updates manager —
// negligible CPU, tens of MB worst-case memory. No alternative
// (Telethon sidecar etc.) fits the single-container rule.
//
// Secrets: api_hash and the MTProto session live in the
// encrypted settings KV (SetSecret) and are never returned by
// the API or written to logs. Group access hashes ride in the
// same encrypted blob. Message bodies are never stored: only
// counters, last-message time and a link-result summary.
package tgwatch

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cpx8906115/Tesee/core/boolx"
	"github.com/cpx8906115/Tesee/core/logx"
	"github.com/cpx8906115/Tesee/internal/tgbot"
)

// Setting keys. tg_watch_api_hash / tg_watch_groups /
// tg_watch_session are stored encrypted; the rest are plain.
const (
	KeyEnabled    = "tg_watch_enabled" // default off until activated (login turns it on)
	KeyAPIID      = "tg_watch_api_id"
	KeyAPIHash    = "tg_watch_api_hash"
	KeyRatePerMin = "tg_watch_rate_per_min"
	// KeyKeywords is the keyword whitelist (用户 2026-12-26
	// 「关键词白名单」): one keyword per line. Empty = forward
	// everything (pre-whitelist behaviour); non-empty = the
	// message text must contain at least one keyword
	// (case-insensitive) for its links to be forwarded.
	KeyKeywords = "tg_watch_keywords"
	KeyGroups   = "tg_watch_groups"
	KeySession  = "tg_watch_session"
	KeySeen     = "tg_watch_seen"
	KeyState    = "tg_watch_state"
	// KeyQueue is the persisted pending-link queue (encrypted:
	// links carry share codes). A2 2026-12-26: jobs used to
	// live only in a memory channel while seen was marked at
	// enqueue, so a restart/panic/handler failure lost the
	// link forever (dedupe blocked any repost).
	KeyQueue = "tg_watch_queue"
)

// Login / runner states reported to the settings page. The page
// must show these honestly: logged_in only after the runner has
// verified the session with Telegram.
const (
	StateUnconfigured    = "unconfigured"
	StateDisabled        = "disabled"
	StateConnecting      = "connecting"
	StateLoggedOut       = "logged_out"
	StateWaitingCode     = "waiting_code"
	StateWaitingPassword = "waiting_password"
	StateWaitingQR       = "waiting_qr"
	StateLoggedIn        = "logged_in"
	StateError           = "error"
)

var (
	ErrNotConfigured = errors.New("请先填写 api_id 和 api_hash")
	ErrNotLoggedIn   = errors.New("TG 账号未登录，请先登录")
	ErrRunnerBusy    = errors.New("监听服务正在连接，请稍后再试")
)

// KV is the settings surface tgwatch needs (store.Settings).
type KV interface {
	Get(ctx context.Context, key, def string) (string, error)
	Set(ctx context.Context, key, value string) error
	SetSecret(ctx context.Context, key, value string) error
	Delete(ctx context.Context, key string) error
}

// LinkHandler is the existing bot link chain. confirmed is
// always false from here: paid unlocks above the direct cap
// come back as needs_confirm and are notified, never spent.
type LinkHandler func(ctx context.Context, link tgbot.Link) (tgbot.LinkResult, error)

// Group is one watched group/channel. AccessHash is persisted
// (encrypted blob) but never exposed through the API.
type Group struct {
	ID         int64  `json:"id"`
	Kind       string `json:"kind"` // channel | chat
	Title      string `json:"title"`
	Username   string `json:"username,omitempty"`
	AccessHash int64  `json:"access_hash,omitempty"`
	Joined     bool   `json:"joined"`
	AddedAt    int64  `json:"added_at"`
}

// GroupView is the API shape (no access hash).
type GroupView struct {
	ID       int64  `json:"id"`
	Kind     string `json:"kind"`
	Title    string `json:"title"`
	Username string `json:"username,omitempty"`
	Joined   bool   `json:"joined"`
	AddedAt  int64  `json:"added_at"`
}

func (g Group) View() GroupView {
	return GroupView{ID: g.ID, Kind: g.Kind, Title: g.Title,
		Username: g.Username, Joined: g.Joined, AddedAt: g.AddedAt}
}

// Candidate is one name-search hit the admin can pick.
type Candidate struct {
	ID       int64  `json:"id"`
	Kind     string `json:"kind"`
	Title    string `json:"title"`
	Username string `json:"username,omitempty"`
	Members  int    `json:"members,omitempty"`
	Joined   bool   `json:"joined"`
}

// Account is the logged-in identity shown on the settings page.
type Account struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	Username string `json:"username,omitempty"`
	Phone    string `json:"phone,omitempty"` // masked
}

// Counters are cumulative pipeline tallies (persisted).
type Counters struct {
	MessagesSeen int64 `json:"messages_seen"`
	LinksFound   int64 `json:"links_found"`
	Handled      int64 `json:"handled"`
	Deduped      int64 `json:"deduped"`
	RateLimited  int64 `json:"rate_limited"`
	Dropped      int64 `json:"dropped"`
	// KeywordFiltered counts messages skipped because the
	// keyword whitelist was non-empty and none matched.
	KeywordFiltered int64 `json:"keyword_filtered"`
}

// LastEvent summarizes the most recent handled link. No message
// body, no share code.
type LastEvent struct {
	At     int64  `json:"at"`
	Group  string `json:"group"`
	Kind   string `json:"kind"`
	Status string `json:"status"`
	Title  string `json:"title,omitempty"`
}

// Status is the settings-page status payload.
type Status struct {
	Enabled    bool        `json:"enabled"`
	Configured bool        `json:"configured"`
	APIIDSet   bool        `json:"api_id_set"`
	APIHashSet bool        `json:"api_hash_set"`
	State      string      `json:"state"`
	Account    *Account    `json:"account,omitempty"`
	Groups     []GroupView `json:"groups"`
	GroupCount int         `json:"group_count"`
	// Keywords is the active whitelist (empty = forward all).
	Keywords      []string   `json:"keywords"`
	LastMessageAt int64      `json:"last_message_at,omitempty"`
	LastEvent     *LastEvent `json:"last_event,omitempty"`
	Counters      Counters   `json:"counters"`
	QueuePending  int        `json:"queue_pending"`
	QRURL         string     `json:"qr_url,omitempty"`
	Error         string     `json:"error,omitempty"`
}

// IncomingMessage is one group message handed to the pipeline
// (built by the gotd dispatcher in client.go, or by tests).
type IncomingMessage struct {
	PeerID    int64
	PeerKind  string // channel | chat
	MessageID int
	Text      string
	Entities  []tgbot.MessageEntity
	Markup    *tgbot.InlineKeyboardMarkup
	Out       bool // sent by the account itself
	Date      time.Time
}

// pendingJob is one queued link, persisted in KeyQueue before
// its seen mark is written, and removed only after a terminal
// outcome. Retryable failures stay queued with bounded
// attempts + backoff; exhausting them unmarks seen so a repost
// can retry, and notifies the admin with the link.
type pendingJob struct {
	Group    Group      `json:"group"`
	Link     tgbot.Link `json:"link"`
	SeenKey  string     `json:"seen_key"`
	Attempts int        `json:"attempts"`
	NextAt   int64      `json:"next_at,omitempty"` // unix milliseconds
}

type persistedState struct {
	LastMessageAt int64      `json:"last_message_at"`
	LastEvent     *LastEvent `json:"last_event,omitempty"`
	Counters      Counters   `json:"counters"`
}

type seenEntry struct {
	Key string `json:"k"`
	At  int64  `json:"t"`
}

const (
	seenCap     = 500
	seenTTL     = 7 * 24 * time.Hour
	queueCap    = 32
	defaultRate = 10 // links per minute
	// maxJobAttempts bounds one queued link's total tries
	// (initial + retries) before it is dropped + unmarked.
	maxJobAttempts = 4
	// Counter/state write throttle for link-less traffic.
	statePersistInterval = time.Minute
	statePersistBatch    = 100
)

// Service owns the watcher state, pipeline and runner.
type Service struct {
	kv     KV
	log    *slog.Logger
	handle LinkHandler
	notify func(ctx context.Context, text string) error
	now    func() time.Time

	mu            sync.Mutex
	state         string
	account       *Account
	qrURL         string
	lastErr       string
	groups        []Group
	groupsLoaded  bool
	seen          map[string]int64
	seenLoaded    bool
	rateWindow    []time.Time
	counters      Counters
	lastMessageAt int64
	lastEvent     *LastEvent
	candidates    map[string]candidateCache
	pending       []pendingJob
	pendingLoaded bool
	// stateDirty/statePersistedAt throttle counter/state
	// persistence (item 6): no-link and keyword-filtered
	// messages only bump in-memory counters; the state blob
	// is written at most every statePersistInterval or
	// statePersistBatch messages, and always alongside a
	// link enqueue (persistSeenLocked). Seen marks for
	// no-link messages stay memory-only until then — a
	// restart replay just re-derives "no_link", and a
	// keyword-filtered message is never marked seen at all,
	// so widening the whitelist + repost still forwards.
	stateDirty       int
	statePersistedAt time.Time
	wake             chan struct{}
	workerOnce       sync.Once
	// retryBase is the first retry delay (doubles per
	// attempt, capped); tests shrink it.
	retryBase time.Duration

	// Runner control (client.go).
	runnerMu     sync.Mutex
	runnerCancel context.CancelFunc
	runnerFP     string
	runnerDone   chan struct{}
	inbox        chan op
	kickCh       chan struct{}
	lastStart    time.Time
	failStreak   int
}

type candidateCache struct {
	group   Group
	expires time.Time
}

// Options wires the service. Notify may be nil (notices then
// only land in status/logs).
type Options struct {
	KV     KV
	Logger *slog.Logger
	Handle LinkHandler
	Notify func(ctx context.Context, text string) error
	Now    func() time.Time
}

func New(opts Options) *Service {
	s := &Service{
		kv: opts.KV, log: opts.Logger, handle: opts.Handle,
		notify: opts.Notify, now: opts.Now,
		state: StateLoggedOut, seen: map[string]int64{},
		candidates: map[string]candidateCache{},
		wake:       make(chan struct{}, 1),
		retryBase:  30 * time.Second,
		inbox:      make(chan op, 4),
		kickCh:     make(chan struct{}, 1),
	}
	if s.log == nil {
		s.log = slog.Default()
	}
	if s.now == nil {
		s.now = time.Now
	}
	// Restart recovery: drain any persisted queue even before
	// the next group message arrives.
	if s.kv != nil {
		s.startWorker()
	}
	return s
}

type config struct {
	enabled    bool
	apiID      int
	apiHash    string
	ratePerMin int
	keywords   []string
}

const (
	maxKeywords     = 100
	maxKeywordRunes = 64
)

// ParseKeywords splits the stored whitelist (one keyword per
// line) into a clean list: trimmed, blanks dropped, deduped
// case-insensitively (first spelling wins), capped.
func ParseKeywords(raw string) []string {
	out := []string{}
	seen := map[string]bool{}
	for _, line := range strings.Split(raw, "\n") {
		kw := strings.TrimSpace(line)
		if kw == "" {
			continue
		}
		if r := []rune(kw); len(r) > maxKeywordRunes {
			kw = string(r[:maxKeywordRunes])
		}
		key := strings.ToLower(kw)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, kw)
		if len(out) >= maxKeywords {
			break
		}
	}
	return out
}

// MatchKeywords reports whether text passes the whitelist:
// empty whitelist passes everything; otherwise the text must
// contain at least one keyword, case-insensitively.
func MatchKeywords(text string, keywords []string) bool {
	if len(keywords) == 0 {
		return true
	}
	lower := strings.ToLower(text)
	for _, kw := range keywords {
		if kw != "" && strings.Contains(lower, strings.ToLower(kw)) {
			return true
		}
	}
	return false
}

// Keywords returns the active whitelist.
func (s *Service) Keywords(ctx context.Context) []string {
	raw, _ := s.kv.Get(ctx, KeyKeywords, "")
	return ParseKeywords(raw)
}

// SetKeywords replaces the whitelist (normalized) and returns
// the stored list. An empty list restores forward-all.
func (s *Service) SetKeywords(ctx context.Context, keywords []string) ([]string, error) {
	clean := ParseKeywords(strings.Join(keywords, "\n"))
	if err := s.kv.Set(ctx, KeyKeywords, strings.Join(clean, "\n")); err != nil {
		return nil, err
	}
	return clean, nil
}

func (c config) configured() bool { return c.apiID > 0 && c.apiHash != "" }

func (c config) fingerprint() string {
	h := sha256.Sum256([]byte(c.apiHash))
	return fmt.Sprintf("%v|%d|%s", c.enabled, c.apiID, hex.EncodeToString(h[:6]))
}

func (s *Service) loadConfig(ctx context.Context) config {
	cfg := config{ratePerMin: defaultRate}
	if v, _ := s.kv.Get(ctx, KeyEnabled, "0"); true {
		cfg.enabled = boolx.Parse(v, false)
	}
	if v, _ := s.kv.Get(ctx, KeyAPIID, ""); v != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			cfg.apiID = n
		}
	}
	cfg.apiHash, _ = s.kv.Get(ctx, KeyAPIHash, "")
	cfg.apiHash = strings.TrimSpace(cfg.apiHash)
	if v, _ := s.kv.Get(ctx, KeyRatePerMin, ""); v != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n >= 1 && n <= 60 {
			cfg.ratePerMin = n
		}
	}
	if v, _ := s.kv.Get(ctx, KeyKeywords, ""); v != "" {
		cfg.keywords = ParseKeywords(v)
	}
	return cfg
}

// --- groups persistence -------------------------------------------------

func (s *Service) loadGroupsLocked(ctx context.Context) []Group {
	if s.groupsLoaded {
		return s.groups
	}
	s.groupsLoaded = true
	raw, _ := s.kv.Get(ctx, KeyGroups, "")
	if strings.TrimSpace(raw) != "" {
		var groups []Group
		if err := json.Unmarshal([]byte(raw), &groups); err == nil {
			s.groups = groups
		} else {
			s.log.Warn("tgwatch: 群列表解析失败，按空列表处理", "err", err)
		}
	}
	return s.groups
}

func (s *Service) saveGroupsLocked(ctx context.Context) error {
	raw, err := json.Marshal(s.groups)
	if err != nil {
		return err
	}
	// Encrypted: access hashes are bearer-ish identifiers.
	return s.kv.SetSecret(ctx, KeyGroups, string(raw))
}

// Groups returns the watched groups (API views).
func (s *Service) Groups(ctx context.Context) []GroupView {
	s.mu.Lock()
	defer s.mu.Unlock()
	groups := s.loadGroupsLocked(ctx)
	out := make([]GroupView, 0, len(groups))
	for _, g := range groups {
		out = append(out, g.View())
	}
	return out
}

func (s *Service) groupByPeer(ctx context.Context, kind string, id int64) (Group, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, g := range s.loadGroupsLocked(ctx) {
		if g.Kind == kind && g.ID == id {
			return g, true
		}
	}
	return Group{}, false
}

// upsertGroup adds or refreshes one group and persists.
func (s *Service) upsertGroup(ctx context.Context, g Group) (Group, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	groups := s.loadGroupsLocked(ctx)
	for i, cur := range groups {
		if cur.Kind == g.Kind && cur.ID == g.ID {
			if g.Title != "" {
				cur.Title = g.Title
			}
			if g.Username != "" {
				cur.Username = g.Username
			}
			if g.AccessHash != 0 {
				cur.AccessHash = g.AccessHash
			}
			cur.Joined = cur.Joined || g.Joined
			groups[i] = cur
			s.groups = groups
			return cur, s.saveGroupsLocked(ctx)
		}
	}
	if g.AddedAt == 0 {
		g.AddedAt = s.now().Unix()
	}
	s.groups = append(groups, g)
	return g, s.saveGroupsLocked(ctx)
}

// RemoveGroup deletes one watched group by peer id. It does not
// leave the TG group itself — listening just stops.
func (s *Service) RemoveGroup(ctx context.Context, kind string, id int64) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	groups := s.loadGroupsLocked(ctx)
	out := groups[:0]
	removed := false
	for _, g := range groups {
		if g.ID == id && (kind == "" || g.Kind == kind) {
			removed = true
			continue
		}
		out = append(out, g)
	}
	if !removed {
		return false, nil
	}
	s.groups = out
	return true, s.saveGroupsLocked(ctx)
}

// --- seen / counters persistence ---------------------------------------

func (s *Service) loadSeenLocked(ctx context.Context) {
	if s.seenLoaded {
		return
	}
	s.seenLoaded = true
	s.statePersistedAt = s.now()
	raw, _ := s.kv.Get(ctx, KeySeen, "")
	if strings.TrimSpace(raw) == "" {
		return
	}
	var entries []seenEntry
	if err := json.Unmarshal([]byte(raw), &entries); err != nil {
		return
	}
	cutoff := s.now().Add(-seenTTL).Unix()
	for _, e := range entries {
		if e.At >= cutoff {
			s.seen[e.Key] = e.At
		}
	}
	// Counters / last event ride along on first load.
	if rawState, _ := s.kv.Get(ctx, KeyState, ""); strings.TrimSpace(rawState) != "" {
		var st persistedState
		if err := json.Unmarshal([]byte(rawState), &st); err == nil {
			s.counters = st.Counters
			s.lastMessageAt = st.LastMessageAt
			s.lastEvent = st.LastEvent
		}
	}
}

func (s *Service) persistSeenLocked(ctx context.Context) error {
	entries := make([]seenEntry, 0, len(s.seen))
	for k, at := range s.seen {
		entries = append(entries, seenEntry{Key: k, At: at})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].At > entries[j].At })
	if len(entries) > seenCap {
		entries = entries[:seenCap]
		keep := map[string]int64{}
		for _, e := range entries {
			keep[e.Key] = e.At
		}
		s.seen = keep
	}
	raw, err := json.Marshal(entries)
	if err != nil {
		return err
	}
	if err := s.kv.Set(ctx, KeySeen, string(raw)); err != nil {
		return err
	}
	s.stateDirty = 0
	s.statePersistedAt = s.now()
	s.persistStateLocked(ctx)
	return nil
}

// --- pending queue persistence ------------------------------------------

func (s *Service) loadPendingLocked(ctx context.Context) {
	if s.pendingLoaded {
		return
	}
	s.pendingLoaded = true
	raw, err := s.kv.Get(ctx, KeyQueue, "")
	if err != nil || strings.TrimSpace(raw) == "" {
		if err != nil {
			s.log.Warn("tgwatch: 待处理队列读取失败", "err", err)
		}
		return
	}
	var jobs []pendingJob
	if err := json.Unmarshal([]byte(raw), &jobs); err != nil {
		s.log.Warn("tgwatch: 待处理队列解析失败，按空队列处理", "err", err)
		return
	}
	s.pending = jobs
}

func (s *Service) persistPendingLocked(ctx context.Context) error {
	raw, err := json.Marshal(s.pending)
	if err != nil {
		return err
	}
	// Encrypted: links carry share codes/passwords.
	return s.kv.SetSecret(ctx, KeyQueue, string(raw))
}

func (s *Service) wakeWorker() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *Service) persistStateLocked(ctx context.Context) {
	raw, err := json.Marshal(persistedState{
		LastMessageAt: s.lastMessageAt, LastEvent: s.lastEvent,
		Counters: s.counters,
	})
	if err == nil {
		_ = s.kv.Set(ctx, KeyState, string(raw))
	}
}

// persistStateThrottledLocked aggregates counter-only updates:
// writes at most once per statePersistInterval or per
// statePersistBatch messages. Caller holds s.mu.
func (s *Service) persistStateThrottledLocked(ctx context.Context) {
	s.stateDirty++
	if s.stateDirty < statePersistBatch &&
		s.now().Sub(s.statePersistedAt) < statePersistInterval {
		return
	}
	s.stateDirty = 0
	s.statePersistedAt = s.now()
	s.persistStateLocked(ctx)
}

// --- status --------------------------------------------------------------

func (s *Service) setState(state string, account *Account, qrURL, errText string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state = state
	if account != nil {
		s.account = account
	}
	if state == StateLoggedOut || state == StateUnconfigured || state == StateDisabled {
		s.account = nil
	}
	s.qrURL = qrURL
	s.lastErr = errText
}

func (s *Service) currentState() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

// Status builds the settings-page payload. Config-derived
// states (unconfigured/disabled) win over the runner state so
// the page never claims logged-in after creds were cleared.
func (s *Service) Status(ctx context.Context) Status {
	cfg := s.loadConfig(ctx)
	s.mu.Lock()
	s.loadSeenLocked(ctx)
	s.loadPendingLocked(ctx)
	groups := s.loadGroupsLocked(ctx)
	st := Status{
		Enabled: cfg.enabled, Configured: cfg.configured(),
		APIIDSet: cfg.apiID > 0, APIHashSet: cfg.apiHash != "",
		State: s.state, Account: s.account, QRURL: s.qrURL,
		Error: s.lastErr, Counters: s.counters,
		LastMessageAt: s.lastMessageAt, LastEvent: s.lastEvent,
		QueuePending: len(s.pending),
	}
	for _, g := range groups {
		st.Groups = append(st.Groups, g.View())
	}
	s.mu.Unlock()
	if st.Groups == nil {
		st.Groups = []GroupView{}
	}
	st.GroupCount = len(st.Groups)
	st.Keywords = cfg.keywords
	if st.Keywords == nil {
		st.Keywords = []string{}
	}
	switch {
	case !cfg.configured():
		st.State = StateUnconfigured
		st.Account = nil
		st.QRURL = ""
	case !cfg.enabled:
		st.State = StateDisabled
		st.Account = nil
		st.QRURL = ""
	}
	return st
}

// SetEnabled flips the master switch and nudges the supervisor.
func (s *Service) SetEnabled(ctx context.Context, enabled bool) error {
	v := "0"
	if enabled {
		v = "1"
	}
	if err := s.kv.Set(ctx, KeyEnabled, v); err != nil {
		return err
	}
	s.kick()
	return nil
}

// ensureEnabled turns the watcher on when the admin starts a
// login / add-group flow while it was off (one less dead end).
func (s *Service) ensureEnabled(ctx context.Context) {
	cfg := s.loadConfig(ctx)
	if !cfg.enabled {
		_ = s.kv.Set(ctx, KeyEnabled, "1")
	}
	s.kick()
}

// --- message pipeline ----------------------------------------------------

// ProcessMessage is the pipeline entry: peer filter, link
// extraction, dedupe, rate limit, enqueue. It never blocks on
// the link chain and never stores the message body. The return
// value is a machine outcome for tests/logs.
func (s *Service) ProcessMessage(ctx context.Context, msg IncomingMessage) string {
	group, ok := s.groupByPeer(ctx, msg.PeerKind, msg.PeerID)
	if !ok {
		return "ignored_peer"
	}
	if msg.Out {
		return "ignored_out"
	}
	now := s.now()
	// Keyword whitelist: checked before the seen mark, so a
	// filtered message is not deduped away — if the admin
	// later widens the whitelist, a repost still forwards.
	if kws := s.Keywords(ctx); !MatchKeywords(msg.Text, kws) {
		s.mu.Lock()
		s.loadSeenLocked(ctx)
		s.counters.MessagesSeen++
		s.counters.KeywordFiltered++
		if msg.Date.IsZero() {
			s.lastMessageAt = now.Unix()
		} else {
			s.lastMessageAt = msg.Date.Unix()
		}
		s.persistStateThrottledLocked(ctx)
		s.mu.Unlock()
		return "keyword_filtered"
	}
	s.mu.Lock()
	s.loadSeenLocked(ctx)
	s.counters.MessagesSeen++
	if msg.Date.IsZero() {
		s.lastMessageAt = now.Unix()
	} else {
		s.lastMessageAt = msg.Date.Unix()
	}
	msgKey := fmt.Sprintf("m:%s:%d:%d", msg.PeerKind, msg.PeerID, msg.MessageID)
	if msg.MessageID != 0 {
		if _, dup := s.seen[msgKey]; dup {
			s.counters.Deduped++
			s.persistStateThrottledLocked(ctx)
			s.mu.Unlock()
			return "deduped"
		}
		s.seen[msgKey] = now.Unix()
	}
	s.mu.Unlock()

	links, _ := tgbot.DetectMessageLinks(msg.Text, msg.Entities, msg.Markup)
	// Only the four supported sources; 影巢 (re0) stays removed.
	filtered := links[:0]
	for _, l := range links {
		switch l.Kind {
		case tgbot.Kind115, tgbot.KindGuangya, tgbot.KindHDHaven, tgbot.KindJying:
			filtered = append(filtered, l)
		}
	}
	links = filtered
	if len(links) == 0 {
		// No link: nothing durable to record. The msgKey
		// seen mark stays in memory only; counters persist
		// throttled. (Was: full seen-list rewrite per
		// group message.)
		s.mu.Lock()
		s.persistStateThrottledLocked(ctx)
		s.mu.Unlock()
		return "no_link"
	}

	cfg := s.loadConfig(ctx)
	outcome := "queued"
	s.mu.Lock()
	s.loadPendingLocked(ctx)
	s.counters.LinksFound += int64(len(links))
	var accepted []pendingJob
	queued, dropped := 0, 0
	for _, link := range links {
		key := "l:" + link.Kind + "|" + link.ID
		if link.ID == "" {
			key = "l:" + link.Kind + "|" + link.URL
		}
		if _, dup := s.seen[key]; dup {
			s.counters.Deduped++
			outcome = "deduped"
			continue
		}
		// Sliding-window rate limit over accepted links.
		cutoff := now.Add(-time.Minute)
		window := s.rateWindow[:0]
		for _, t := range s.rateWindow {
			if t.After(cutoff) {
				window = append(window, t)
			}
		}
		s.rateWindow = window
		if len(s.rateWindow) >= cfg.ratePerMin {
			s.counters.RateLimited++
			dropped++
			outcome = "rate_limited"
			continue
		}
		if len(s.pending)+len(accepted) >= queueCap {
			s.counters.Dropped++
			dropped++
			outcome = "dropped_full"
			continue
		}
		accepted = append(accepted, pendingJob{
			Group: group, Link: link, SeenKey: key})
		s.rateWindow = append(s.rateWindow, now)
		queued++
		outcome = "queued"
	}
	if queued > 0 {
		// Persist the queue BEFORE marking seen: a crash
		// between the two must replay the job, never lose it
		// behind a dedupe mark. On persist failure roll back
		// everything (seen, rate window) so a repost retries.
		before := len(s.pending)
		s.pending = append(s.pending, accepted...)
		if err := s.persistPendingLocked(ctx); err != nil {
			s.pending = s.pending[:before]
			s.rateWindow = s.rateWindow[:len(s.rateWindow)-queued]
			if msg.MessageID != 0 {
				delete(s.seen, msgKey)
			}
			s.counters.Dropped += int64(queued)
			s.log.Warn("tgwatch: 待处理队列落盘失败，链接未入队", "err", err)
			s.mu.Unlock()
			return "dropped_persist"
		}
		for _, j := range accepted {
			s.seen[j.SeenKey] = now.Unix()
		}
	} else if dropped > 0 && msg.MessageID != 0 {
		// Nothing queued (rate-limited/full): unmark the
		// message so a replay/repost can retry the link.
		delete(s.seen, msgKey)
	}
	if err := s.persistSeenLocked(ctx); err != nil {
		// Queue is already durable; a lost seen mark only
		// risks a duplicate enqueue after restart, which the
		// link chain handles idempotently.
		s.log.Warn("tgwatch: seen 落盘失败", "err", err)
	}
	s.mu.Unlock()
	if queued > 0 {
		s.startWorker()
		s.wakeWorker()
	}
	return outcome
}
func (s *Service) startWorker() {
	s.workerOnce.Do(func() {
		go s.workerLoop()
	})
}

// workerLoop drains the persisted queue one job at a time.
// Every job runs behind a panic guard: a panicking handler
// must neither kill the worker nor lose the link (it counts
// as a retryable failure).
func (s *Service) workerLoop() {
	for {
		job, wait, ok := s.nextJob()
		if !ok {
			if wait > 0 {
				select {
				case <-s.wake:
				case <-time.After(wait):
				}
			} else {
				<-s.wake
			}
			continue
		}
		s.runJob(job)
	}
}

// nextJob returns the first due job (not removed yet — removal
// happens after a terminal outcome, so a crash mid-handle
// replays it) or how long until the next one is due.
func (s *Service) nextJob() (pendingJob, time.Duration, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadPendingLocked(context.Background())
	now := s.now().UnixMilli()
	var wait time.Duration
	for _, j := range s.pending {
		if j.NextAt <= now {
			return j, 0, true
		}
		if d := time.Duration(j.NextAt-now) * time.Millisecond; wait == 0 || d < wait {
			wait = d
		}
	}
	return pendingJob{}, wait, false
}

func retryableStatus(status string) bool {
	switch status {
	case "error", tgbot.StatusGateClosed, tgbot.StatusGatePaused,
		tgbot.StatusCooldown, tgbot.StatusNotConfigured,
		tgbot.StatusParseFailed, tgbot.StatusUnlockFailed,
		tgbot.StatusTransferFailed, tgbot.StatusPending:
		return true
	}
	return false
}

func (s *Service) retryDelay(attempt int) time.Duration {
	base := s.retryBase
	if base <= 0 {
		base = 30 * time.Second
	}
	d := base << (attempt - 1)
	if d > 15*time.Minute || d <= 0 {
		d = 15 * time.Minute
	}
	return d
}

// runJob handles one job and settles its queue entry: terminal
// outcomes remove it; retryable failures reschedule with
// backoff up to maxJobAttempts, then drop + unmark seen +
// notify the admin with the link for manual forwarding.
func (s *Service) runJob(j pendingJob) {
	res := s.handleJob(j)
	ctx := context.Background()
	s.mu.Lock()
	s.loadPendingLocked(ctx)
	idx := -1
	for i, cur := range s.pending {
		if cur.SeenKey == j.SeenKey {
			idx = i
			break
		}
	}
	if idx < 0 {
		s.mu.Unlock()
		return // already settled elsewhere
	}
	if retryableStatus(res.Status) {
		s.pending[idx].Attempts++
		if s.pending[idx].Attempts < maxJobAttempts {
			delay := s.retryDelay(s.pending[idx].Attempts)
			s.pending[idx].NextAt = s.now().Add(delay).UnixMilli()
			if err := s.persistPendingLocked(ctx); err != nil {
				s.log.Warn("tgwatch: 重试调度落盘失败", "err", err)
			}
			s.log.Warn("tgwatch: 群链接处理失败，已排重试",
				"group", j.Group.Title, "kind", j.Link.Kind,
				"status", res.Status, "attempt", s.pending[idx].Attempts,
				"delay", delay.String())
			s.mu.Unlock()
			return
		}
		// Exhausted: drop, roll back the seen mark so a
		// repost retries, and tell the admin.
		s.pending = append(s.pending[:idx], s.pending[idx+1:]...)
		delete(s.seen, j.SeenKey)
		if err := s.persistPendingLocked(ctx); err != nil {
			s.log.Warn("tgwatch: 队列落盘失败", "err", err)
		}
		if err := s.persistSeenLocked(ctx); err != nil {
			s.log.Warn("tgwatch: seen 落盘失败", "err", err)
		}
		s.mu.Unlock()
		s.log.Warn("tgwatch: 群链接多次处理失败，已放弃并解除去重",
			"group", j.Group.Title, "kind", j.Link.Kind, "status", res.Status)
		if s.notify != nil {
			text := fmt.Sprintf("TG 群监听「%s」链接多次处理失败（%s），已解除去重，转发给机器人可手动重试：\n%s",
				j.Group.Title, res.Status, j.Link.URL)
			nctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			if err := s.notify(nctx, text); err != nil {
				s.log.Warn("tgwatch: 通知发送失败", "err", err)
			}
			cancel()
		}
		return
	}
	s.pending = append(s.pending[:idx], s.pending[idx+1:]...)
	if err := s.persistPendingLocked(ctx); err != nil {
		s.log.Warn("tgwatch: 队列落盘失败", "err", err)
	}
	s.mu.Unlock()
}

// handleJob runs one link through the existing chain and
// notifies the admin for actionable outcomes only. A panic in
// the chain is recovered into a retryable "error" result.
func (s *Service) handleJob(j pendingJob) (res tgbot.LinkResult) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	defer func() {
		if r := recover(); r != nil {
			s.log.Warn("tgwatch: 链接处理 panic，已恢复",
				"group", j.Group.Title, "kind", j.Link.Kind,
				"panic", logx.Redact(fmt.Sprint(r)))
			res = tgbot.LinkResult{Status: "error", Kind: j.Link.Kind,
				Message: "处理异常（panic），将重试"}
		}
	}()
	if s.handle == nil {
		s.log.Warn("tgwatch: 链接处理链未配置", "kind", j.Link.Kind)
		return tgbot.LinkResult{Status: tgbot.StatusNotConfigured, Kind: j.Link.Kind}
	}
	res, err := s.handle(ctx, j.Link)
	if err != nil {
		res = tgbot.LinkResult{Status: "error", Kind: j.Link.Kind,
			Message: logx.Redact(err.Error())}
	}
	s.mu.Lock()
	s.counters.Handled++
	s.lastEvent = &LastEvent{
		At: s.now().Unix(), Group: j.Group.Title, Kind: j.Link.Kind,
		Status: res.Status, Title: res.Title,
	}
	s.persistStateLocked(ctx)
	s.mu.Unlock()
	s.log.Info("tgwatch: 群链接已处理", "group", j.Group.Title,
		"kind", j.Link.Kind, "status", res.Status)
	if s.notify == nil {
		return res
	}
	var text string
	switch res.Status {
	case tgbot.StatusNeedsConfirm:
		text = fmt.Sprintf("TG 群监听「%s」发现付费资源待确认：%s（%d 分，超过直达上限 %d，未扣分）。\n把下面链接转发给机器人并回复「确认」即可解锁：\n%s",
			j.Group.Title, res.Title, res.Points, res.Cap, j.Link.URL)
	case tgbot.StatusTransferred, tgbot.StatusUnlocked:
		text = fmt.Sprintf("TG 群监听「%s」：%s", j.Group.Title, res.Message)
	default:
		return res
	}
	if err := s.notify(ctx, text); err != nil {
		s.log.Warn("tgwatch: 通知发送失败", "err", err)
	}
	return res
}
