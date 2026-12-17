package server

// Manual write endpoints (P2): the three Web UI actions that
// previously only toasted 未实现 — manual check-in, download
// add, manual link transfer. Admin-only (:8220 management
// surface), behind the
// cloud_write_enabled gate (423 while off, matching pt/cloudsvc);
// each delegates to the same engine the scheduler/TG bot use, so
// idempotency and anti-double-spend semantics are identical:
//
//   - POST /api/checkin/run     checkin.Engine.RunOnce (+ PT
//     CheckinAll for scope=pt/all): same当日幂等 — succeeded
//     sources are never re-called, failures cap at 3/day with a
//     30min retry interval (force=true bypasses only the wait).
//   - POST /api/downloads/add   magnet/torrent URL into
//     qBittorrent category tesee (archive.QBClient via
//     pt.SettingsQBAdder, settings-fresh per request).
//   - POST /api/cloud/transfer  tgbot.LinkService — the exact
//     TG unlock/transfer chain (gate + direct points cap + PG
//     ledger). Above-cap prices return needs_confirm and spend
//     nothing; confirm=true on a retry of the same link is the
//     explicit confirmation (RE0/HDHaven paid gate unchanged).

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/cpx8906115/Tesee/core/boolx"
	"github.com/cpx8906115/Tesee/core/httpx"
	"github.com/cpx8906115/Tesee/internal/archive"
	"github.com/cpx8906115/Tesee/internal/checkin"
	"github.com/cpx8906115/Tesee/internal/pt"
	"github.com/cpx8906115/Tesee/internal/tgbot"
)

// ManualLinkHandler is the manual-transfer chain surface
// (tgbot.LinkService in production; fakes in tests).
type ManualLinkHandler interface {
	Handle(ctx context.Context, link tgbot.Link, confirmed bool) (tgbot.LinkResult, error)
}

func (d Deps) registerManual(mux *http.ServeMux) {
	reg := func(pattern string, fn http.HandlerFunc) {
		mux.Handle(pattern, d.Auth.RequireAdmin(fn))
	}
	reg("POST /api/checkin/run", d.manualCheckin)
	reg("POST /api/downloads/add", d.manualDownloadAdd)
	reg("POST /api/cloud/transfer", d.manualTransfer)
}

// writeGateClosed reports whether the cloud write gate is off;
// when it is, it writes the 423 response and returns true.
func (d Deps) writeGateClosed(w http.ResponseWriter, r *http.Request) bool {
	if d.Cloud != nil && d.Cloud.WriteEnabled(r.Context()) {
		return false
	}
	if d.Cloud == nil && d.Settings != nil {
		// Tests may wire Settings without Cloud; same setting.
		v, _ := d.Settings.Get(r.Context(), "cloud_write_enabled", "0")
		if boolx.Parse(v, false) {
			return false
		}
	}
	httpx.WriteJSON(w, http.StatusLocked, map[string]string{
		"error": "云盘写路径未开启（cloud_write_enabled=0），未做任何处理"})
	return true
}

// --- manual check-in ----------------------------------------------------------

type checkinOutcome struct {
	Source      string     `json:"source"`
	Status      string     `json:"status"`
	Points      int        `json:"points,omitempty"`
	Attempts    int        `json:"attempts"`
	Detail      string     `json:"detail,omitempty"`
	NextRetryAt *time.Time `json:"next_retry_at,omitempty"`
}

