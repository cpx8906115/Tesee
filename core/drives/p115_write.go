package drives

import (
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// DefaultP115TargetDir is the share-transfer / offline landing
// directory: 最近接收 (2026-12-20 flow). The staging watcher then
// recognizes + renames into sylink, and the sylink archive task
// archives into the library. Legacy values (MyHaven, sylink) map
// here so an old setting cannot bypass the staging step.
const DefaultP115TargetDir = "最近接收"

// CheckLogin probes the login state. ok=false is not an error.
func (c *P115) CheckLogin(ctx context.Context) (AccountStatus, error) {
	if !c.Configured() {
		return AccountStatus{Configured: false, Message: "115 未登录", NeedsLogin: true}, nil
	}
	payload, err := c.doJSON(ctx, PriorityPlayback, http.MethodGet,
		c.url("passport", "/app/1.0/web/1.0/check/sso", nil), c.headers("", nil), nil)
	if err != nil {
		return AccountStatus{Configured: true, Message: err.Error(),
			NeedsLogin: KindOf(err) == KindAuth, NeedsManual: KindOf(err) == KindManual}, nil
	}
	errno, _ := p115Errno(payload)
	data := payload.obj("data")
	uid := ""
	if data != nil {
		uid = data.str("userid", "user_id", "uid")
	}
	if uid == "" {
		uid = payload.str("userid", "user_id", "uid")
	}
	// An auth errno (99 / 990001 登录超时) or an auth-classified
	// message means the login is gone even when a stale uid is
	// still present in the payload: never report OK on uid alone.
	msg := p115Msg(payload)
	kind, classified := classifyMessage(msg)
	authFailed := p115IsAuthErrno(errno) || (classified && kind == KindAuth)
	// wechatmini-slot cookies return state=0 but carry user_id and
	// work on webapi; do not judge by state alone.
	ok := !authFailed && (uid != "" || truthy(payload["state"]))
	if ok && uid == "" {
		if n, err := c.UserID(); err == nil {
			uid = strconv.FormatInt(n, 10)
		}
	}
	if ok {
		return AccountStatus{OK: true, Configured: true, Message: "115 已登录", UID: uid}, nil
	}
	if msg == "" {
		msg = "115 登录已失效，请重新登录"
	}
	return AccountStatus{Configured: true, Message: msg, NeedsLogin: true,
		NeedsManual: classified && kind == KindManual, UID: uid}, nil
}

// Mkdir creates a directory under pid, returning its cid.
func (c *P115) Mkdir(ctx context.Context, pid, name string) (string, error) {
	if err := c.requireCookie(); err != nil {
		return "", err
	}
	form := url.Values{"pid": {pid}, "cname": {name}}
	payload, err := c.doJSON(ctx, PriorityBatch, http.MethodPost, c.url("webapi", "/files/add", nil),
		c.headers("", formCT), formBody(form))
	if err != nil {
		return "", err
	}
	if !truthy(payload["state"]) {
		return "", c.payloadError(payload, 200, "115 建目录失败")
	}
	cid := ""
	if data := payload.obj("data"); data != nil {
		cid = data.str("cid")
	}
	if cid == "" {
		cid = payload.str("cid")
	}
	if cid == "" {
		return "", newError("115", KindUnknown, "115 建目录响应缺少 cid（暂时无法确认）")
	}
	c.clearPathCache()
	return cid, nil
}

// EnsureDirPath locates or creates a directory path, returning cid.
// A purely numeric path is taken as a cid directly; "" / "0" is root.
func (c *P115) EnsureDirPath(ctx context.Context, path string) (string, error) {
	text := strings.TrimSpace(path)
	if text == "" || text == "0" {
		return "0", nil
	}
	if isAllDigits(text) {
		return text, nil
	}
	current := "0"
	for _, seg := range splitCloudPath(text) {
		// Early-stop lookup: listing a huge root whole just to
		// find one directory wastes the风控 budget.
		item, _, err := c.findEntry(ctx, current, seg, PriorityBatch)
		if err != nil {
			return "", err
		}
		found := ""
		if item != nil && item.IsDir {
			found = item.ID
		}
		if found == "" {
			found, err = c.Mkdir(ctx, current, seg)
			if err != nil {
				return "", err
			}
		}
		current = found
	}
	return current, nil
}

// GetDirIDPath locates a directory path without creating it.
func (c *P115) GetDirIDPath(ctx context.Context, path string) (string, error) {
	segments := splitCloudPath(path)
	if len(segments) == 0 {
		return "0", nil
	}
	current := "0"
	for _, seg := range segments {
		item, _, err := c.findEntry(ctx, current, seg, PriorityBatch)
		if err != nil {
			return "", err
		}
		found := ""
		if item != nil && item.IsDir {
			found = item.ID
		}
		if found == "" {
			return "", newError("115", KindNotFound, "115 目录「%s」不存在", seg)
		}
		current = found
	}
	return current, nil
}

// MoveFiles moves entries to targetCID (webapi files/move).
func (c *P115) MoveFiles(ctx context.Context, fids []string, targetCID string) error {
	if err := c.requireCookie(); err != nil {
		return err
	}
	if len(fids) == 0 {
		return newError("115", KindInvalid, "115 移动文件列表为空")
	}
	form := url.Values{"pid": {targetCID}}
	for i, fid := range fids {
		form.Set(fmt.Sprintf("fid[%d]", i), fid)
	}
	payload, err := c.doJSON(ctx, PriorityBatch, http.MethodPost, c.url("webapi", "/files/move", nil),
		c.headers("", formCT), formBody(form))
	if err != nil {
		return err
	}
	if !p115StateOK(payload) {
		return c.payloadError(payload, 200, "115 移动文件失败")
	}
	c.clearPathCache()
	return nil
}

// RenameFile renames an entry (webapi files/edit).
func (c *P115) RenameFile(ctx context.Context, fid, newName string) error {
	if err := c.requireCookie(); err != nil {
		return err
	}
	if strings.TrimSpace(newName) == "" {
		return newError("115", KindInvalid, "115 重命名目标名为空")
	}
	form := url.Values{"fid": {fid}, "file_name": {newName}}
	payload, err := c.doJSON(ctx, PriorityBatch, http.MethodPost, c.url("webapi", "/files/edit", nil),
		c.headers("", formCT), formBody(form))
	if err != nil {
		return err
	}
	if !p115StateOK(payload) {
		return c.payloadError(payload, 200, "115 重命名失败")
	}
	c.clearPathCache()
	return nil
}

// DeleteItems moves entries to the recycle bin (rb/delete).
func (c *P115) DeleteItems(ctx context.Context, fids []string) error {
	if err := c.requireCookie(); err != nil {
		return err
	}
	if len(fids) == 0 {
		return newError("115", KindInvalid, "115 删除列表为空")
	}
	form := url.Values{}
	for i, fid := range fids {
		form.Set(fmt.Sprintf("fid[%d]", i), fid)
	}
	payload, err := c.doJSON(ctx, PriorityBatch, http.MethodPost, c.url("webapi", "/rb/delete", nil),
		c.headers("", formCT), formBody(form))
	if err != nil {
		return err
	}
	if !p115StateOK(payload) {
		return c.payloadError(payload, 200, "115 删除失败")
	}
	c.clearPathCache()
	return nil
}

// RecycleBinCount lists the recycle bin (first page) and returns
// how many items it holds (capped at the page size).
func (c *P115) RecycleBinCount(ctx context.Context) (int, error) {
	if err := c.requireCookie(); err != nil {
		return 0, err
	}
	q := url.Values{"aid": {"7"}, "cid": {"0"}, "format": {"json"},
		"offset": {"0"}, "limit": {"1000"}}
	payload, err := c.doJSON(ctx, PriorityBatch, http.MethodGet,
		c.url("webapi", "/rb", q), c.headers("", nil), nil)
	if err != nil {
		return 0, err
	}
	if !p115StateOK(payload) {
		return 0, c.payloadError(payload, 200, "115 回收站列举失败")
	}
	if data, ok := payload["data"].([]any); ok {
		return len(data), nil
	}
	return 0, nil
}

// CleanRecycleBin permanently empties the recycle bin (rb/clean).
// password is the 6-digit security key; empty when none is set /
// a recent verification is still valid.
func (c *P115) CleanRecycleBin(ctx context.Context, password string) error {
	if err := c.requireCookie(); err != nil {
		return err
	}
	form := url.Values{"password": {password}}
	payload, err := c.doJSON(ctx, PriorityBatch, http.MethodPost,
		c.url("webapi", "/rb/clean", nil), c.headers("", formCT), formBody(form))
	if err != nil {
		return err
	}
	if !p115StateOK(payload) {
		return c.payloadError(payload, 200, "115 清空回收站失败")
	}
	c.clearPathCache()
	return nil
}

var (
	p115LinkRe1 = regexp.MustCompile(`(?i)(?:115\.com|115cdn\.com|anxia\.com)/s/([A-Za-z0-9_-]+)`)
	p115LinkRe2 = regexp.MustCompile(`(?i)share\.115\.com/([A-Za-z0-9_-]+)`)
	p115CodeRe  = regexp.MustCompile(`(?i)(?:访问码|提取码|password|pwd)[:：\s]*([A-Za-z0-9]{4,8})`)
)

// Parse115Link extracts (shareCode, receiveCode) from a share link.
func Parse115Link(link string) (string, string, error) {
	text := strings.TrimSpace(link)
	if text == "" {
		return "", "", newError("115", KindInvalid, "115 链接为空")
	}
	shareCode := ""
	if m := p115LinkRe1.FindStringSubmatch(text); m != nil {
		shareCode = m[1]
	} else if m := p115LinkRe2.FindStringSubmatch(text); m != nil {
		shareCode = m[1]
	}
	if shareCode == "" {
		return "", "", newError("115", KindInvalid, "无法解析 115 分享链接")
	}
	receiveCode := ""
	if u, err := url.Parse(text); err == nil {
		receiveCode = u.Query().Get("password")
		if receiveCode == "" {
			receiveCode = u.Query().Get("pwd")
		}
	}
	if receiveCode == "" {
		if m := p115CodeRe.FindStringSubmatch(text); m != nil {
			receiveCode = m[1]
		}
	}
	return shareCode, receiveCode, nil
}

// ShareSnap reads a share snapshot (all pages, 1000/page).
func (c *P115) ShareSnap(ctx context.Context, shareCode, receiveCode, cid string) ([]Entry, int, error) {
	if err := c.requireCookie(); err != nil {
		return nil, 0, err
	}
	var files []Entry
	total := 0
	offset := 0
	for page := 0; page < 100; page++ {
		q := url.Values{
			"share_code": {shareCode}, "receive_code": {receiveCode},
			"cid": {cid}, "offset": {strconv.Itoa(offset)}, "limit": {"1000"},
		}
		payload, err := c.doJSON(ctx, PriorityBatch, http.MethodGet, c.url("webapi", "/share/snap", q),
			c.headers("", nil), nil)
		if err != nil {
			return nil, 0, err
		}
		if !p115StateOK(payload) {
			return nil, 0, c.snapError(payload, receiveCode)
		}
		data := payload.obj("data")
		if data == nil {
			data = jobj{}
		}
		if shareinfo := data.obj("shareinfo"); shareinfo != nil {
			if truthy(shareinfo["have_vio_file"]) || shareinfo.str("forbid_reason") != "" {
				return nil, 0, newError("115", KindInvalid, "该 115 分享含违规内容，无法转存")
			}
		}
		batch := data.list("list")
		for _, raw := range batch {
			_, hasFID := raw.get("fid")
			files = append(files, Entry{
				ID:    raw.str("fid", "cid", "id"),
				Name:  raw.str("n", "name"),
				IsDir: !hasFID,
				Size:  raw.integer("s", "size"),
				SHA1:  strings.ToUpper(raw.str("sha", "sha1")),
				// SPIKE (p115_share_direct.go): capture the
				// pickcode if the snap payload carries one
				// (own-drive listings use "pc"). Whether
				// /share/snap actually returns it — and
				// whether downurl accepts a share pickcode
				// without receive — is unverified against
				// the live service; TransferShare ignores
				// this field, so parsing it changes no
				// production behaviour.
				Pickcode: raw.str("pc", "pickcode", "pick_code"),
			})
		}
		total = int(data.integer("count"))
		if total == 0 {
			total = len(files)
		}
		offset += len(batch)
		if len(batch) == 0 || len(files) >= total || len(batch) < 1000 {
			return files, total, nil
		}
	}
	// Page cap with entries outstanding: never return a silent
	// partial snapshot (transfer would skip the rest).
	return nil, 0, newError("115", KindUnknown,
		"115 分享条目过多，超过分页上限，无法确认完整列表")
}

func (c *P115) snapError(payload jobj, receiveCode string) *Error {
	errno, _ := p115Errno(payload)
	msg := p115Msg(payload)
	data := payload.obj("data")
	var shareinfo jobj
	if data != nil {
		shareinfo = data.obj("shareinfo")
	}
	switch {
	case p115IsAuthErrno(errno):
		return newError("115", KindAuth, "115 登录已失效，请重新登录")
	case errno == 911:
		return newError("115", KindManual, "115 需要安全验证，请在网页完成验证码后重试")
	case shareinfo != nil && (truthy(shareinfo["have_vio_file"]) || shareinfo.str("forbid_reason") != ""):
		return newError("115", KindInvalid, "该 115 分享含违规内容，无法转存")
	case strings.Contains(msg, "请输入访问码") || strings.Contains(msg, "访问码不能为空") ||
		strings.Contains(msg, "需要访问码") || strings.Contains(msg, "请输入提取码") ||
		(receiveCode == "" && (strings.Contains(msg, "访问码") || strings.Contains(msg, "提取码"))):
		return newError("115", KindInvalid, "该 115 分享需要访问码")
	case strings.Contains(msg, "访问码错误") || strings.Contains(msg, "提取码错误") ||
		strings.Contains(msg, "密码错误") || strings.Contains(msg, "访问码不正确"):
		return newError("115", KindInvalid, "115 分享访问码错误")
	case strings.Contains(msg, "分享不存在") || strings.Contains(msg, "已失效") ||
		strings.Contains(msg, "已过期") || strings.Contains(msg, "不存在") ||
		strings.Contains(msg, "已删除"):
		// Explicit invalidation evidence only.
		return newError("115", KindInvalid, "115 分享链接已失效")
	default:
		e := newError("115", KindUnknown, "115 分享读取失败：%s", firstNonEmpty(msg, "未知错误"))
		if errno != 0 {
			e.ProviderCode = strconv.FormatInt(errno, 10)
		}
		return e
	}
}

// normalizeP115Target maps empty/legacy targets to 最近接收.
func normalizeP115Target(targetDir string) string {
	t := strings.TrimSpace(targetDir)
	if t == "" || t == "MyHaven" || t == "MyHaven/离线" || t == "sylink" {
		return DefaultP115TargetDir
	}
	return t
}

// TransferShare transfers a share into targetDir (default and
// legacy values unify to 最近接收): snap -> idempotency
// check -> receive -> verify landed by listing.
func (c *P115) TransferShare(ctx context.Context, link, targetDir string) (TransferResult, error) {
	if err := c.requireCookie(); err != nil {
		return TransferResult{}, err
	}
	shareCode, receiveCode, err := Parse115Link(link)
	if err != nil {
		return TransferResult{}, err
	}
	rootFiles, _, err := c.ShareSnap(ctx, shareCode, receiveCode, "")
	if err != nil {
		return TransferResult{}, err
	}
	if len(rootFiles) == 0 {
		return TransferResult{}, newError("115", KindInvalid, "115 分享内没有可转存的文件")
	}
	targetText := normalizeP115Target(targetDir)
	targetCID, err := c.EnsureDirPath(ctx, targetText)
	if err != nil {
		return TransferResult{}, err
	}
	existing, err := c.ListDir(ctx, targetCID, PriorityBatch)
	if err != nil {
		return TransferResult{}, err
	}
	existingKeys := map[string]bool{}
	existingByName := map[string]Entry{}
	for _, item := range existing {
		existingKeys[item.Name+"\x00"+item.SHA1] = true
		existingByName[item.Name] = item
	}
	already := func(e Entry) bool {
		if e.SHA1 != "" {
			return existingKeys[e.Name+"\x00"+e.SHA1]
		}
		// No SHA1 to compare: same name must also match size
		// (when known) or it is a different version.
		have, ok := existingByName[e.Name]
		return ok && (have.Size <= 0 || e.Size <= 0 || have.Size == e.Size)
	}
	var pending []Entry
	var expectedNames []string
	var alreadyNames []string
	for _, e := range rootFiles {
		if e.Name != "" {
			expectedNames = append(expectedNames, e.Name)
		}
		if e.ID != "" && !already(e) {
			pending = append(pending, e)
		} else if e.Name != "" {
			alreadyNames = append(alreadyNames, e.Name)
		}
	}
	if len(pending) == 0 {
		return TransferResult{OK: true, Status: "exists", Detail: "目标目录已有同名文件，跳过转存",
			TargetDir: targetText, LandedNames: expectedNames,
			ExpectedNames: expectedNames}, nil
	}
	ids := make([]string, len(pending))
	for i, e := range pending {
		ids[i] = e.ID
	}
	form := url.Values{
		"share_code": {shareCode}, "receive_code": {receiveCode},
		"file_id": {strings.Join(ids, ",")}, "cid": {targetCID},
	}
	payload, err := c.doJSON(ctx, PriorityBatch, http.MethodPost, c.url("webapi", "/share/receive", nil),
		c.headers("", formCT), formBody(form))
	if err != nil {
		// receive is not idempotent: check whether it landed anyway.
		// Only a FULL identity-verified landing of the pending set
		// counts as success; a partial landing is pending, never OK.
		landed := c.verifyLanded(ctx, targetCID, pending)
		if len(landed) == len(pending) && len(landed) > 0 {
			return TransferResult{OK: true, Status: "ok", Detail: "转存成功（异常后核对确认）",
				TargetDir: targetText, LandedNames: append(alreadyNames, landed...),
				ExpectedNames: expectedNames}, nil
		}
		if len(landed) > 0 {
			// Partial landing proves the receive was accepted;
			// the rest may still be landing. Pending (reconciler
			// marks ok), never failed (failed invites a whole-pack
			// re-transfer).
			return TransferResult{OK: false, Status: "pending",
				Detail:        fmt.Sprintf("转存异常但部分文件已落盘（%d/%d），其余落地确认中，请勿重复转存：%v", len(landed), len(pending), err),
				TargetDir:     targetText,
				LandedNames:   append(alreadyNames, landed...),
				ExpectedNames: expectedNames}, nil
		}
		if transferUncertain(err) {
			// Nothing visible yet, but the receive may have
			// been accepted before the transport died.
			return TransferResult{OK: false, Status: "pending",
				Detail:        "115 转存请求异常、结果不确定，落地确认中，请勿重复转存：" + err.Error(),
				TargetDir:     targetText,
				LandedNames:   alreadyNames,
				ExpectedNames: expectedNames}, nil
		}
		return TransferResult{}, err
	}
	if !p115StateOK(payload) {
		return TransferResult{}, c.snapError(payload, receiveCode)
	}
	landed := c.verifyLanded(ctx, targetCID, pending)
	if len(landed) == len(pending) && len(landed) > 0 {
		return TransferResult{OK: true, Status: "ok", Detail: "转存成功",
			TargetDir: targetText, LandedNames: append(alreadyNames, landed...),
			ExpectedNames: expectedNames}, nil
	}
	if len(landed) > 0 {
		return TransferResult{OK: false, Status: "pending",
			Detail: fmt.Sprintf("115 已受理转存，部分文件已落盘（%d/%d），其余落地确认中，归档轮询会自动入库，请勿重复转存",
				len(landed), len(pending)),
			TargetDir:     targetText,
			LandedNames:   append(alreadyNames, landed...),
			ExpectedNames: expectedNames}, nil
	}
	// Receive was accepted (state OK) but nothing is visible yet:
	// 115 lands large packs asynchronously (observed 2-7 min for a
	// 110-episode folder, 2026-12-30), far beyond any sane verify
	// window. Report pending, never failed: the archive poll picks
	// the files up when they appear, and the ledger pending row
	// blocks a duplicate transfer meanwhile.
	return TransferResult{OK: false, Status: "pending",
		Detail:    "115 已受理转存，文件尚未在目标目录出现（大包落地较慢），归档轮询会自动入库，请勿重复转存",
		TargetDir: targetText, LandedNames: alreadyNames,
		ExpectedNames: expectedNames}, nil
}

// landedMatch reports whether a target-dir entry IS the expected
// share entry, not merely a same-name file: SHA1 must match when
// known, else size must match when both are known. Name-only is
// the last resort when the share snap carried neither.
func landedMatch(want, have Entry) bool {
	if want.Name == "" || have.Name != want.Name {
		return false
	}
	if want.SHA1 != "" {
		return strings.EqualFold(have.SHA1, want.SHA1)
	}
	if want.Size > 0 && have.Size > 0 {
		return have.Size == want.Size
	}
	return true
}

func (c *P115) verifyLanded(ctx context.Context, targetCID string, expected []Entry) []string {
	delay := c.cfg.VerifyDelay
	if delay == 0 {
		delay = 500 * time.Millisecond
	}
	var landed []string
	// 6 attempts with doubling delay (0.5s→8s, ~15s of sleep):
	// normal packs appear in 1-3s, slow ones get a longer window
	// before the caller falls back to pending.
	for attempt := 0; attempt < 6; attempt++ {
		items, err := c.ListDir(ctx, targetCID, PriorityBatch)
		if err == nil {
			landed = landed[:0]
			for _, want := range expected {
				for _, item := range items {
					if landedMatch(want, item) {
						landed = append(landed, want.Name)
						break
					}
				}
			}
			if len(landed) == len(expected) {
				return landed
			}
		}
		if attempt < 5 {
			if err := c.sleep(ctx, delay); err != nil {
				break
			}
			if delay < 8*time.Second {
				delay *= 2
			}
		}
	}
	return landed
}

func (c *P115) offlineSignTime(ctx context.Context) (uid, sign, timeVal string, err error) {
	c.mu.Lock()
	cached := c.offlineSign
	c.mu.Unlock()
	if cached != nil && c.now().Sub(cached.at) < 5*time.Minute {
		return cached.uid, cached.sign, cached.time, nil
	}
	q := url.Values{"ct": {"offline"}, "ac": {"space"}, "_": {strconv.FormatInt(c.now().UnixMilli(), 10)}}
	payload, err := c.doJSON(ctx, PriorityBatch, http.MethodGet, c.url("www", "/", q), c.headers("", nil), nil)
	if err != nil {
		return "", "", "", err
	}
	data := payload.obj("data")
	sign = payload.str("sign")
	timeVal = payload.str("time")
	if data != nil {
		if sign == "" {
			sign = data.str("sign")
		}
		if timeVal == "" {
			timeVal = data.str("time")
		}
	}
	if n, uerr := c.UserID(); uerr == nil {
		uid = strconv.FormatInt(n, 10)
	} else {
		aq := url.Values{"ct": {"ajax"}, "ac": {"get_user_aq"}}
		aqPayload, aerr := c.doJSON(ctx, PriorityBatch, http.MethodGet, c.url("my", "/", aq), c.headers("", nil), nil)
		if aerr != nil {
			return "", "", "", aerr
		}
		if aqData := aqPayload.obj("data"); aqData != nil {
			uid = aqData.str("uid", "user_id")
		}
		if uid == "" {
			uid = aqPayload.str("uid")
		}
	}
	if sign == "" || timeVal == "" {
		return "", "", "", newError("115", KindUnknown, "115 离线签名获取失败，请稍后重试")
	}
	c.mu.Lock()
	c.offlineSign = &offlineSignCache{uid: uid, sign: sign, time: timeVal, at: c.now()}
	c.mu.Unlock()
	return uid, sign, timeVal, nil
}

// OfflineResult is an offline-download task creation result.
type OfflineResult struct {
	OK        bool
	Name      string
	URL       string
	InfoHash  string
	Deduped   bool
	TargetDir string
}

// OfflineAdd adds an offline task (magnet/ed2k/http) landing in
// targetDir (default 最近接收).
func (c *P115) OfflineAdd(ctx context.Context, rawURL, targetDir string) (OfflineResult, error) {
	if err := c.requireCookie(); err != nil {
		return OfflineResult{}, err
	}
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return OfflineResult{}, newError("115", KindInvalid, "离线链接为空")
	}
	targetText := normalizeP115Target(targetDir)
	dest, err := c.EnsureDirPath(ctx, targetText)
	if err != nil {
		return OfflineResult{}, err
	}
	uid, sign, timeVal, err := c.offlineSignTime(ctx)
	if err != nil {
		return OfflineResult{}, err
	}
	q := url.Values{"ct": {"lixian"}, "ac": {"add_task_url"}}
	form := url.Values{
		"url": {rawURL}, "uid": {uid}, "sign": {sign}, "time": {timeVal},
		"wp_path_id": {dest}, "savepath": {""},
	}
	payload, err := c.doJSON(ctx, PriorityBatch, http.MethodPost, c.url("www", "/web/lixian/", q),
		c.headers("", formCT), formBody(form))
	if err != nil {
		return OfflineResult{}, err
	}
	errno, _ := p115Errno(payload)
	msg := p115Msg(payload)
	switch {
	case p115IsAuthErrno(errno):
		return OfflineResult{}, newError("115", KindAuth, "115 登录已失效，请重新登录")
	case errno == 911 || strings.Contains(msg, "验证码") || strings.Contains(msg, "安全验证"):
		return OfflineResult{}, newError("115", KindManual, "115 需要安全验证，请在网页完成验证码后重试")
	case errno == 10008:
		return OfflineResult{}, newError("115", KindInvalid, "115 离线链接无效")
	case p115StateOK(payload):
		return OfflineResult{OK: true, Name: payload.str("name"), URL: rawURL,
			InfoHash: payload.str("info_hash", "hash"), TargetDir: targetText}, nil
	case containsAny(msg, "已存在", "任务已存在", "重复", "existed", "exist"):
		return OfflineResult{OK: true, Name: payload.str("name"), URL: rawURL,
			InfoHash: payload.str("info_hash", "hash"), Deduped: true, TargetDir: targetText}, nil
	case containsAny(msg, "配额", "次数", "quota", "no times"):
		return OfflineResult{}, newError("115", KindManual, "115 离线配额不足：%s", msg)
	default:
		return OfflineResult{}, c.payloadError(payload, 200, "115 离线添加失败")
	}
}

