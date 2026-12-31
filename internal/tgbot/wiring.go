package tgbot

// Batch-6 wiring: TG link handling against the unlock engine and
// the cloud-drive transfer clients.
//
//   - HDHaven resource links resolve to a candidate, then go
//     through unlock.Service (gate + direct points cap + PG ledger
//     anti-double-spend). Price above the direct cap stashes a
//     pending confirmation (settings tg_pending_unlock, 10-minute
//     expiry) and asks the admin to reply 确认/取消 — the Tesee
//     flow. 聚影 links have no detail endpoint in the client yet,
//     so they get an honest unsupported reply (聚影 unlocks flow
//     through subscription search instead).
//   - 115 / 光鸭 share links transfer into the configured
//     target dir (p115_target_dir=最近接收, guangya_target_dir=
//     来自：分享 defaults),
//     and an unlocked share link is transferred the same way.
//   - Every write path requires cloud_write_enabled=1 in addition
//     to tg_poll_enabled (polling default off, 409 protection):
//     with the gate closed the bot only identifies links
//     and explains the gate.
//
// The same chain backs the admin manual-transfer endpoint
// (LinkService.Handle, P2): identical gate/cap/ledger/transfer
// code, structured LinkResult instead of a chat reply, and the
// points confirmation is an explicit confirmed=true retry of the
// same link rather than the TG pending stash (the two channels
// never consume each other's confirmation; the unlock ledger is
// the anti-double-spend anchor either way).

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/cpx8906115/Tesee/core/drives"
	"github.com/cpx8906115/Tesee/internal/store"
	"github.com/cpx8906115/Tesee/internal/subs"
	"github.com/cpx8906115/Tesee/internal/unlock"
)

// KeyPendingUnlock is the settings key prefix for pending
// confirmations, suffixed with the chat id
// (tg_pending_unlock_<chatID>): a single global slot let one
// chat's 确认 consume another chat's pending unlock (P3-12).
const KeyPendingUnlock = "tg_pending_unlock"

const pendingTTL = 10 * time.Minute

// LinkResult statuses (manual-transfer API contract; TG renders
// Message only).
const (
	StatusTransferred    = "transferred"     // share link transferred
	StatusUnlocked       = "unlocked"        // resource unlocked (transfer may follow)
	StatusNeedsConfirm   = "needs_confirm"   // price above direct cap, nothing spent
	StatusGateClosed     = "gate_closed"     // cloud_write_enabled=0
	StatusGatePaused     = "gate_paused"     // unlock gate config/budget closed
	StatusPending        = "pending"         // ledger pending, upstream not re-called
	StatusNotConfigured  = "not_configured"  // site login state missing
	StatusUnsupported    = "unsupported"     // e.g. 聚影 direct link
	StatusInvalidLink    = "invalid_link"    // proven dead link
	StatusParseFailed    = "parse_failed"    // resolve failed, not proven dead
	StatusUnlockFailed   = "unlock_failed"   // upstream unlock error
	StatusCooldown       = "cooldown"        // source 风控 cooldown, upstream not called
	StatusTransferFailed = "transfer_failed" // share transfer did not complete
)

// LinkResult is the structured outcome of handling one link.
// Message is the human text (identical to the TG reply, modulo
// the confirm wording); the other fields let the Web UI render
// confirm dialogs and result detail without parsing prose.
type LinkResult struct {
	OK             bool     `json:"ok"`
	Status         string   `json:"status"`
	Kind           string   `json:"kind"`
	Title          string   `json:"title,omitempty"`
	Message        string   `json:"message"`
	Points         int      `json:"points,omitempty"`      // price awaiting confirmation
	Cap            int      `json:"cap,omitempty"`         // direct points cap
	PointsCost     int      `json:"points_cost,omitempty"` // actually spent
	Reused         bool     `json:"reused,omitempty"`      // ledger reuse, no spend
	AlreadyOwned   bool     `json:"already_owned,omitempty"`
	Link           string   `json:"link,omitempty"` // unlocked share link
	Pan            string   `json:"pan,omitempty"`
	TargetDir      string   `json:"target_dir,omitempty"`
	LandedNames    []string `json:"landed_names,omitempty"`
	TransferStatus string   `json:"transfer_status,omitempty"` // ok / failed / ""
}

// LinkService exposes the TG link chain to non-TG callers (the
// admin manual-transfer endpoint). Construct via Bot.LinkService
// so both channels share one wiring instance.
type LinkService struct{ w *linkWiring }

