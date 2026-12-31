package drives

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// TransferShareSelected transfers only the selected entries of a
// share (P0 A4 选集转存）. The selection is re-validated against
// a fresh tree read — ids not in the share are refused, never
// passed upstream blind. Landing is verified in the target dir
// exactly like TransferShare; already-present entries (name +
// SHA1/size identity) are skipped, so a retry is idempotent at
// the drive layer too (the transfer_records selection-hash
// idempotency key sits above this in tgbot).

// TransferShareSelected (115): snap tree -> validate -> receive
// selected file_ids into target -> verify landed.
func (c *P115) TransferShareSelected(ctx context.Context, link, targetDir string,
	selectedIDs []string) (TransferResult, error) {
	if err := c.requireCookie(); err != nil {
		return TransferResult{}, err
	}
	shareCode, receiveCode, err := Parse115Link(link)
	if err != nil {
		return TransferResult{}, err
	}
	tree, err := c.ShareTree(ctx, link)
	if err != nil {
		return TransferResult{}, err
	}
	if tree.Truncated {
		return TransferResult{}, newError("115", KindInvalid,
			"分享目录过大预览被截断，无法确认选集完整性，未执行选集转存")
	}
	nodes, err := selectedEntries(tree, selectedIDs)
	if err != nil {
		return TransferResult{}, err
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
	already := func(n *ShareNode) bool {
		if n.SHA1 != "" {
			return existingKeys[n.Name+"\x00"+n.SHA1]
		}
		have, ok := existingByName[n.Name]
		return ok && (have.Size <= 0 || n.Size <= 0 || have.Size == n.Size)
	}
	var pending []Entry
	var expectedNames, alreadyNames []string
	for _, n := range nodes {
		expectedNames = append(expectedNames, n.Name)
		if already(n) {
			alreadyNames = append(alreadyNames, n.Name)
		} else {
			pending = append(pending, Entry{
				ID: n.ID, Name: n.Name, IsDir: n.IsDir,
				Size: n.Size, SHA1: n.SHA1,
			})
		}
	}
	if len(pending) == 0 {
		return TransferResult{OK: true, Status: "exists",
			Detail:        "所选文件目标目录已有，跳过转存",
			TargetDir:     targetText,
			LandedNames:   expectedNames,
			ExpectedNames: expectedNames,
			SelectedCount: len(nodes)}, nil
	}
	ids := make([]string, len(pending))
	for i, e := range pending {
		ids[i] = e.ID
	}
	form := url.Values{
		"share_code": {shareCode}, "receive_code": {receiveCode},
		"file_id": {strings.Join(ids, ",")}, "cid": {targetCID},
	}
	payload, err := c.doJSON(ctx, PriorityBatch, http.MethodPost,
		c.url("webapi", "/share/receive", nil),
		c.headers("", formCT), formBody(form))
	if err != nil {
		landed := c.verifyLanded(ctx, targetCID, pending)
		if len(landed) == len(pending) && len(landed) > 0 {
			return TransferResult{OK: true, Status: "ok",
				Detail:        "选集转存成功（异常后核对确认）",
				TargetDir:     targetText,
				LandedNames:   append(alreadyNames, landed...),
				ExpectedNames: expectedNames,
				SelectedCount: len(nodes)}, nil
		}
		if len(landed) > 0 {
			return TransferResult{OK: false, Status: "pending",
				Detail: fmt.Sprintf("选集转存异常但部分文件已落盘（%d/%d），其余落地确认中，请勿重复转存：%v",
					len(landed), len(pending), err),
				TargetDir:     targetText,
				LandedNames:   append(alreadyNames, landed...),
				ExpectedNames: expectedNames,
				SelectedCount: len(nodes)}, nil
		}
		if transferUncertain(err) {
			return TransferResult{OK: false, Status: "pending",
				Detail:        "115 选集转存请求异常、结果不确定，落地确认中，请勿重复转存：" + err.Error(),
				TargetDir:     targetText,
				LandedNames:   alreadyNames,
				ExpectedNames: expectedNames,
				SelectedCount: len(nodes)}, nil
		}
		return TransferResult{}, err
	}
	if !p115StateOK(payload) {
		return TransferResult{}, c.snapError(payload, receiveCode)
	}
	landed := c.verifyLanded(ctx, targetCID, pending)
	if len(landed) == len(pending) && len(landed) > 0 {
		return TransferResult{OK: true, Status: "ok", Detail: "选集转存成功",
			TargetDir:     targetText,
			LandedNames:   append(alreadyNames, landed...),
			ExpectedNames: expectedNames,
			SelectedCount: len(nodes)}, nil
	}
	if len(landed) > 0 {
		return TransferResult{OK: false, Status: "pending",
			Detail: fmt.Sprintf("115 已受理选集转存，部分文件已落盘（%d/%d），其余落地确认中，归档轮询会自动入库，请勿重复转存",
				len(landed), len(pending)),
			TargetDir:     targetText,
			LandedNames:   append(alreadyNames, landed...),
			ExpectedNames: expectedNames,
			SelectedCount: len(nodes)}, nil
	}
	// Accepted but not yet visible: 115 lands large packs
	// asynchronously; pending, never failed (see TransferShare).
	return TransferResult{OK: false, Status: "pending",
		Detail:        "115 已受理选集转存，文件尚未在目标目录出现（大包落地较慢），归档轮询会自动入库，请勿重复转存",
		TargetDir:     targetText,
		LandedNames:   alreadyNames,
		ExpectedNames: expectedNames,
		SelectedCount: len(nodes)}, nil
}

// TransferShareSelected （光鸭）: tree -> validate -> restore_share
// with only the selected fileIds -> diff-verify landed.
func (c *Guangya) TransferShareSelected(ctx context.Context, link, targetDir string,
	selectedIDs []string) (TransferResult, error) {
	shareID, code, err := ParseGuangyaLink(link)
	if err != nil {
		return TransferResult{}, err
	}
	if _, err := c.EnsureToken(ctx, PriorityBatch); err != nil {
		return TransferResult{}, err
	}
	tree, err := c.ShareTree(ctx, link)
	if err != nil {
		return TransferResult{}, err
	}
	if tree.Truncated {
		return TransferResult{}, newError("guangya", KindInvalid,
			"分享目录过大预览被截断，无法确认选集完整性，未执行选集转存")
	}
	nodes, err := selectedEntries(tree, selectedIDs)
	if err != nil {
		return TransferResult{}, err
	}
	targetText := strings.TrimSpace(targetDir)
	if targetText == "" {
		targetText = "来自：分享"
	}
	var targetID string
	if isAllDigits(targetText) && len(targetText) >= 10 {
		targetID = targetText
	} else {
		entry, err := c.EnsureDir(ctx, targetText, "")
		if err != nil {
			return TransferResult{}, err
		}
		targetID = entry.ID
	}
	snapshot, err := c.ListDir(ctx, targetID, PriorityBatch)
	if err != nil {
		return TransferResult{}, err
	}
	snapshotIDs := map[string]bool{}
	snapshotByName := map[string]Entry{}
	for _, e := range snapshot {
		snapshotIDs[e.ID] = true
		snapshotByName[e.Name] = e
	}
	// Filter already-present entries out of the restore
	// request (same-name + size-compatible), like 115 selected:
	// re-restoring them duplicates files on every retry.
	var fileIDs, expectedNames, alreadyNames []string
	for _, n := range nodes {
		expectedNames = append(expectedNames, n.Name)
		have, ok := snapshotByName[n.Name]
		if ok && !(have.Size > 0 && n.Size > 0 && have.Size != n.Size) {
			alreadyNames = append(alreadyNames, n.Name)
		} else {
			fileIDs = append(fileIDs, n.ID)
		}
	}
	if len(fileIDs) == 0 && len(expectedNames) > 0 {
		return TransferResult{OK: true, Status: "exists",
			Detail:        "所选文件目标目录已有，跳过转存",
			TargetDir:     targetText,
			LandedNames:   expectedNames,
			ExpectedNames: expectedNames,
			SelectedCount: len(nodes)}, nil
	}
	accessToken, err := c.shareAccessToken(ctx, shareID, code)
	if err != nil {
		return TransferResult{}, err
	}
	if accessToken == "" {
		if code != "" {
			return TransferResult{}, newError("guangya", KindInvalid, "光鸭分享提取码错误")
		}
		return TransferResult{}, newError("guangya", KindInvalid, "该光鸭分享需要提取码")
	}
	pending := func(detail string, landed []string) TransferResult {
		return TransferResult{OK: false, Status: "pending", Detail: detail,
			TargetDir: targetText, LandedNames: landed,
			ExpectedNames: expectedNames, SelectedCount: len(nodes)}
	}
	payload, err := c.apiPost(ctx, "/nd.bizuserres.s/v1/restore_share",
		guangyaRestoreShareRequest{
			AccessToken: accessToken, FileIDs: fileIDs, ParentID: targetID,
		}, guangyaAPIOptions{auth: true, retryAuth: true, priority: PriorityBatch})
	if err != nil {
		if transferUncertain(err) {
			return pending("光鸭选集转存请求异常、结果不确定，落地确认中，请勿重复转存："+err.Error(), alreadyNames), nil
		}
		return TransferResult{}, err
	}
	taskID := ""
	if data := payload.obj("data"); data != nil {
		taskID = data.str("taskId", "task_id", "id")
	}
	taskState := "done"
	if taskID != "" {
		timeout := c.cfg.TaskTimeout
		if timeout == 0 {
			timeout = 60 * time.Second
		}
		taskState, err = c.pollTask(ctx, taskID, timeout)
		if err != nil {
			return pending("光鸭已受理选集转存，任务状态查询异常，落地确认中，请勿重复转存："+err.Error(), alreadyNames), nil
		}
		if taskState == "failed" {
			return TransferResult{}, newError("guangya", KindUnknown, "光鸭选集转存任务失败（可重试）")
		}
	}
	diffInterval := c.cfg.DiffInterval
	if diffInterval == 0 {
		diffInterval = time.Second
	}
	diffRetries := c.cfg.DiffRetries
	if diffRetries <= 0 {
		diffRetries = 15
	}
	var landed []string
	for attempt := 0; attempt < diffRetries; attempt++ {
		current, err := c.ListDir(ctx, targetID, PriorityBatch)
		if err != nil {
			return pending("光鸭已受理选集转存，目标目录列举异常，落地确认中，请勿重复转存："+err.Error(),
				append(alreadyNames, landed...)), nil
		}
		newNames := map[string]bool{}
		presentNames := map[string]bool{}
		for _, e := range current {
			presentNames[e.Name] = true
			if !snapshotIDs[e.ID] {
				newNames[e.Name] = true
			}
		}
		landed = landed[:0]
		for _, node := range nodes {
			// New arrival, or already present with matching
			// identity (partial-exists selections). A same-name
			// different-size file is a different version and
			// never counts as landed.
			if newNames[node.Name] {
				landed = append(landed, node.Name)
				continue
			}
			if have, ok := snapshotByName[node.Name]; ok && presentNames[node.Name] &&
				(have.Size <= 0 || node.Size <= 0 || have.Size == node.Size) {
				landed = append(landed, node.Name)
			}
		}
		if len(expectedNames) > 0 && len(landed) == len(expectedNames) {
			return TransferResult{OK: true, Status: "ok", Detail: "选集转存成功",
				TargetDir:     targetText,
				LandedNames:   landed,
				ExpectedNames: expectedNames,
				SelectedCount: len(nodes)}, nil
		}
		if attempt < diffRetries-1 {
			if err := c.sleep(ctx, diffInterval); err != nil {
				return pending("光鸭已受理选集转存，落地确认中断，请勿重复转存", landed), nil
			}
		}
	}
	if len(landed) > 0 {
		return pending(fmt.Sprintf("光鸭已受理选集转存，部分文件已落盘（%d/%d），其余落地确认中，请勿重复转存",
			len(landed), len(expectedNames)), landed), nil
	}
	if taskState == "timeout" {
		return pending("光鸭选集转存任务超时、尚未确认落盘，落地确认中，请勿重复转存", alreadyNames), nil
	}
	return pending("光鸭已受理选集转存，文件尚未在目标目录出现，落地确认中，请勿重复转存", alreadyNames), nil
}