// FileHash is the rapid-upload hash triple (uppercase hex).
type FileHash struct {
	SHA1  string // full-file SHA1, initupload fileid
	PreID string // SHA1 of first 128KiB
	Size  int64
}

const preIDSize = 131072

// HashFile streams a file once computing SHA1 + PreID.
func HashFile(path string, progress func(done, total int64)) (FileHash, error) {
	f, err := os.Open(path)
	if err != nil {
		return FileHash{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return FileHash{}, err
	}
	full := sha1.New()
	pre := sha1.New()
	preLeft := int64(preIDSize)
	var done int64
	buf := make([]byte, 1024*1024)
	for {
		n, rerr := f.Read(buf)
		if n > 0 {
			full.Write(buf[:n])
			if preLeft > 0 {
				take := int64(n)
				if take > preLeft {
					take = preLeft
				}
				pre.Write(buf[:take])
				preLeft -= take
			}
			done += int64(n)
			if progress != nil {
				progress(done, info.Size())
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return FileHash{}, rerr
		}
	}
	return FileHash{
		SHA1:  strings.ToUpper(hex.EncodeToString(full.Sum(nil))),
		PreID: strings.ToUpper(hex.EncodeToString(pre.Sum(nil))),
		Size:  info.Size(),
	}, nil
}

// SHA1Range hashes the closed byte range [start, endInclusive]
// (end clamped to EOF), uppercase hex. Used for the initupload
// status-7 challenge sign_val.
func SHA1Range(path string, start, endInclusive int64) (string, error) {
	if start < 0 || endInclusive < start {
		return "", errors.New("sha1 range invalid")
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if start >= info.Size() {
		return "", errors.New("sha1 range start beyond EOF")
	}
	end := endInclusive
	if end > info.Size()-1 {
		end = info.Size() - 1
	}
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return "", err
	}
	h := sha1.New()
	if _, err := io.CopyN(h, f, end-start+1); err != nil {
		return "", err
	}
	return strings.ToUpper(hex.EncodeToString(h.Sum(nil))), nil
}

func (c *P115) getUserKey(ctx context.Context) (string, error) {
	c.mu.Lock()
	cached := c.userKey
	c.mu.Unlock()
	if cached != "" {
		return cached, nil
	}
	payload, err := c.doJSON(ctx, PriorityBatch, http.MethodGet,
		c.url("proapi", "/android/2.0/user/upload_key", nil),
		c.headers(p115DiskUA, nil), nil)
	if err != nil {
		return "", err
	}
	if state, ok := payload.get("state"); ok && !truthy(state) {
		return "", c.payloadError(payload, 200, "115 取 userkey 失败")
	}
	userKey := ""
	if data := payload.obj("data"); data != nil {
		userKey = data.str("userkey")
	}
	if userKey == "" {
		userKey = payload.str("userkey")
	}
	if userKey == "" {
		return "", newError("115", KindUnknown, "115 取 userkey 响应缺少 userkey（暂时无法确认）")
	}
	c.mu.Lock()
	c.userKey = userKey
	c.mu.Unlock()
	return userKey, nil
}

// RapidInitResult is the normalized initupload outcome:
// Status 2 = rapid hit, 1 = upload needed, 7 = range challenge.
type RapidInitResult struct {
	Status    int
	Pickcode  string
	Bucket    string
	Object    string
	Callback  map[string]string
	SignKey   string
	SignCheck string
}

func (c *P115) RapidInit(ctx context.Context, filename string, size int64, sha1Hex, pid, signKey, signVal string) (RapidInitResult, error) {
	if err := c.requireCookie(); err != nil {
		return RapidInitResult{}, err
	}
	userKey, err := c.getUserKey(ctx)
	if err != nil {
		return RapidInitResult{}, err
	}
	uid, err := c.UserID()
	if err != nil {
		return RapidInitResult{}, err
	}
	kEc, body := buildInitUploadBody(filename, sha1Hex, size, pid, uid, userKey,
		signKey, signVal, c.now().Unix())
	// Body is raw cipher bytes; posting form data=base64 gets a
	// server-side 402 (verified live in Tesee).
	u := c.url("uplb", "/4.0/initupload.php", url.Values{"k_ec": {kEc}})
	resp, err := c.do(ctx, PriorityBatch, http.MethodPost, u,
		c.headers(p115DiskUA, formCT), body)
	if err != nil {
		return RapidInitResult{}, err
	}
	if resp.Status != 200 {
		e := newError("115", classifyHTTP(resp.Status, ""), "115 秒传初始化失败：HTTP %d", resp.Status)
		e.StatusCode = resp.Status
		return RapidInitResult{}, e
	}
	raw, err := decryptInitUploadResponse(resp.Body)
	if err != nil {
		e := newError("115", KindUnknown, "115 秒传初始化响应解密失败（暂时无法确认）")
		e.Err = err
		return RapidInitResult{}, e
	}
	status := int(raw.integer("status"))
	if status != 1 && status != 2 && status != 7 {
		return RapidInitResult{}, c.payloadError(raw, 200,
			fmt.Sprintf("115 秒传初始化未知状态：%d", status))
	}
	data := raw.obj("data")
	if data == nil {
		data = jobj{}
	}
	result := RapidInitResult{
		Status:    status,
		Pickcode:  firstNonEmpty(raw.str("pickcode"), data.str("pickcode")),
		Bucket:    firstNonEmpty(data.str("bucket"), raw.str("bucket")),
		Object:    firstNonEmpty(data.str("object"), raw.str("object")),
		SignKey:   firstNonEmpty(raw.str("sign_key"), data.str("sign_key")),
		SignCheck: firstNonEmpty(raw.str("sign_check"), data.str("sign_check")),
	}
	cb := data.obj("callback")
	if cb == nil {
		cb = raw.obj("callback")
	}
	if cb != nil {
		result.Callback = map[string]string{
			"callback":     cb.str("callback"),
			"callback_var": cb.str("callback_var"),
		}
	}
	return result, nil
}

func (c *P115) getSTS(ctx context.Context) (*stsCreds, error) {
	return c.getSTSForce(ctx, false)
}

// getSTSForce refetches STS credentials bypassing the cache
// (403 mid-upload: the cached token expired during a long
// multipart upload; the 1h cache TTL is a guess, the token's
// real lifetime is server-chosen).
func (c *P115) getSTSForce(ctx context.Context, force bool) (*stsCreds, error) {
	c.mu.Lock()
	if !force && c.sts != nil && c.now().Before(c.stsExpiresAt) {
		sts := c.sts
		c.mu.Unlock()
		return sts, nil
	}
	c.mu.Unlock()
	payload, err := c.doJSON(ctx, PriorityBatch, http.MethodGet,
		c.url("uplb", "/3.0/gettoken.php", nil), c.headers(p115DiskUA, nil), nil)
	if err != nil {
		return nil, err
	}
	candidates := []jobj{payload}
	if data := payload.obj("data"); data != nil {
		candidates = append(candidates, data)
	}
	for _, cand := range candidates {
		if cand.str("AccessKeyId") != "" && cand.str("AccessKeySecret") != "" {
			sts := &stsCreds{
				AccessKeyID:     cand.str("AccessKeyId"),
				AccessKeySecret: cand.str("AccessKeySecret"),
				SecurityToken:   cand.str("SecurityToken"),
			}
			c.mu.Lock()
			c.sts = sts
			c.stsExpiresAt = c.now().Add(time.Hour)
			c.mu.Unlock()
			return sts, nil
		}
	}
	return nil, newError("115", KindUnknown, "115 取 OSS 临时凭证失败（暂时无法确认）")
}

const (
	ossHostSuffix       = "oss-cn-shenzhen.aliyuncs.com"
	partSizeTarget      = 10 * 1024 * 1024
	partSizeGranularity = 100 * 1024
	maxParts            = 10000
)

// partSizeFor: 10MB parts, enlarged to a 100KB multiple when the
// part count would exceed 10000.
func partSizeFor(size int64) int64 {
	if size <= 0 {
		return partSizeTarget
	}
	if int64(math.Ceil(float64(size)/partSizeTarget)) <= maxParts {
		return partSizeTarget
	}
	raw := int64(math.Ceil(float64(size) / maxParts))
	return int64(math.Ceil(float64(raw)/partSizeGranularity)) * partSizeGranularity
}

func ossSubresourceQuery(subresources [][2]string) string {
	sorted := append([][2]string{}, subresources...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i][0] < sorted[j][0] })
	parts := make([]string, 0, len(sorted))
	for _, kv := range sorted {
		if kv[1] == "" {
			parts = append(parts, kv[0]) // bare key: "uploads=", not "uploads", breaks signing
		} else {
			parts = append(parts, kv[0]+"="+url.QueryEscape(kv[1]))
		}
	}
	return strings.Join(parts, "&")
}

