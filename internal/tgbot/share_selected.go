package tgbot

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"

	"github.com/cpx8906115/Tesee/core/drives"
	"github.com/cpx8906115/Tesee/internal/subs"
)

// 选集预览/转存 execution (P0 A4): share tree reads and
// selected transfers with drive clients built from settings
// login state, recorded in transfer_records under a
// selection-hash idempotency key — the same share with a
// different selection is a different transfer, the same
// selection retried is not executed twice. Callers gate on
// cloud_write_enabled for transfers; preview is read-only.

func (w *linkWiring) p115Client(ctx context.Context) (*drives.P115, error) {
	cookie := w.secret(ctx, "p115_cookie")
	if cookie == "" {
		return nil, fmt.Errorf("115 未登录")
	}
	return drives.NewP115(drives.P115Config{
		Config: drives.Config{MinInterval: drives.ParseMinInterval(
			w.secret(ctx, "drive_min_interval_sec"))},
		Cookie: cookie,
	}), nil
}

func (w *linkWiring) guangyaClient(ctx context.Context) (*drives.Guangya, error) {
	access := w.secret(ctx, "guangya_access_token")
	refresh := w.secret(ctx, "guangya_refresh_token")
	if access == "" && refresh == "" {
		return nil, fmt.Errorf("光鸭未登录")
	}
	settings := w.settings
	return drives.NewGuangya(drives.GuangyaConfig{
		Config: drives.Config{MinInterval: drives.ParseMinInterval(
			w.secret(ctx, "drive_min_interval_sec"))},
		AccessToken: access, RefreshToken: refresh,
		OnTokens: drives.PersistGuangyaTokens(settings, refresh),
	}), nil
}

// withAccessCode appends the extraction code when the link
// itself does not carry one (radar posts keep it separate).
func withAccessCode(link, code string) string {
	if code == "" || strings.Contains(link, "password=") ||
		strings.Contains(link, "pwd=") || strings.Contains(link, "code=") {
		return link
	}
	sep := "?"
	if strings.Contains(link, "?") {
		sep = "&"
	}
	return link + sep + "password=" + code
}

// PreviewShare reads a share's recursive tree (read-only).
func (s *LinkService) PreviewShare(ctx context.Context,
	pan, link, accessCode string) (drives.ShareTree, error) {
	if s == nil || s.w == nil {
		return drives.ShareTree{}, fmt.Errorf("转存链未配置")
	}
	return s.w.previewShare(ctx, pan, withAccessCode(link, accessCode))
}

func (w *linkWiring) previewShare(ctx context.Context,
	pan, link string) (drives.ShareTree, error) {
	if w.previewFunc != nil {
		return w.previewFunc(ctx, pan, link)
	}
	switch pan {
	case Kind115:
		client, err := w.p115Client(ctx)
		if err != nil {
			return drives.ShareTree{}, err
		}
		return client.ShareTree(ctx, link)
	case KindGuangya:
		client, err := w.guangyaClient(ctx)
		if err != nil {
			return drives.ShareTree{}, err
		}
		return client.ShareTree(ctx, link)
	}
	return drives.ShareTree{}, fmt.Errorf("不支持的网盘 %q", pan)
}

func (w *linkWiring) transferShareSelected(ctx context.Context,
	pan, link string, selectedIDs []string) (drives.TransferResult, error) {
	if w.selectedTransferFunc != nil {
		return w.selectedTransferFunc(ctx, pan, link, selectedIDs)
	}
	target := w.targetDir(ctx, pan)
	switch pan {
	case Kind115:
		client, err := w.p115Client(ctx)
		if err != nil {
			return drives.TransferResult{}, err
		}
		return client.TransferShareSelected(ctx, link, target, selectedIDs)
	case KindGuangya:
		client, err := w.guangyaClient(ctx)
		if err != nil {
			return drives.TransferResult{}, err
		}
		return client.TransferShareSelected(ctx, link, target, selectedIDs)
	}
	return drives.TransferResult{}, fmt.Errorf("不支持的网盘 %q", pan)
}

// selectionHash fingerprints a selection (sorted ids) so the
// idempotency key distinguishes selections of the same share.
func selectionHash(selectedIDs []string) string {
	ids := append([]string(nil), selectedIDs...)
	sort.Strings(ids)
	sum := sha256.Sum256([]byte(strings.Join(ids, "\x00")))
	return hex.EncodeToString(sum[:16])
}

// selectedIdemKey: share idempotency key + selection hash.
func selectedIdemKey(pan, link string, selectedIDs []string) string {
	return transferIdemKey(pan, link) + ":sel:" + selectionHash(selectedIDs)
}