// Handle processes one link exactly as the TG bot would, except
// the points confirmation: confirmed=false never spends above
// the direct cap (StatusNeedsConfirm, no pending stash);
// confirmed=true is the admin's explicit confirmation and may
// spend the full price. The unlock ledger prevents any double
// spend across channels/retries.
func (s *LinkService) Handle(ctx context.Context, link Link, confirmed bool) (LinkResult, error) {
	if s == nil || s.w == nil {
		return LinkResult{Status: StatusNotConfigured, Kind: link.Kind,
			Message: "转存链未配置"}, nil
	}
	return s.w.handleLink(ctx, link, handleOptions{
		confirmed: confirmed, stashPending: false, recordSource: "manual",
	})
}

type handleOptions struct {
	confirmed    bool
	stashPending bool   // TG: stash candidate for 确认/取消 reply
	recordSource string // transfer_records.source: "tg" / "manual"
	chatID       int64  // TG chat owning the pending stash
	// priceFresh: candidate just came from the detail endpoint
	// (direct link resolve), skip the service price re-check.
	priceFresh bool
}

func isConfirmText(text string) bool {
	switch strings.ToLower(strings.TrimSpace(text)) {
	case "确认", "取消", "confirm", "cancel", "yes", "no":
		return true
	}
	return false
}

func isCancelText(text string) bool {
	switch strings.ToLower(strings.TrimSpace(text)) {
	case "取消", "cancel", "no":
		return true
	}
	return false
}

type linkWiring struct {
	store    *store.Store
	settings *store.Settings
	log      *slog.Logger
	now      func() time.Time
	// Test overrides.
	clientsOverride      *subs.UnlockClients
	transferFunc         func(ctx context.Context, pan, link string) (drives.TransferResult, error)
	previewFunc          func(ctx context.Context, pan, link string) (drives.ShareTree, error)
	selectedTransferFunc func(ctx context.Context, pan, link string, selectedIDs []string) (drives.TransferResult, error)
	listTargetNamesFunc  func(ctx context.Context, pan, target string) ([]string, error)
}

func newLinkWiring(st *store.Store, settings *store.Settings) *linkWiring {
	return &linkWiring{store: st, settings: settings, log: slog.Default(), now: time.Now}
}

func (w *linkWiring) clients(ctx context.Context) *subs.UnlockClients {
	if w.clientsOverride != nil {
		return w.clientsOverride
	}
	return subs.NewUnlockClients(ctx, w.settings)
}

func (w *linkWiring) writeGateReply(kind string) string {
	return fmt.Sprintf("已识别链接（%s），但云盘写路径未开启（cloud_write_enabled=0，并行期由 Tesee 执行），未做任何处理。", kind)
}

func (w *linkWiring) gateClosed(kind string) LinkResult {
	return LinkResult{Status: StatusGateClosed, Kind: kind,
		Message: w.writeGateReply(kind)}
}

func sourceDisplayName(source string) string {
	switch source {
	case unlock.SourceHDHaven:
		return "HDHaven"
	case unlock.SourceJying:
		return "聚影"
	}
	return source
}

// cooldownResult renders the shared 风控 cooldown refusal: no
// upstream call was made and nothing was spent; retry after until.
func (w *linkWiring) cooldownResult(kind, title string, until time.Time) LinkResult {
	loc := time.Local
	if l, err := time.LoadLocation("Asia/Shanghai"); err == nil {
		loc = l
	}
	return LinkResult{Status: StatusCooldown, Kind: kind, Title: title,
		Message: fmt.Sprintf("%s风控冷却中，%s 后再发（未调用上游、未扣分）。",
			sourceDisplayName(kind), until.In(loc).Format("15:04"))}
}

// ledgerReuse reports whether this resource is already unlocked
// with a link in the ledger, so handling it needs no upstream
// call and may proceed even during a 风控 cooldown.
func (w *linkWiring) ledgerReuse(ctx context.Context, source, key string) bool {
	if key == "" || w.store == nil {
		return false
	}
	ledger := &unlock.PGLedger{Pool: w.store.Pool()}
	e, ok, err := ledger.Get(ctx, source, key)
	return err == nil && ok && e.Status == unlock.StatusUnlocked && e.Link != ""
}

// HandleLink is the default TG LinkHandler.
func (w *linkWiring) HandleLink(ctx context.Context, chatID int64, link Link) (string, error) {
	res, err := w.handleLink(ctx, link, handleOptions{
		stashPending: true, recordSource: "tg", chatID: chatID,
	})
	return res.Message, err
}