// manualCheckin runs one check-in pass. Body (all optional):
// {"scope":"cloud"|"pt"|"all" (default "all"), "force":bool}.
// force bypasses only the 30min retry wait — never the
// already-succeeded stop or the 3/day cap.
func (d Deps) manualCheckin(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Scope string `json:"scope"`
		Force bool   `json:"force"`
	}
	if !httpx.DecodeJSONOptional(w, r, &body) {
		return
	}
	scope := strings.ToLower(strings.TrimSpace(body.Scope))
	if scope == "" {
		scope = "all"
	}
	if scope != "cloud" && scope != "pt" && scope != "all" {
		httpx.WriteJSON(w, http.StatusBadRequest,
			map[string]string{"error": "scope 须为 cloud / pt / all"})
		return
	}
	// Dependency precheck before anything runs: scope=all must
	// not half-execute then report a missing module.
	if (scope == "cloud" || scope == "all") && d.Checkin == nil {
		httpx.WriteJSON(w, http.StatusNotImplemented,
			map[string]string{"error": "签到引擎未配置"})
		return
	}
	if (scope == "pt" || scope == "all") && d.PT == nil {
		httpx.WriteJSON(w, http.StatusNotImplemented,
			map[string]string{"error": "PT 模块未配置"})
		return
	}
	if d.writeGateClosed(w, r) {
		return
	}
	ctx := r.Context()
	out := map[string]any{"scope": scope, "force": body.Force}
	okCount, total := 0, 0

	if scope == "cloud" || scope == "all" {
		sum, err := d.Checkin.RunOnce(ctx, body.Force)
		if errors.Is(err, checkin.ErrAllFailed) {
			err = nil // render per-source outcomes; ok=false below
		}
		switch {
		case errors.Is(err, checkin.ErrRunning):
			httpx.WriteJSON(w, http.StatusConflict,
				map[string]string{"error": "签到正在进行中，稍后再试"})
			return
		case errors.Is(err, checkin.ErrNoSources):
			httpx.WriteJSON(w, http.StatusUnprocessableEntity,
				map[string]string{"error": "未配置签到源"})
			return
		case err != nil:
			httpx.WriteJSON(w, http.StatusInternalServerError,
				map[string]string{"error": "internal"})
			return
		}
		outcomes := make([]checkinOutcome, 0, len(sum.Outcomes))
		for _, o := range sum.Outcomes {
			oc := checkinOutcome{Source: o.Source, Status: o.Status,
				Points: o.Points, Attempts: o.Attempts, Detail: o.Detail}
			if !o.NextRetryAt.IsZero() {
				t := o.NextRetryAt
				oc.NextRetryAt = &t
			}
			outcomes = append(outcomes, oc)
			total++
			switch o.Status {
			case checkin.StatusSuccess, checkin.StatusAlready,
				checkin.StatusSkippedSuccess, checkin.StatusSkipped:
				okCount++
			}
		}
		out["date"] = sum.Date
		out["cloud"] = map[string]any{
			"date": sum.Date, "disabled": sum.Disabled, "outcomes": outcomes,
		}
	}

	if scope == "pt" || scope == "all" {
		results, err := d.PT.CheckinAll(ctx, true)
		if errors.Is(err, pt.ErrAllFailed) {
			err = nil // render per-site rows; ok=false below
		}
		if errors.Is(err, pt.ErrDisabled) && scope == "all" {
			// PT master switch off: cloud check-in still counts.
			out["pt"] = []pt.Checkin{}
			err = nil
		}
		if err != nil {
			if errors.Is(err, pt.ErrDisabled) {
				httpx.WriteJSON(w, http.StatusLocked,
					map[string]string{"error": err.Error()})
				return
			}
			if errors.Is(err, pt.ErrWriteDisabled) {
				httpx.WriteJSON(w, http.StatusLocked,
					map[string]string{"error": "云盘写路径未开启（cloud_write_enabled=0），未做任何处理"})
				return
			}
			httpx.WriteJSON(w, http.StatusInternalServerError,
				map[string]string{"error": "internal"})
			return
		}
		if results == nil {
			results = []pt.Checkin{}
		}
		out["pt"] = results
		for _, c := range results {
			total++
			if c.Success {
				okCount++
			}
		}
	}

	if _, hasDate := out["date"]; !hasDate {
		loc, err := time.LoadLocation("Asia/Shanghai")
		if err != nil {
			loc = time.Local
		}
		out["date"] = time.Now().In(loc).Format("2006-01-02")
	}
	out["ok"] = total > 0 && okCount == total
	out["message"] = fmt.Sprintf("签到完成：成功 %d/%d", okCount, total)
	httpx.WriteJSON(w, http.StatusOK, out)
}

// --- download add ---------------------------------------------------------------