// TransferShareSelected executes one manual 选集转存 under the
// selection-hash claim. Caller gates on cloud_write_enabled.
func (s *LinkService) TransferShareSelected(ctx context.Context,
	req subs.SelectedTransferRequest) (subs.SelectedTransferResult, error) {
	if s == nil || s.w == nil {
		return subs.SelectedTransferResult{Status: "failed",
			Message: "转存链未配置"}, nil
	}
	return s.w.transferSelected(ctx, req, "manual")
}

func (w *linkWiring) transferSelected(ctx context.Context,
	req subs.SelectedTransferRequest, recordSource string) (subs.SelectedTransferResult, error) {
	link := withAccessCode(req.Link, req.AccessCode)
	key := selectedIdemKey(req.PanType, link, req.SelectedIDs)
	out := subs.SelectedTransferResult{IdemKey: key}
	var claim *transferClaim
	if w.store != nil {
		c, err := w.claimTransferKey(ctx, key, req.PanType, link,
			req.Title, recordSource)
		if err != nil {
			out.Status = "failed"
			out.Message = "转存台账不可用，未执行选集转存：" + err.Error()
			return out, err
		}
		if !c.claimed {
			existing := w.existingTransferResult(ctx, req.PanType, req.Title, c)
			out.Reused = existing.Reused
			out.TargetDir = existing.TargetDir
			out.LandedNames = existing.LandedNames
			out.Message = existing.Message
			if existing.Status == StatusTransferred {
				out.OK = true
				out.Status = "exists"
			} else {
				out.Status = "deferred"
			}
			return out, nil
		}
		claim = &c
	}
	res, err := w.transferShareSelected(ctx, req.PanType, link, req.SelectedIDs)
	status, detail := "ok", res.Detail
	if err != nil {
		status, detail = "failed", err.Error()
	} else if res.Status == "pending" {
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
	out.TargetDir = res.TargetDir
	out.LandedNames = res.LandedNames
	if err != nil {
		out.Status = "failed"
		out.Message = err.Error()
		return out, err
	}
	if res.Status == "pending" {
		out.Status = "deferred"
		out.Message = "⏳ " + detail
		return out, nil
	}
	if !res.OK {
		out.Status = "failed"
		out.Message = fmt.Sprintf("选集转存未完成（%s）：%s", req.PanType, detail)
		return out, nil
	}
	out.OK = true
	out.Status = res.Status // ok|exists
	out.Message = fmt.Sprintf("已选集转存 %d 个文件到 %s",
		len(req.SelectedIDs), firstNonEmpty(res.TargetDir, w.targetDir(ctx, req.PanType)))
	if res.Detail != "" {
		out.Message += "（" + res.Detail + "）"
	}
	return out, nil
}

// AutoTransferMissing is the automatic 只转缺集 path: preview,
// annotate, flat-select missing episodes; nested/unknown
// falls back to the whole pack with the reason in Message;
// a share provably without missing episodes transfers nothing
// (deferred). Caller gates on cloud_write_enabled; points
// gates already ran upstream (link in hand).
func (s *LinkService) AutoTransferMissing(ctx context.Context,
	req subs.SelectedTransferRequest, season int,
	missing, have []int) (subs.SelectedTransferResult, error) {
	if s == nil || s.w == nil {
		return subs.SelectedTransferResult{Status: "failed",
			Message: "转存链未配置"}, nil
	}
	w := s.w
	link := withAccessCode(req.Link, req.AccessCode)
	tree, err := w.previewShare(ctx, req.PanType, link)
	if err != nil {
		// Preview failure must not stall delivery forever:
		// fall back to the whole-pack chain, saying so.
		res, terr := w.transfer(ctx, req.PanType, link, req.Title, "subs-auto")
		return autoResult(res, "分享预览失败（"+err.Error()+"），整包转存回退"), terr
	}
	drives.AnnotateShareTree(&tree, season, missing, have)
	plan := drives.PlanAutoSelection(&tree, missing)
	switch plan.Mode {
	case "selected":
		req.SelectedIDs = plan.SelectedIDs
		res, err := w.transferSelected(ctx, req, "subs-auto")
		if res.Message != "" {
			res.Message = plan.Note + "；" + res.Message
		} else {
			res.Message = plan.Note
		}
		return res, err
	case "nothing":
		return subs.SelectedTransferResult{
			Status: "deferred", Message: plan.Note}, nil
	default: // whole_pack
		res, terr := w.transfer(ctx, req.PanType, link, req.Title, "subs-auto")
		return autoResult(res, plan.Note), terr
	}
}

func autoResult(res LinkResult, note string) subs.SelectedTransferResult {
	out := subs.SelectedTransferResult{
		TargetDir: res.TargetDir, LandedNames: res.LandedNames,
		Reused: res.Reused, Message: note + "；" + res.Message,
	}
	switch {
	case res.Status == StatusTransferred:
		out.OK = true
		out.Status = "ok"
		if res.Reused {
			out.Status = "exists"
		}
	case res.Status == StatusPending:
		out.Status = "deferred"
	default:
		out.Status = "failed"
	}
	return out
}