func (w *linkWiring) handleLink(ctx context.Context, link Link, opts handleOptions) (LinkResult, error) {
	switch link.Kind {
	case KindHDHaven:
		return w.handleResourceLink(ctx, link, opts)
	case KindJying:
		return LinkResult{Status: StatusUnsupported, Kind: link.Kind,
			Message: "已识别聚影链接，但聚影暂不支持发链接直接解锁（无详情接口）；聚影资源经订阅搜索解锁。"}, nil
	case KindRe0:
		return LinkResult{Status: StatusUnsupported, Kind: link.Kind,
			Message: "已识别影巢链接，但影巢已移除，不解锁（未扣分）；订阅资源经 HDHaven/聚影搜索补齐。"}, nil
	case Kind115, KindGuangya:
		if !subs.WriteEnabled(ctx, w.settings) {
			return w.gateClosed(link.Kind), nil
		}
		share := link.URL
		if link.Code != "" {
			share = unlock.FoldAccessCode(share, link.Code, link.Kind)
		}
		return w.transfer(ctx, link.Kind, share, "", opts.recordSource)
	default:
		return LinkResult{Status: StatusUnsupported, Kind: link.Kind,
			Message: "无法识别的链接类型：" + link.Kind}, nil
	}
}

func (w *linkWiring) handleResourceLink(ctx context.Context, link Link, opts handleOptions) (LinkResult, error) {
	if !subs.WriteEnabled(ctx, w.settings) {
		return w.gateClosed(link.Kind), nil
	}
	clients := w.clients(ctx)
	if !clients.Configured(link.Kind) {
		return LinkResult{Status: StatusNotConfigured, Kind: link.Kind,
			Message: fmt.Sprintf("未配置 %s 登录态，无法解锁。请先在设置中绑定。", link.Kind)}, nil
	}
	// Shared 风控 cooldown (search/subscription/TG/manual): while
	// the source is restricted, do not even resolve the link
	// upstream — repeated forwards only extend the restriction.
	// Already-unlocked ledger reuse needs no upstream call.
	key := unlock.CanonicalHDHavenSlug(link.ID)
	if until := subs.SourceCooldownUntil(ctx, w.settings, clients, link.Kind,
		w.store.Pool()); !until.IsZero() && !w.ledgerReuse(ctx, link.Kind, key) {
		return w.cooldownResult(link.Kind, "", until), nil
	}
	// ResolveSlug verifies equivalent slug forms before any
	// "link dead" verdict (2026-12-12 lesson).
	cand, err := clients.HDHaven.ResolveSlug(ctx, link.ID)
	if err != nil {
		if unlock.IsInvalidLink(err) {
			return LinkResult{Status: StatusInvalidLink, Kind: link.Kind,
				Message: "链接已失效：" + err.Error()}, nil
		}
		return LinkResult{Status: StatusParseFailed, Kind: link.Kind,
			Message: "链接解析失败（未确认失效，可稍后重发）：" + err.Error()}, nil
	}
	if cand.Source == "" {
		cand.Source = link.Kind
	}
	opts.priceFresh = true // just resolved from the detail endpoint
	return w.unlockDirect(ctx, cand, opts)
}