func ossStringToSign(method, contentType, date string, ossHeaders map[string]string, bucket, obj string, subresources [][2]string) string {
	keys := sortedKeys(ossHeaders)
	lines := make([]string, 0, len(keys))
	for _, k := range keys {
		lines = append(lines, k+":"+ossHeaders[k])
	}
	resource := "/" + bucket + "/" + obj
	if len(subresources) > 0 {
		resource += "?" + ossSubresourceQuery(subresources)
	}
	return method + "\n\n" + contentType + "\n" + date + "\n" +
		strings.Join(lines, "\n") + "\n" + resource
}

func ossAuthorization(secret, accessKeyID, stringToSign string) string {
	mac := hmac.New(sha1.New, []byte(secret))
	mac.Write([]byte(stringToSign))
	return "OSS " + accessKeyID + ":" + base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// ossRequest sends one signed OSS request over HTTPS (the
// signature covers method/headers/resource, not scheme or host,
// so https needs no protocol change; plaintext http exposed the
// STS security token and file bytes). Data-plane traffic does
// not take the serial API gate (it would block playback
// direct-url resolution for the whole part upload).
//
// Retry classification mirrors the API write policy:
//   - part PUT (same partNumber/uploadId/content) and multipart
//     initiate (a lost response orphans one uploadId, no file
//     lands twice) are idempotent: transport/5xx retry with
//     backoff, re-signing per attempt (Date must stay fresh).
//   - single-part PUT and multipart complete carry the 115
//     callback that lands the file: NOT idempotent, never
//     auto-retried on transport/5xx (outcome unknown; the
//     caller verifies landing before any deliberate retry).
//   - 401/403 means OSS rejected the request before applying
//     it (expired STS mid-upload): refresh credentials and
//     retry exactly once, for every request kind.
//   - 429 is throttle: no retry.
func (c *P115) ossRequest(ctx context.Context, method, bucket, obj string, subresources [][2]string, sts *stsCreds, body []byte, contentType string, extraOSSHeaders map[string]string) (*rawResponse, error) {
	idempotent := false
	for _, kv := range subresources {
		if kv[0] == "partNumber" || kv[0] == "uploads" {
			idempotent = true
		}
	}
	var u string
	if c.cfg.OSSBaseURL != "" {
		u = strings.TrimSuffix(c.cfg.OSSBaseURL, "/") + "/" + escapeObjectPath(obj)
	} else if c.cfg.BaseURL != "" {
		u = strings.TrimSuffix(c.cfg.BaseURL, "/") + "/" + escapeObjectPath(obj)
	} else {
		u = "https://" + bucket + "." + ossHostSuffix + "/" + escapeObjectPath(obj)
	}
	if len(subresources) > 0 {
		u += "?" + ossSubresourceQuery(subresources)
	}
	backoffs := c.backoffs()
	if !idempotent {
		backoffs = nil
	}
	refreshed := false
	skipSleep := false
	for attempt := 0; ; attempt++ {
		if attempt > 0 && !skipSleep {
			if err := c.sleep(ctx, backoffs[attempt-1]); err != nil {
				return nil, err
			}
		}
		skipSleep = false
		// Sign per attempt: Date freshness + possibly refreshed STS.
		date := c.now().UTC().Format(http.TimeFormat)
		ossHeaders := map[string]string{"x-oss-security-token": sts.SecurityToken}
		for k, v := range extraOSSHeaders {
			ossHeaders[k] = v
		}
		sts2sign := ossStringToSign(method, contentType, date, ossHeaders, bucket, obj, subresources)
		headers := map[string]string{
			"User-Agent":    browserUA,
			"Date":          date,
			"Authorization": ossAuthorization(sts.AccessKeySecret, sts.AccessKeyID, sts2sign),
		}
		for k, v := range ossHeaders {
			headers[k] = v
		}
		if contentType != "" {
			headers["Content-Type"] = contentType
		}
		resp, err := c.doRawTimeout(ctx, method, u, headers, body, ossPartTimeout)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if attempt < len(backoffs) {
				continue
			}
			msg := "OSS 网络请求失败"
			if !idempotent {
				msg += "（未自动重试，结果未知，请核对落盘后重试）"
			}
			e := newError("115", KindNetwork, "%s", msg)
			e.Err = err
			return nil, e
		}
		if resp.Status == 429 {
			e := newError("115", KindThrottle, "OSS 请求过于频繁（429）")
			e.StatusCode = 429
			return nil, e
		}
		if (resp.Status == 401 || resp.Status == 403) && !refreshed {
			// Rejected before applying: safe to retry once
			// with fresh STS even for callback requests.
			fresh, ferr := c.getSTSForce(ctx, true)
			if ferr == nil && fresh.AccessKeyID != "" {
				sts = fresh
				refreshed = true
				// Retry immediately without consuming a
				// backoff slot or sleeping.
				skipSleep = true
				attempt--
				continue
			}
		}
		if resp.Status >= 500 && attempt < len(backoffs) {
			continue
		}
		return resp, nil
	}
}