// validDownloadURL accepts magnet links (btih/btmh) and
// http(s) torrent URLs; anything else is rejected before qB is
// touched. The category is always tesee — never client-chosen —
// so manually added torrents enter the archive pipeline.
func validDownloadURL(raw string) bool {
	raw = strings.TrimSpace(raw)
	lower := strings.ToLower(raw)
	if strings.HasPrefix(lower, "magnet:?") {
		return strings.Contains(lower, "xt=urn:btih:") ||
			strings.Contains(lower, "xt=urn:btmh:")
	}
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

// manualDownloadAdd adds one magnet/torrent URL to qBittorrent
// under category tesee. Body: {"url": "..."} ("magnet"/"link"
// accepted as aliases). A torrent qB already has is success
// with status "already".
func (d Deps) manualDownloadAdd(w http.ResponseWriter, r *http.Request) {
	var body struct {
		URL    string `json:"url"`
		Magnet string `json:"magnet"`
		Link   string `json:"link"`
	}
	if !httpx.DecodeJSON(w, r, &body) {
		return
	}
	raw := strings.TrimSpace(body.URL)
	if raw == "" {
		raw = strings.TrimSpace(body.Magnet)
	}
	if raw == "" {
		raw = strings.TrimSpace(body.Link)
	}
	if !validDownloadURL(raw) {
		httpx.WriteJSON(w, http.StatusBadRequest,
			map[string]string{"error": "请输入磁力链接或种子链接（http/https）"})
		return
	}
	if d.writeGateClosed(w, r) {
		return
	}
	ctx := r.Context()
	adder := d.QBAdder
	if adder == nil {
		adder = &pt.SettingsQBAdder{Settings: d.Settings}
	}
	if cfg, ok := adder.(interface{ Configured(context.Context) bool }); ok && !cfg.Configured(ctx) {
		httpx.WriteJSON(w, http.StatusUnprocessableEntity,
			map[string]string{"error": "qBittorrent 地址未配置（设置 qb_url）"})
		return
	}
	err := adder.AddTorrentURL(ctx, raw, archive.TeseeCategory)
	switch {
	case err == nil:
		httpx.WriteJSON(w, http.StatusOK, map[string]any{
			"ok": true, "status": "added", "category": archive.TeseeCategory,
			"message": "已添加下载"})
	case errors.Is(err, pt.ErrAlreadyPushed), errors.Is(err, archive.ErrTorrentExists):
		httpx.WriteJSON(w, http.StatusOK, map[string]any{
			"ok": true, "status": "already", "category": archive.TeseeCategory,
			"message": "该种子已在 qBittorrent 中"})
	default:
		httpx.WriteJSON(w, http.StatusBadGateway,
			map[string]string{"error": err.Error()})
	}
}

// --- manual transfer ------------------------------------------------------------

// manualTransfer handles one pasted link/text (first recognized
// link; extraction codes in the text are honoured, as in TG).
// Body: {"link": "...", "confirm": bool} ("url"/"text" aliases).
// Above-cap resource prices return 200 needs_confirm with
// points/cap and spend nothing; re-POST the same link with
// confirm=true to spend. Failure statuses carry the same JSON
// body plus "error" (= message) with a non-200 code.
func (d Deps) manualTransfer(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Link    string `json:"link"`
		URL     string `json:"url"`
		Text    string `json:"text"`
		Confirm bool   `json:"confirm"`
	}
	if !httpx.DecodeJSON(w, r, &body) {
		return
	}
	raw := strings.TrimSpace(body.Link)
	if raw == "" {
		raw = strings.TrimSpace(body.URL)
	}
	if raw == "" {
		raw = strings.TrimSpace(body.Text)
	}
	links := tgbot.DetectLinks(raw)
	if len(links) == 0 {
		httpx.WriteJSON(w, http.StatusBadRequest, map[string]string{
			"error": "未识别到链接（支持 HDHaven/影巢/聚影/115/光鸭/123 分享链接）"})
		return
	}
	if d.writeGateClosed(w, r) {
		return
	}
	if d.Links == nil {
		httpx.WriteJSON(w, http.StatusNotImplemented,
			map[string]string{"error": "转存链未配置"})
		return
	}
	res, err := d.Links.Handle(r.Context(), links[0], body.Confirm)
	if err != nil {
		// Transport/record failures: the structured result (if
		// any) still describes what happened; never leak internals
		// beyond the chain's own credential-free messages.
		msg := res.Message
		if msg == "" {
			msg = "转存处理失败"
		}
		httpx.WriteJSON(w, http.StatusBadGateway, transferResponse(res, len(links), msg))
		return
	}
	status := http.StatusOK
	switch res.Status {
	case tgbot.StatusTransferred, tgbot.StatusUnlocked, tgbot.StatusNeedsConfirm:
		// 200: success, or the confirm prompt the UI acts on.
	case tgbot.StatusGateClosed:
		status = http.StatusLocked
	case tgbot.StatusPending:
		status = http.StatusConflict
	case tgbot.StatusGatePaused, tgbot.StatusNotConfigured,
		tgbot.StatusUnsupported, tgbot.StatusInvalidLink:
		status = http.StatusUnprocessableEntity
	default: // parse_failed / unlock_failed / transfer_failed
		status = http.StatusBadGateway
	}
	errMsg := ""
	if status != http.StatusOK {
		errMsg = res.Message
	}
	httpx.WriteJSON(w, status, transferResponse(res, len(links), errMsg))
}

func transferResponse(res tgbot.LinkResult, detected int, errMsg string) map[string]any {
	out := map[string]any{
		"ok": res.OK, "status": res.Status, "kind": res.Kind,
		"message": res.Message, "links_detected": detected,
	}
	if res.Title != "" {
		out["title"] = res.Title
	}
	if res.Points != 0 {
		out["points"] = res.Points
	}
	if res.Cap != 0 {
		out["cap"] = res.Cap
	}
	if res.PointsCost != 0 {
		out["points_cost"] = res.PointsCost
	}
	if res.Reused {
		out["reused"] = true
	}
	if res.AlreadyOwned {
		out["already_owned"] = true
	}
	if res.Link != "" {
		out["link"] = res.Link
	}
	if res.Pan != "" {
		out["pan"] = res.Pan
	}
	if res.TargetDir != "" {
		out["target_dir"] = res.TargetDir
	}
	if len(res.LandedNames) > 0 {
		out["landed_names"] = res.LandedNames
	}
	if res.TransferStatus != "" {
		out["transfer_status"] = res.TransferStatus
	}
	if errMsg != "" {
		out["error"] = errMsg
	}
	return out
}