// unlockDirect runs one direct unlock (manual, direct cap +
// confirm flow) and transfers the resulting share link when it
// is a supported pan.
func (w *linkWiring) unlockDirect(ctx context.Context, cand unlock.Candidate, opts handleOptions) (LinkResult, error) {
	base := LinkResult{Kind: cand.Source, Title: cand.Title}
	clients := w.clients(ctx)
	client := clients.Client(cand.Source)
	if client == nil || !clients.Configured(cand.Source) {
		base.Status = StatusNotConfigured
		base.Message = fmt.Sprintf("未配置 %s 登录态，无法解锁。", cand.Source)
		return base, nil
	}
	// Confirm replies land here directly (candidate stashed
	// earlier): the shared cooldown still applies, except for
	// ledger reuse / already-visible links (no upstream call).
	if until := subs.SourceCooldownUntil(ctx, w.settings, clients, cand.Source,
		w.store.Pool()); !until.IsZero() &&
		(cand.NeedsUnlock || cand.Link == "") &&
		!w.ledgerReuse(ctx, cand.Source, cand.ResourceKey()) {
		return w.cooldownResult(cand.Source, cand.Title, until), nil
	}
	ledger := &unlock.PGLedger{Pool: w.store.Pool()}
	usage, err := subs.UnlockUsage(ctx, ledger, nil, 0)
	if err != nil {
		return base, fmt.Errorf("unlock usage: %w", err)
	}
	svc := &unlock.Service{Ledger: ledger, Gate: subs.GateConfigFromSettings(ctx, w.settings)}
	res, err := svc.Unlock(ctx, client, cand, unlock.Options{
		Manual: true, Direct: true, Confirmed: opts.confirmed, Usage: usage,
		SkipPriceRecheck: opts.priceFresh,
	})
	ledgerWarn := ""
	if err != nil && res.Link != "" {
		// Points spent and link in hand; only the ledger write
		// failed. Never discard the link as "unlock failed".
		ledgerWarn = "（台账记录失败，链接有效）"
		err = nil
	}
	if err != nil {
		var confirmErr *unlock.NeedsConfirmError
		if errors.As(err, &confirmErr) {
			base.Status = StatusNeedsConfirm
			base.Points, base.Cap = confirmErr.Points, confirmErr.Cap
			if opts.stashPending {
				// Stash the price being confirmed (the
				// re-check may have found a rise): stashing
				// the stale price would re-ask forever.
				cand.Points = confirmErr.Points
				cand.PriceUnknown = confirmErr.PriceUnknown
				if serr := w.stashPending(ctx, opts.chatID, cand); serr != nil {
					return base, serr
				}
				base.Message = fmt.Sprintf("《%s》解锁需 %d 积分（自动上限 %d）。回复「确认」解锁，回复「取消」放弃（10 分钟内有效）。",
					titleOr(cand), confirmErr.Points, confirmErr.Cap)
			} else {
				base.Message = fmt.Sprintf("《%s》解锁需 %d 积分（自动上限 %d），确认后解锁。",
					titleOr(cand), confirmErr.Points, confirmErr.Cap)
			}
			return base, nil
		}
		var gateErr *unlock.GateError
		if errors.As(err, &gateErr) {
			base.Status = StatusGatePaused
			base.Message = "解锁门控未开启：" + gateErr.Decision.Reason + "。未扣分。"
			return base, nil
		}
		if errors.Is(err, unlock.ErrUnlockPending) {
			base.Status = StatusPending
			base.Message = "该资源已有解锁进行中（台账 pending），为防重复扣分未再次调用上游。稍后再发一次查看结果。"
			// Surface the recorded uncertainty (e.g. 上次结果：
			// 权限不足） instead of a bare「稍后再发」that loops
			// forever on a stuck row.
			if i := strings.Index(err.Error(), "上次结果："); i >= 0 {
				base.Message += "\n" + strings.TrimSuffix(err.Error()[i:], "）")
			} else if strings.Contains(err.Error(), "已留 pending") {
				base.Message = "解锁结果不确定，已留台账 pending 防重复扣分：" +
					strings.TrimPrefix(err.Error(), unlock.ErrUnlockPending.Error()+": ")
			}
			return base, nil
		}
		if until, started := subs.MaybeStartSourceCooldown(ctx, w.settings,
			clients, cand.Source, err); started {
			// Explicit 风控 restriction: shared 6h cooldown now
			// covers search/subscription/TG/manual alike.
			return w.cooldownResult(cand.Source, cand.Title, until), nil
		}
		base.Status = StatusUnlockFailed
		base.Message = "解锁失败：" + err.Error()
		return base, nil
	}

	base.OK = true
	base.Status = StatusUnlocked
	base.PointsCost = res.PointsCost
	base.Reused = res.Reused
	base.AlreadyOwned = res.Status == "already_owned"
	base.Link = res.Link
	var b strings.Builder
	fmt.Fprintf(&b, "✅ 已解锁《%s》", titleOr(cand))
	if res.PointsCost > 0 {
		fmt.Fprintf(&b, "（-%d 积分）", res.PointsCost)
	} else if res.Reused {
		b.WriteString("（台账复用，未扣分）")
	} else if res.Status == "already_owned" {
		b.WriteString("（已拥有，未扣分）")
	}
	b.WriteString("\n" + res.Link)
	// Transfer the share link(s) right away, Tesee-style. A
	// multi-line result transfers every line and succeeds only
	// when all of them did; a pending line is deferred, never
	// success (radar/subs callers key off Status).
	lines := unlock.SplitLinks(res.Link)
	if len(lines) > 0 {
		base.Pan = unlock.NormalizePan(res.PanType, lines[0])
	}
	supported := 0
	for _, link := range lines {
		pan := unlock.NormalizePan(res.PanType, link)
		if pan != Kind115 && pan != KindGuangya {
			continue
		}
		supported++
		tres, terr := w.transfer(ctx, pan, link, cand.Title, opts.recordSource)
		if base.TargetDir == "" {
			base.TargetDir = tres.TargetDir
		}
		base.LandedNames = append(base.LandedNames, tres.LandedNames...)
		if tres.Status == StatusPending || tres.TransferStatus == "pending" {
			base.OK = false
			base.Status = StatusPending
			base.TransferStatus = "pending"
			b.WriteString("\n" + tres.Message)
			continue
		}
		if terr != nil || tres.TransferStatus == "failed" ||
			tres.Status == StatusTransferFailed {
			// Unlocked but NOT transferred is not success: radar /
			// subscription callers key off Status, and reporting
			// StatusUnlocked here marked the candidate done with
			// nothing landed. The link stays in the message so a
			// retry reuses the ledger (no double spend).
			if base.Status != StatusPending {
				base.OK = false
				base.Status = StatusTransferFailed
				base.TransferStatus = "failed"
			}
			if terr == nil {
				terr = fmt.Errorf("%s", firstNonEmpty(tres.Message, "转存未完成"))
			}
			if opts.stashPending {
				b.WriteString("\n转存失败：" + terr.Error() + "（可把上面链接发我重试）")
			} else {
				b.WriteString("\n转存失败：" + terr.Error() + "（可重试转存，不会重复扣分）")
			}
			continue
		}
		if base.Status == StatusUnlocked {
			base.TransferStatus = "ok"
		}
		b.WriteString("\n" + tres.Message)
	}
	if supported > 0 && supported < len(lines) && base.Status == StatusUnlocked {
		// Some lines are pans this chain cannot execute: not all
		// of the unlock landed, so do not report success.
		base.OK = false
		base.Status = StatusTransferFailed
		base.TransferStatus = "failed"
		b.WriteString("\n部分链接为不支持的网盘，未全部转存")
	}
	if base.OK && cand.SubCandidateID > 0 {
		// Subscription candidate unlocked+transferred via the
		// TG confirm path: write the row back to accepted so
		// coverage/inflight reconcile sees it and the engine
		// does not re-offer it (ledger reuse already prevented
		// a second spend; the pending row was the bug).
		if _, err := w.store.Pool().Exec(ctx, `
UPDATE sub_candidates
SET status='accepted', updated_at=now(), cooldown_until=NULL
WHERE id=$1 AND status='pending'`, cand.SubCandidateID); err != nil {
			w.log.Warn("tgbot: 候选回写 accepted 失败",
				"cand", cand.SubCandidateID, "err", err)
		}
	}
	base.Message = b.String() + ledgerWarn
	return base, nil
}