// ossPartTimeout bounds one OSS data-plane request. A 10MB part
// at 100KB/s needs ~100s; the 30s API timeout restarted such
// parts forever. Context cancellation still aborts promptly.
const ossPartTimeout = 10 * time.Minute

func escapeObjectPath(obj string) string {
	parts := strings.Split(obj, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/")
}

var uploadIDRe = regexp.MustCompile(`<UploadId>([^<]+)</UploadId>`)

// OSSUpload uploads path using a status-1 RapidInit result and
// returns the pickcode. Single-part files use a plain PUT (the
// multipart-complete callback validation fails for small files on
// the 115 side, verified live in Tesee); larger files use
// multipart with 10MB parts.
func (c *P115) OSSUpload(ctx context.Context, path string, init RapidInitResult, progress func(done, total int64)) (string, error) {
	bucket := init.Bucket
	obj := strings.TrimPrefix(init.Object, "/")
	if bucket == "" || obj == "" {
		return "", newError("115", KindInvalid, "OSS 上传缺少 bucket/object")
	}
	sts, err := c.getSTS(ctx)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	size := info.Size()
	partSize := partSizeFor(size)
	partCount := int64(1)
	if size > 0 {
		partCount = int64(math.Ceil(float64(size) / float64(partSize)))
	}
	callbackHeaders := map[string]string{}
	if init.Callback["callback"] != "" {
		callbackHeaders["x-oss-callback"] = base64.StdEncoding.EncodeToString([]byte(init.Callback["callback"]))
	}
	if init.Callback["callback_var"] != "" {
		callbackHeaders["x-oss-callback-var"] = base64.StdEncoding.EncodeToString([]byte(init.Callback["callback_var"]))
	}

	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	if partCount == 1 {
		chunk, err := io.ReadAll(f)
		if err != nil {
			return "", err
		}
		resp, err := c.ossRequest(ctx, http.MethodPut, bucket, obj, nil, sts, chunk,
			"application/octet-stream", callbackHeaders)
		if err != nil {
			return "", err
		}
		if progress != nil {
			progress(size, size)
		}
		return c.ossFinish(init, resp, "OSS 上传失败")
	}

	resp, err := c.ossRequest(ctx, http.MethodPost, bucket, obj, [][2]string{{"uploads", ""}}, sts, nil, "", nil)
	if err != nil {
		return "", err
	}
	if resp.Status != 200 {
		return "", ossHTTPError("OSS 初始化分片失败", resp.Status)
	}
	m := uploadIDRe.FindSubmatch(resp.Body)
	if m == nil {
		return "", newError("115", KindUnknown, "OSS 初始化分片响应缺少 UploadId（暂时无法确认）")
	}
	uploadID := strings.TrimSpace(string(m[1]))

	type part struct {
		number int64
		etag   string
	}
	var parts []part
	var done int64
	buf := make([]byte, partSize)
	for partNumber := int64(1); partNumber <= partCount; partNumber++ {
		n, rerr := io.ReadFull(f, buf)
		if rerr != nil && rerr != io.ErrUnexpectedEOF && rerr != io.EOF {
			return "", rerr
		}
		if partNumber < partCount && n == 0 {
			return "", newError("115", KindUnknown, "OSS 分片读取文件提前结束")
		}
		chunk := buf[:n]
		resp, err := c.ossRequest(ctx, http.MethodPut, bucket, obj,
			[][2]string{{"partNumber", strconv.FormatInt(partNumber, 10)}, {"uploadId", uploadID}},
			sts, chunk, "application/octet-stream", nil)
		if err != nil {
			return "", err
		}
		if resp.Status != 200 {
			return "", ossHTTPError(fmt.Sprintf("OSS 分片 %d 上传失败", partNumber), resp.Status)
		}
		etag := strings.TrimSpace(resp.Header.Get("ETag")) // keep raw quoted form
		if etag == "" {
			return "", newError("115", KindUnknown, "OSS 分片 %d 响应缺少 ETag（暂时无法确认）", partNumber)
		}
		parts = append(parts, part{partNumber, etag})
		done += int64(n)
		if progress != nil {
			progress(done, size)
		}
	}

	var complete strings.Builder
	complete.WriteString("<CompleteMultipartUpload>")
	for _, p := range parts {
		fmt.Fprintf(&complete, "<Part><PartNumber>%d</PartNumber><ETag>%s</ETag></Part>", p.number, p.etag)
	}
	complete.WriteString("</CompleteMultipartUpload>")
	resp, err = c.ossRequest(ctx, http.MethodPost, bucket, obj,
		[][2]string{{"uploadId", uploadID}}, sts, []byte(complete.String()), "text/xml", callbackHeaders)
	if err != nil {
		return "", err
	}
	return c.ossFinish(init, resp, "OSS 完成分片失败")
}

func ossHTTPError(label string, status int) *Error {
	e := newError("115", classifyHTTP(status, ""), "%s：HTTP %d", label, status)
	e.StatusCode = status
	return e
}

func (c *P115) ossFinish(init RapidInitResult, resp *rawResponse, label string) (string, error) {
	if resp.Status != 200 || strings.Contains(string(resp.Body), "<Error>") {
		return "", ossHTTPError(label, resp.Status)
	}
	pickcode := init.Pickcode
	if payload, err := decodeJSON(resp.Body); err == nil {
		if state, ok := payload.get("state"); ok && !truthy(state) {
			// Callback validation failed (e.g. code 10002): the file
			// did not land; never report success.
			return "", newError("115", KindUnknown, "%s：115 回调校验失败（%s）",
				label, firstNonEmpty(p115Msg(payload), "state=false"))
		}
		found := payload.str("pickcode", "pick_code")
		if found == "" {
			if data := payload.obj("data"); data != nil {
				found = data.str("pickcode", "pick_code")
			}
		}
		if found != "" {
			pickcode = found
		}
	}
	return pickcode, nil
}

// UploadOptions controls UploadFile.
type UploadOptions struct {
	Filename  string    // landing name; default local basename
	RapidOnly bool      // status 1 -> need_upload, no OSS traffic (dry-run)
	Hashed    *FileHash // precomputed hash
	Progress  func(done, total int64)
}

// UploadResult: Mode rapid / uploaded / need_upload.
type UploadResult struct {
	Mode     string
	Pickcode string
	SHA1     string
	PreID    string
	Size     int64
	Init     *RapidInitResult // set for need_upload
}

// UploadFile rapid-uploads a local file into directory pid,
// handling up to 2 status-7 range challenges, then OSS-uploading
// on a miss (unless RapidOnly).
func (c *P115) UploadFile(ctx context.Context, path, pid string, opts UploadOptions) (UploadResult, error) {
	filename := strings.TrimSpace(opts.Filename)
	if filename == "" {
		filename = filepath.Base(path)
	}
	var hashed FileHash
	if opts.Hashed != nil {
		hashed = *opts.Hashed
	} else {
		h, err := HashFile(path, nil)
		if err != nil {
			return UploadResult{}, err
		}
		hashed = h
	}
	sha1Hex := strings.ToUpper(hashed.SHA1)
	preID := strings.ToUpper(hashed.PreID)
	signKey, signVal := "", ""
	var init RapidInitResult
	for round := 0; round < 3; round++ {
		var err error
		init, err = c.RapidInit(ctx, filename, hashed.Size, sha1Hex, pid, signKey, signVal)
		if err != nil {
			return UploadResult{}, err
		}
		if init.Status == 2 {
			return UploadResult{Mode: "rapid", Pickcode: init.Pickcode,
				SHA1: sha1Hex, PreID: preID, Size: hashed.Size}, nil
		}
		if init.Status == 7 {
			if round >= 2 {
				return UploadResult{}, newError("115", KindUnknown, "115 秒传二次验证次数超限")
			}
			pieces := strings.SplitN(init.SignCheck, "-", 2)
			if len(pieces) != 2 {
				return UploadResult{}, newError("115", KindUnknown, "115 秒传二次验证区间格式非法")
			}
			start, err1 := strconv.ParseInt(pieces[0], 10, 64)
			end, err2 := strconv.ParseInt(pieces[1], 10, 64)
			if err1 != nil || err2 != nil {
				return UploadResult{}, newError("115", KindUnknown, "115 秒传二次验证区间格式非法")
			}
			sv, err := SHA1Range(path, start, end)
			if err != nil {
				return UploadResult{}, err
			}
			signVal = sv
			signKey = init.SignKey
			continue
		}
		break // status 1
	}
	if opts.RapidOnly {
		initCopy := init
		return UploadResult{Mode: "need_upload", Pickcode: init.Pickcode,
			SHA1: sha1Hex, PreID: preID, Size: hashed.Size, Init: &initCopy}, nil
	}
	pickcode, err := c.OSSUpload(ctx, path, init, opts.Progress)
	if err != nil {
		return UploadResult{}, err
	}
	if pickcode == "" {
		pickcode = init.Pickcode
	}
	return UploadResult{Mode: "uploaded", Pickcode: pickcode,
		SHA1: sha1Hex, PreID: preID, Size: hashed.Size}, nil
}