func titleOr(cand unlock.Candidate) string {
	if strings.TrimSpace(cand.Title) != "" {
		return cand.Title
	}
	return cand.ResourceKey()
}

// --- pending confirmation -----------------------------------------------------

type pendingUnlock struct {
	Candidate unlock.Candidate `json:"candidate"`
	ChatID    int64            `json:"chat_id"`
	ExpiresAt int64            `json:"expires_at"`
}

func pendingUnlockKey(chatID int64) string {
	return KeyPendingUnlock + "_" + strconv.FormatInt(chatID, 10)
}

// StashPaidConfirm stashes a subscription paid candidate for
// a TG 确认/取消 reply (C3, 24h TTL, never overwrites an
// existing pending confirmation).
func (s *LinkService) StashPaidConfirm(ctx context.Context, chatID int64, cand unlock.Candidate) bool {
	if s == nil || s.w == nil || chatID == 0 {
		return false
	}
	if raw, _ := s.w.settings.Get(ctx, pendingUnlockKey(chatID), ""); strings.TrimSpace(raw) != "" {
		return false
	}
	return s.w.stashPendingTTL(ctx, chatID, cand, 24*time.Hour) == nil
}

func (w *linkWiring) stashPending(ctx context.Context, chatID int64, cand unlock.Candidate) error {
	return w.stashPendingTTL(ctx, chatID, cand, pendingTTL)
}

func (w *linkWiring) stashPendingTTL(ctx context.Context, chatID int64, cand unlock.Candidate, ttl time.Duration) error {
	if chatID == 0 {
		return fmt.Errorf("待确认解锁缺少 chat id，未保存")
	}
	raw, err := json.Marshal(pendingUnlock{
		Candidate: cand, ChatID: chatID,
		ExpiresAt: w.now().Add(ttl).Unix(),
	})
	if err != nil {
		return err
	}
	return w.settings.Set(ctx, pendingUnlockKey(chatID), string(raw))
}

func (w *linkWiring) takePending(ctx context.Context, chatID int64) (unlock.Candidate, bool) {
	if chatID == 0 {
		return unlock.Candidate{}, false
	}
	key := pendingUnlockKey(chatID)
	raw, _ := w.settings.Get(ctx, key, "")
	if strings.TrimSpace(raw) == "" {
		// Pre-P3-12 global slot: unbound to any chat, never
		// consume it for this chat; clear it so it cannot
		// be picked up later either.
		if legacy, _ := w.settings.Get(ctx, KeyPendingUnlock, ""); strings.TrimSpace(legacy) != "" {
			_ = w.settings.Set(ctx, KeyPendingUnlock, "")
		}
		return unlock.Candidate{}, false
	}
	// Clear first: a confirmation is consumed exactly once, even
	// if the unlock then fails (re-send the link to retry). If
	// the clear itself fails, do not consume — a replayed
	// confirmation must never spend twice (A3).
	if err := w.settings.Set(ctx, key, ""); err != nil {
		w.log.Warn("tgbot: 待确认解锁清除失败，未消费确认", "err", err)
		return unlock.Candidate{}, false
	}
	var p pendingUnlock
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return unlock.Candidate{}, false
	}
	if p.ChatID != chatID {
		return unlock.Candidate{}, false // not this chat's pending
	}
	if p.Candidate.Source != unlock.SourceHDHaven {
		// Stale stash from a removed source: never spend on it.
		return unlock.Candidate{}, false
	}
	if w.now().Unix() > p.ExpiresAt {
		return unlock.Candidate{}, false
	}
	return p.Candidate, true
}

// HandleConfirm processes TG 确认/取消 replies, consuming only
// the pending unlock stashed for this chat.
func (w *linkWiring) HandleConfirm(ctx context.Context, chatID int64, text string) (string, error) {
	cand, ok := w.takePending(ctx, chatID)
	if !ok {
		return "没有待确认的解锁（或已过期）。把资源链接再发一次即可。", nil
	}
	if isCancelText(text) {
		return fmt.Sprintf("已取消《%s》的解锁，未扣分。", titleOr(cand)), nil
	}
	if !subs.WriteEnabled(ctx, w.settings) {
		return w.writeGateReply(cand.Source), nil
	}
	res, err := w.unlockDirect(ctx, cand, handleOptions{
		confirmed: true, stashPending: true, recordSource: "tg",
		chatID: chatID,
	})
	return res.Message, err
}

// --- share transfer -----------------------------------------------------------

func (w *linkWiring) targetDir(ctx context.Context, pan string) string {
	key, def := "", ""
	switch pan {
	case Kind115:
		key, def = "p115_target_dir", "最近接收"
	case KindGuangya:
		key, def = "guangya_target_dir", "来自：分享"
	}
	if v, _ := w.settings.Get(ctx, key, ""); strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return def
}

func (w *linkWiring) secret(ctx context.Context, key string) string {
	v, _ := w.settings.Get(ctx, key, "")
	return strings.TrimSpace(v)
}

// transferShare executes one share transfer with login state from
// settings secrets. Callers gate on cloud_write_enabled.
func (w *linkWiring) transferShare(ctx context.Context, pan, link string) (drives.TransferResult, error) {
	if w.transferFunc != nil {
		return w.transferFunc(ctx, pan, link)
	}
	target := w.targetDir(ctx, pan)
	minInterval := drives.ParseMinInterval(w.secret(ctx, "drive_min_interval_sec"))
	switch pan {
	case Kind115:
		cookie := w.secret(ctx, "p115_cookie")
		if cookie == "" {
			return drives.TransferResult{}, fmt.Errorf("115 未登录")
		}
		return drives.NewP115(drives.P115Config{Config: drives.Config{MinInterval: minInterval}, Cookie: cookie}).TransferShare(ctx, link, target)
	case KindGuangya:
		access := w.secret(ctx, "guangya_access_token")
		refresh := w.secret(ctx, "guangya_refresh_token")
		if access == "" && refresh == "" {
			return drives.TransferResult{}, fmt.Errorf("光鸭未登录")
		}
		settings := w.settings
		return drives.NewGuangya(drives.GuangyaConfig{
			Config:      drives.Config{MinInterval: minInterval},
			AccessToken: access, RefreshToken: refresh,
			// Persist rotated tokens via the shared
			// persister (serialized, stale-client guard).
			OnTokens: drives.PersistGuangyaTokens(settings, refresh),
		}).TransferShare(ctx, link, target)
	}
	return drives.TransferResult{}, fmt.Errorf("不支持的网盘 %q", pan)
}

// transferIdemKey is the share-transfer idempotency anchor:
// pan + share key when extractable (the same share submitted via
// TG, manual transfer, or a subscription unlock — with or
// without extraction code / tracking params — is one transfer),
// else a hash of the normalized URL without code parameters.
func transferIdemKey(pan, link string) string {
	if id := extractID(pan, link); id != "" {
		return pan + ":" + id
	}
	normalized := strings.TrimSpace(link)
	if u, err := url.Parse(normalized); err == nil && u.Host != "" {
		q := u.Query()
		for name := range q {
			lower := strings.ToLower(name)
			if codeParamNames[lower] || strings.HasPrefix(lower, "utm_") {
				q.Del(name)
			}
		}
		keys := make([]string, 0, len(q))
		for k := range q {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var b strings.Builder
		b.WriteString(strings.ToLower(u.Scheme) + "://" +
			strings.ToLower(u.Host) + u.Path)
		for _, k := range keys {
			for _, v := range q[k] {
				b.WriteString("&" + k + "=" + v)
			}
		}
		normalized = b.String()
	}
	sum := sha256.Sum256([]byte(normalized))
	return pan + ":sha256:" + hex.EncodeToString(sum[:])
}

type transferClaim struct {
	id       int64
	claimed  bool
	status   string
	target   string
	title    string
	landed   []string
	expected []string
	detail   string
	// updatedAt is the claim generation token: finishTransfer
	// only finalizes the row generation it claimed, so a
	// straggler whose pending row was reclaimed cannot
	// overwrite the new claim's outcome.
	updatedAt time.Time
}

// claimTransfer atomically claims the idempotency row before any
// upstream transfer call (same contract as the unlock ledger):
// a fresh or previously-failed row is claimed (pending); an ok
// row returns the existing result for reuse; a fresh pending
// row means another channel is transferring right now — the
// caller must not execute again. A pending row older than
// 30 minutes is a crashed transfer and is reclaimed, or it
// would block the link forever.
func (w *linkWiring) claimTransfer(ctx context.Context,
	pan, link, title, recordSource string) (transferClaim, error) {
	return w.claimTransferKey(ctx, transferIdemKey(pan, link),
		pan, link, title, recordSource)
}

// claimTransferKey is claimTransfer with an explicit idempotency
// key (选集转存 keys on share + selection hash).
func (w *linkWiring) claimTransferKey(ctx context.Context, key,
	pan, link, title, recordSource string) (transferClaim, error) {
	var c transferClaim
	// Stale pending (>30m): reconcile BEFORE any reclaim. The
	// original may have landed and been archived long ago;
	// reclaiming blind re-transferred the whole pack (A1).
	// Landed => row marked ok, return the existing result.
	// Inconclusive (partial / listing or login failure /
	// unknown expected set) => stay pending, never re-execute.
	// Only positively-not-landed may be reclaimed below.
	if prev, ok, _ := w.loadPendingRow(ctx, key); ok &&
		time.Since(prev.updatedAt) > 30*time.Minute {
		outcome, rerr := w.reconcileRow(ctx, prev)
		if outcome != reconcileNotLanded {
			if rerr != nil {
				w.log.Warn("transfer: stale pending reconcile inconclusive; not re-transferring",
					"pan", pan, "key", key, "err", rerr)
			}
			return w.existingClaim(ctx, key)
		}
		w.log.Warn("transfer: stale pending positively not landed; reclaiming",
			"pan", pan, "key", key,
			"pending_since", prev.updatedAt.Format("01-02 15:04"))
	}
	err := w.store.Pool().QueryRow(ctx, `
INSERT INTO transfer_records(source, drive, resource_key, title,
                             target_path, status, detail, idem_key)
VALUES($1,$2,$3,$4,'','pending','{}'::jsonb,$5)
ON CONFLICT(idem_key) WHERE idem_key <> '' DO UPDATE SET
  status='pending', source=EXCLUDED.source, hidden=FALSE,
  title=CASE WHEN EXCLUDED.title <> '' THEN EXCLUDED.title
             ELSE transfer_records.title END,
  updated_at=now()
WHERE transfer_records.status='failed'
   OR (transfer_records.status='pending'
       AND transfer_records.updated_at < now() - interval '30 minutes')
RETURNING id, updated_at`, recordSource, pan, link, title, key).Scan(&c.id, &c.updatedAt)
	if err == nil {
		c.claimed = true
		return c, nil
	}
	if err != pgx.ErrNoRows {
		return c, err
	}
	return w.existingClaim(ctx, key)
}

// existingClaim loads the ledger row as an unclaimed result.
func (w *linkWiring) existingClaim(ctx context.Context, key string) (transferClaim, error) {
	var c transferClaim
	var raw []byte
	err := w.store.Pool().QueryRow(ctx, `
SELECT id, status, target_path, title, detail, updated_at FROM transfer_records
WHERE idem_key=$1`, key).Scan(&c.id, &c.status, &c.target, &c.title, &raw, &c.updatedAt)
	if err != nil {
		return c, err
	}
	var d struct {
		Detail   string   `json:"detail"`
		Landed   []string `json:"landed"`
		Expected []string `json:"expected"`
	}
	_ = json.Unmarshal(raw, &d)
	c.detail, c.landed, c.expected = d.Detail, d.Landed, d.Expected
	return c, nil
}

// finishTransfer finalizes a claimed row with bounded retries on
// a detached context: the transfer already happened upstream, so
// a cancelled request must not leave the row pending (which
// would block legitimate retries as "in progress" forever). The
// status='pending' guard keeps a late finish from overwriting a
// row another channel already finalized/reclaimed.
func (w *linkWiring) finishTransfer(ctx context.Context, id int64,
	claimUpdatedAt time.Time, target, status, detail string, landed, expected []string) {
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		bg, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		_, err = w.store.Pool().Exec(bg, `
UPDATE transfer_records SET status=$2, target_path=$3, detail=$4::jsonb,
  updated_at=now() WHERE id=$1 AND status='pending' AND updated_at=$5`,
			id, status, target,
			mustJSON(map[string]any{"detail": detail, "landed": landed, "expected": expected}),
			claimUpdatedAt)
		cancel()
		if err == nil {
			return
		}
	}
	w.log.Warn("transfer record finalize failed; row stays pending",
		"id", id, "err", err)
}

// transfer executes one share transfer exactly once per share
// (idempotency claim first; duplicates return the existing
// result) and records it in transfer_records under recordSource
// ("tg" / "manual"). A transport/login failure is returned as
// error (recorded as failed, so a later retry may re-claim); an
// upstream refusal is StatusTransferFailed.
func (w *linkWiring) transfer(ctx context.Context, pan, link, title, recordSource string) (LinkResult, error) {
	var claim *transferClaim
	if w.store != nil {
		c, err := w.claimTransfer(ctx, pan, link, title, recordSource)
		if err != nil {
			// No ledger, no transfer: executing unrecorded
			// risks a duplicate transfer on the next submit.
			out := LinkResult{Kind: pan, Title: title, Pan: pan,
				Status: StatusTransferFailed, TransferStatus: "failed",
				Message: "转存台账不可用，未执行转存：" + err.Error()}
			return out, err
		}
		if !c.claimed {
			return w.existingTransferResult(ctx, pan, title, c), nil
		}
		claim = &c
	}
	res, err := w.transferShare(ctx, pan, link)
	status := "ok"
	detail := res.Detail
	if err != nil {
		status, detail = "failed", err.Error()
	} else if res.Status == "pending" {
		// Upstream accepted, landing not yet visible (115 large
		// packs land minutes later): ledger stays pending so a
		// duplicate submit is blocked, archive poll ingests it.
		status = "pending"
	} else if !res.OK {
		status = "failed"
		if detail == "" {
			detail = res.Status
		}
	}
	if claim != nil {
		w.finishTransfer(ctx, claim.id, claim.updatedAt, res.TargetDir,
			status, detail, res.LandedNames, res.ExpectedNames)
	}
	out := LinkResult{Kind: pan, Title: title, Pan: pan,
		TargetDir: res.TargetDir, LandedNames: res.LandedNames,
		TransferStatus: status}
	if err != nil {
		out.Status = StatusTransferFailed
		out.Message = err.Error()
		return out, err
	}
	if res.Status == "pending" {
		out.Status = StatusPending
		out.Message = "⏳ " + detail
		return out, nil
	}
	if !res.OK {
		out.Status = StatusTransferFailed
		out.Message = fmt.Sprintf("转存未完成（%s）：%s", pan, detail)
		return out, nil
	}
	out.OK = true
	out.Status = StatusTransferred
	out.Message = fmt.Sprintf("✅ 已转存到 %s", firstNonEmpty(res.TargetDir, w.targetDir(ctx, pan)))
	if len(res.LandedNames) > 0 {
		out.Message += "：" + strings.Join(res.LandedNames, "、")
	}
	return out, nil
}

// existingTransferResult shapes the duplicate-submit reply from
// the ledger row: ok => reuse the recorded landing, pending =>
// another channel is on it, anything else => in-progress wording
// (never execute a second transfer from here).
func (w *linkWiring) existingTransferResult(ctx context.Context,
	pan, title string, c transferClaim) LinkResult {
	out := LinkResult{Kind: pan, Title: firstNonEmpty(title, c.title),
		Pan: pan, TargetDir: c.target, LandedNames: c.landed, Reused: true}
	if c.status == "ok" {
		out.OK = true
		out.Status = StatusTransferred
		out.TransferStatus = "ok"
		// Make the history reuse explicit: this is a past
		// record, not a fresh landing check — if the cloud
		// copy was deleted since, it is not re-transferred.
		when := ""
		if !c.updatedAt.IsZero() {
			when = "（" + c.updatedAt.Format("01-02 15:04") + " 历史记录）"
		}
		out.Message = fmt.Sprintf("✅ 已转存到 %s（此前已转存%s，未重复执行；如云端副本已删需人工处理）",
			firstNonEmpty(c.target, w.targetDir(ctx, pan)), when)
		if len(c.landed) > 0 {
			out.Message += "：" + strings.Join(c.landed, "、")
		}
		return out
	}
	out.Status = StatusPending
	out.TransferStatus = "pending"
	out.Message = "该链接已有转存进行中（台账 pending），未重复执行。稍后再发一次查看结果。"
	if !c.updatedAt.IsZero() {
		out.Message = fmt.Sprintf(
			"该链接已有转存进行中（台账 pending，自 %s），未重复执行。稍后再发一次查看结果。",
			c.updatedAt.Format("01-02 15:04"))
	}
	return out
}

func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

func mustJSON(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(raw)
}
