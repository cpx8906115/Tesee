package drives

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// EnsureDir locates or creates a (possibly nested) directory.
// Code 159 (name exists) reuses the existing directory.
func (c *Guangya) EnsureDir(ctx context.Context, name, parentID string) (Entry, error) {
	if _, err := c.EnsureToken(ctx, PriorityBatch); err != nil {
		return Entry{}, err
	}
	segments := splitCloudPath(name)
	currentID := normalizeGuangyaParent(parentID)
	if len(segments) == 0 {
		return Entry{ID: currentID, IsDir: true, ParentID: currentID}, nil
	}
	var current Entry
	for _, seg := range segments {
		var found *Entry
		items, err := c.ListDir(ctx, currentID, PriorityBatch)
		if err != nil {
			return Entry{}, err
		}
		for i := range items {
			if items[i].IsDir && items[i].Name == seg {
				found = &items[i]
				break
			}
		}
		if found != nil {
			current = *found
			currentID = found.ID
			continue
		}
		payload, err := c.apiPost(ctx, "/nd.bizuserres.s/v1/file/create_dir", guangyaCreateDirRequest{
			ParentID: currentID, DirName: seg, FailIfNameExist: true,
		}, guangyaAPIOptions{auth: true, retryAuth: true, priority: PriorityBatch,
			allowCodes: map[int64]bool{159: true}})
		if err != nil {
			return Entry{}, err
		}
		newID := ""
		if data := payload.obj("data"); data != nil {
			newID = data.str("fileId", "fid", "id")
		}
		if newID != "" {
			current = Entry{ID: newID, Name: seg, IsDir: true, ParentID: currentID}
			currentID = newID
			continue
		}
		items, err = c.ListDir(ctx, currentID, PriorityBatch)
		if err != nil {
			return Entry{}, err
		}
		found = nil
		for i := range items {
			if items[i].IsDir && items[i].Name == seg {
				found = &items[i]
				break
			}
		}
		if found == nil {
			return Entry{}, newError("guangya", KindUnknown, "光鸭目录「%s」创建后未能确认（可重试）", seg)
		}
		current = *found
		currentID = found.ID
	}
	return current, nil
}

func (c *Guangya) pollTask(ctx context.Context, taskID string, timeout time.Duration) (string, error) {
	interval := c.cfg.PollInterval
	if interval == 0 {
		interval = time.Second
	}
	deadline := c.now().Add(timeout)
	for {
		payload, err := c.apiPost(ctx, "/nd.bizuserres.s/v1/get_task_status",
			guangyaTaskIDRequest{TaskID: taskID},
			guangyaAPIOptions{auth: true, retryAuth: true, priority: PriorityBatch})
		if err != nil {
			return "", err
		}
		status := int64(0)
		if data := payload.obj("data"); data != nil {
			if _, ok := data.get("status"); ok {
				status = data.integer("status")
			} else {
				status = payload.integer("status")
			}
		} else {
			status = payload.integer("status")
		}
		switch status {
		case 2:
			return "done", nil
		case -1, 5:
			return "failed", nil
		}
		if !c.now().Before(deadline) {
			return "timeout", nil
		}
		if err := c.sleep(ctx, interval); err != nil {
			return "", err
		}
	}
}

func (c *Guangya) waitTaskIfAny(ctx context.Context, payload jobj, action string) error {
	taskID := ""
	if data := payload.obj("data"); data != nil {
		taskID = data.str("taskId", "task_id")
	}
	if taskID == "" {
		return nil
	}
	timeout := c.cfg.TaskTimeout
	if timeout == 0 {
		timeout = 60 * time.Second
	}
	outcome, err := c.pollTask(ctx, taskID, timeout)
	if err != nil {
		return err
	}
	if outcome != "done" {
		return newError("guangya", KindUnknown, "光鸭%s任务未完成（%s，可重试）", action, outcome)
	}
	return nil
}

// MoveFile moves an entry. The target field is parentId
// (targetParentId is ignored by the API and lands in root,
// verified live in Tesee).
func (c *Guangya) MoveFile(ctx context.Context, fileID, targetParentID string) error {
	if _, err := c.EnsureToken(ctx, PriorityBatch); err != nil {
		return err
	}
	payload, err := c.apiPost(ctx, "/nd.bizuserres.s/v1/file/move_file", guangyaMoveRequest{
		FileIDs:  []string{fileID},
		ParentID: normalizeGuangyaParent(targetParentID),
	}, guangyaAPIOptions{auth: true, retryAuth: true, priority: PriorityBatch})
	if err != nil {
		return err
	}
	return c.waitTaskIfAny(ctx, payload, "移动")
}

// RenameFile renames an entry.
func (c *Guangya) RenameFile(ctx context.Context, fileID, newName string) error {
	if strings.TrimSpace(newName) == "" {
		return newError("guangya", KindInvalid, "光鸭重命名目标名为空")
	}
	if _, err := c.EnsureToken(ctx, PriorityBatch); err != nil {
		return err
	}
	payload, err := c.apiPost(ctx, "/nd.bizuserres.s/v1/file/rename", guangyaRenameRequest{
		FileID: fileID, NewName: newName,
	}, guangyaAPIOptions{auth: true, retryAuth: true, priority: PriorityBatch})
	if err != nil {
		return err
	}
	return c.waitTaskIfAny(ctx, payload, "重命名")
}

// DeleteFile deletes an entry.
func (c *Guangya) DeleteFile(ctx context.Context, fileID string) error {
	if _, err := c.EnsureToken(ctx, PriorityBatch); err != nil {
		return err
	}
	payload, err := c.apiPost(ctx, "/nd.bizuserres.s/v1/file/delete_file", guangyaFileIDsRequest{
		FileIDs: []string{fileID},
	}, guangyaAPIOptions{auth: true, retryAuth: true, priority: PriorityBatch})
	if err != nil {
		return err
	}
	return c.waitTaskIfAny(ctx, payload, "删除")
}

// ClearRecycleBin permanently empties the recycle bin
// (userres/v1/file/clear_recycle_bin; asynchronous upstream,
// takes ~1 minute to take effect).
func (c *Guangya) ClearRecycleBin(ctx context.Context) error {
	if _, err := c.EnsureToken(ctx, PriorityBatch); err != nil {
		return err
	}
	payload, err := c.apiPost(ctx, "/userres/v1/file/clear_recycle_bin",
		guangyaEmptyRequest{},
		guangyaAPIOptions{auth: true, retryAuth: true, priority: PriorityBatch})
	if err != nil {
		return err
	}
	return c.waitTaskIfAny(ctx, payload, "清空回收站")
}

var (
	guangyaLinkRe  = regexp.MustCompile(`guangyapan\.com/s/([A-Za-z0-9][A-Za-z0-9_-]*)`)
	guangyaLinkRe2 = regexp.MustCompile(`/(?:s|share|link|download)/([A-Za-z0-9][A-Za-z0-9_-]*)`)
	guangyaCodeRe  = regexp.MustCompile(`(?:提取码|访问码|密码)\s*[:：]\s*([A-Za-z0-9]{4,8})`)
	guangyaBareRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{5,}$`)
)

// ParseGuangyaLink extracts (shareID, code). shareID is
// case-sensitive.
func ParseGuangyaLink(link string) (string, string, error) {
	text := strings.TrimSpace(link)
	if text == "" {
		return "", "", newError("guangya", KindInvalid, "光鸭链接为空")
	}
	shareID, code := "", ""
	if m := guangyaLinkRe.FindStringSubmatch(text); m != nil {
		shareID = m[1]
	} else if m := guangyaLinkRe2.FindStringSubmatch(text); m != nil {
		shareID = m[1]
	}
	if u, err := url.Parse(text); err == nil {
		q := u.Query()
		for name, vals := range q {
			lname := strings.ToLower(name)
			if len(vals) == 0 || vals[0] == "" {
				continue
			}
			if shareID == "" && (lname == "shareid" || lname == "share_id" || lname == "id" || lname == "sid") {
				shareID = vals[0]
			}
			if lname == "pwd" || lname == "code" || lname == "passcode" ||
				lname == "accesscode" || lname == "access_code" {
				code = vals[0]
			}
		}
	}
	if code == "" {
		if m := guangyaCodeRe.FindStringSubmatch(text); m != nil {
			code = m[1]
		}
	}
	if shareID == "" {
		if guangyaBareRe.MatchString(text) {
			shareID = text
		} else {
			return "", "", newError("guangya", KindInvalid, "无法解析光鸭分享链接")
		}
	}
	return shareID, code, nil
}

// shareSummary: true=exists, false=explicitly gone, nil=unknown.
func (c *Guangya) shareSummary(ctx context.Context, shareID string) *bool {
	_, err := c.apiPost(ctx, "/nd.bizuserres.s/v1/get_share_summary",
		guangyaShareIDRequest{ShareID: shareID},
		guangyaAPIOptions{anonymous: true, priority: PriorityBatch})
	if err == nil {
		t := true
		return &t
	}
	if KindOf(err) == KindInvalid {
		f := false
		return &f
	}
	return nil
}

func (c *Guangya) shareAccessToken(ctx context.Context, shareID, code string) (string, error) {
	payload, err := c.apiPost(ctx, "/nd.bizuserres.s/v1/get_share_access_token",
		guangyaShareTokenRequest{ShareID: shareID, Code: code},
		guangyaAPIOptions{anonymous: true, priority: PriorityBatch})
	if err != nil {
		return "", err
	}
	if s := payload.str("data"); s != "" {
		return s, nil
	}
	if data := payload.obj("data"); data != nil {
		return data.str("accessToken", "token"), nil
	}
	return "", nil
}

// ValidateShare anonymously checks a share link.
func (c *Guangya) ValidateShare(ctx context.Context, link string) (ok, needsCode bool, message string) {
	shareID, code, err := ParseGuangyaLink(link)
	if err != nil {
		return false, false, err.Error()
	}
	exists := c.shareSummary(ctx, shareID)
	if exists != nil && !*exists && strings.Contains(shareID, "_") {
		exists = c.shareSummary(ctx, strings.SplitN(shareID, "_", 2)[0])
	}
	if exists == nil {
		return false, false, "暂时无法确认链接状态，请稍后重试"
	}
	if !*exists {
		return false, false, "分享不存在或已失效"
	}
	token, err := c.shareAccessToken(ctx, shareID, code)
	if err != nil {
		if KindOf(err) == KindNetwork || KindOf(err) == KindThrottle || KindOf(err) == KindUnknown {
			return false, false, "暂时无法确认链接状态：" + err.Error()
		}
		token = ""
	}
	if token != "" {
		return true, false, "链接有效"
	}
	if code != "" {
		return false, false, "提取码错误"
	}
	return false, true, "该分享需要提取码"
}

// ListShareFiles lists share contents (pageSize 50, max 50 pages).
func (c *Guangya) ListShareFiles(ctx context.Context, accessToken, parentID string) ([]Entry, error) {
	var entries []Entry
	for page := 1; page <= guangyaSharePagesMax; page++ {
		payload, err := c.apiPost(ctx, "/nd.bizuserres.s/v1/get_share_page_files_list", guangyaShareListRequest{
			AccessToken: accessToken, ParentID: parentID,
			Page: page, PageSize: guangyaSharePageMax, OrderBy: 0, SortType: 0,
		}, guangyaAPIOptions{anonymous: true, priority: PriorityBatch})
		if err != nil {
			return nil, err
		}
		items := guangyaExtractList(payload)
		for _, item := range items {
			entries = append(entries, guangyaEntryShare(item, parentID))
		}
		total := 0
		if data := payload.obj("data"); data != nil {
			total = int(data.integer("total"))
		}
		if len(items) < guangyaSharePageMax || (total > 0 && len(entries) >= total) {
			break
		}
	}
	return entries, nil
}

// TransferShare transfers a share into targetDir (default
// 来自：分享): snapshot -> restore_share -> diff-verify landed
// (restore_share returns no new file ids).
func (c *Guangya) TransferShare(ctx context.Context, link, targetDir string) (TransferResult, error) {
	shareID, code, err := ParseGuangyaLink(link)
	if err != nil {
		return TransferResult{}, err
	}
	if _, err := c.EnsureToken(ctx, PriorityBatch); err != nil {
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
	shareFiles, err := c.ListShareFiles(ctx, accessToken, "")
	if err != nil {
		return TransferResult{}, err
	}
	var fileIDs, expectedNames []string
	shareByName := map[string]Entry{}
	for _, e := range shareFiles {
		if e.ID != "" {
			fileIDs = append(fileIDs, e.ID)
		}
		if e.Name != "" {
			expectedNames = append(expectedNames, e.Name)
			shareByName[e.Name] = e
		}
	}
	if len(fileIDs) == 0 {
		return TransferResult{}, newError("guangya", KindInvalid, "光鸭分享内没有可转存的文件")
	}
	// Exists means same name AND (when both sizes are known)
	// same size: a same-name different-size file is a different
	// version and must not suppress the transfer. Already-present
	// entries are filtered OUT of the restore request (like the
	// 115 paths): re-restoring them duplicates files in the
	// target dir on every retry.
	var alreadyNames, pendingIDs []string
	for _, e := range shareFiles {
		have, ok := snapshotByName[e.Name]
		exists := e.Name != "" && ok &&
			!(have.Size > 0 && e.Size > 0 && have.Size != e.Size)
		if exists {
			alreadyNames = append(alreadyNames, e.Name)
		} else if e.ID != "" {
			pendingIDs = append(pendingIDs, e.ID)
		}
	}
	if len(pendingIDs) == 0 {
		return TransferResult{OK: true, Status: "exists", Detail: "目标目录已有同名文件，跳过转存",
			TargetDir: targetText, LandedNames: expectedNames,
			ExpectedNames: expectedNames}, nil
	}
	pending := func(detail string, landed []string) TransferResult {
		return TransferResult{OK: false, Status: "pending", Detail: detail,
			TargetDir: targetText, LandedNames: landed,
			ExpectedNames: expectedNames}
	}
	payload, err := c.apiPost(ctx, "/nd.bizuserres.s/v1/restore_share", guangyaRestoreShareRequest{
		AccessToken: accessToken, FileIDs: pendingIDs, ParentID: targetID,
	}, guangyaAPIOptions{auth: true, retryAuth: true, priority: PriorityBatch})
	if err != nil {
		if transferUncertain(err) {
			return pending("光鸭转存请求异常、结果不确定，落地确认中，请勿重复转存："+err.Error(), alreadyNames), nil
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
			// restore_share was accepted; a poll failure says
			// nothing about landing.
			return pending("光鸭已受理转存，任务状态查询异常，落地确认中，请勿重复转存："+err.Error(), alreadyNames), nil
		}
		if taskState == "failed" {
			return TransferResult{}, newError("guangya", KindUnknown, "光鸭转存任务失败（可重试）")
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
	alreadySet := map[string]bool{}
	for _, n := range alreadyNames {
		alreadySet[n] = true
	}
	var landed []string
	for attempt := 0; attempt < diffRetries; attempt++ {
		current, err := c.ListDir(ctx, targetID, PriorityBatch)
		if err != nil {
			return pending("光鸭已受理转存，目标目录列举异常，落地确认中，请勿重复转存："+err.Error(),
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
		for _, n := range expectedNames {
			if newNames[n] || (alreadySet[n] && presentNames[n]) {
				landed = append(landed, n)
			}
		}
		if len(expectedNames) > 0 && len(landed) == len(expectedNames) {
			return TransferResult{OK: true, Status: "ok", Detail: "转存成功",
				TargetDir: targetText, LandedNames: landed,
				ExpectedNames: expectedNames}, nil
		}
		if attempt < diffRetries-1 {
			if err := c.sleep(ctx, diffInterval); err != nil {
				return pending("光鸭已受理转存，落地确认中断，请勿重复转存", landed), nil
			}
		}
	}
	// Accepted upstream but not (fully) visible: pending for the
	// reconciler, never failed — failed would invite a whole-pack
	// re-transfer (A-round: four paths share pending semantics).
	if len(landed) > 0 {
		return pending(fmt.Sprintf("光鸭已受理转存，部分文件已落盘（%d/%d），其余落地确认中，请勿重复转存",
			len(landed), len(expectedNames)), landed), nil
	}
	if taskState == "timeout" {
		return pending("光鸭转存任务超时、尚未确认落盘，落地确认中，请勿重复转存", alreadyNames), nil
	}
	return pending("光鸭已受理转存，文件尚未在目标目录出现，落地确认中，请勿重复转存", alreadyNames), nil
}

// CloudAddResult is a cloud-add (offline) task creation result.
// Status is "created" with OK=true: task creation success is the
// success signal (landing is verified by archive polling); a
// bare non-ok status would make engines retry and duplicate tasks.
type CloudAddResult struct {
	OK        bool
	Status    string // "created"
	TaskID    string
	Name      string
	TargetDir string
	URL       string
	Message   string
}

// CloudAdd adds a magnet/ed2k/http URL as a cloud task landing in
// targetDir (default 来自：云添加).
func (c *Guangya) CloudAdd(ctx context.Context, rawURL, targetDir string) (CloudAddResult, error) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return CloudAddResult{}, newError("guangya", KindInvalid, "云添加链接为空")
	}
	if _, err := c.EnsureToken(ctx, PriorityBatch); err != nil {
		return CloudAddResult{}, err
	}
	targetText := strings.TrimSpace(targetDir)
	if targetText == "" {
		targetText = "来自：云添加"
	}
	var targetID string
	if isAllDigits(targetText) && len(targetText) >= 10 {
		targetID = targetText
	} else {
		entry, err := c.EnsureDir(ctx, targetText, "")
		if err != nil {
			return CloudAddResult{}, err
		}
		targetID = entry.ID
	}
	taskURL := rawURL
	resolvedName := ""
	if strings.HasPrefix(strings.ToLower(rawURL), "http://") ||
		strings.HasPrefix(strings.ToLower(rawURL), "https://") {
		payload, err := c.apiPost(ctx, "/cloudcollection/v1/resolve_res",
			guangyaResolveRequest{URL: rawURL},
			guangyaAPIOptions{auth: true, retryAuth: true, priority: PriorityBatch})
		if err != nil {
			return CloudAddResult{}, err
		}
		data := payload.obj("data")
		if data != nil {
			info := data.obj("urlResInfo")
			if info != nil {
				taskURL = firstNonEmpty(info.str("url"), data.str("url"), rawURL)
				resolvedName = info.str("fileName", "name")
			} else {
				taskURL = firstNonEmpty(data.str("url"), rawURL)
			}
		}
	}
	body := guangyaCreateTaskRequest{URL: taskURL, ParentID: targetID,
		NewName: resolvedName}
	payload, err := c.apiPost(ctx, "/cloudcollection/v1/create_task", body,
		guangyaAPIOptions{auth: true, retryAuth: true, priority: PriorityBatch})
	if err != nil {
		return CloudAddResult{}, err
	}
	taskID := ""
	if data := payload.obj("data"); data != nil {
		taskID = data.str("taskId", "task_id", "id")
	}
	return CloudAddResult{OK: true, Status: "created", TaskID: taskID,
		Name: resolvedName, TargetDir: targetText, URL: rawURL,
		Message: "云添加任务已创建"}, nil
}

// Status probes account state (assets, falling back to a file-list
// probe).
func (c *Guangya) Status(ctx context.Context) AccountStatus {
	if !c.Configured() {
		return AccountStatus{Configured: false, Message: "光鸭未登录", NeedsLogin: true}
	}
	if _, err := c.EnsureToken(ctx, PriorityBatch); err != nil {
		return AccountStatus{Configured: true, Message: "光鸭登录已失效：" + err.Error(),
			NeedsLogin: KindOf(err) == KindAuth || KindOf(err) == KindNotConfigured}
	}
	payload, err := c.apiPost(ctx, "/assets/v1/get_assets", guangyaEmptyRequest{},
		guangyaAPIOptions{auth: true, retryAuth: true, priority: PriorityBatch})
	if err == nil {
		data := payload.obj("data")
		var total, used int64
		if data != nil {
			total = data.integer("totalSpaceSize")
			used = data.integer("usedSpaceSize")
		}
		msg := "光鸭已登录"
		if total > 0 {
			msg += fmt.Sprintf("，已用 %.1fGB / %.1fGB",
				float64(used)/float64(1<<30), float64(total)/float64(1<<30))
		}
		return AccountStatus{OK: true, Configured: true, Message: msg, UsedBytes: used, TotalBytes: total}
	}
	if KindOf(err) == KindAuth {
		return AccountStatus{Configured: true, Message: "光鸭登录已失效：" + err.Error(), NeedsLogin: true}
	}
	if _, err2 := c.apiPost(ctx, "/userres/v1/file/get_file_list", guangyaListRequest{
		ParentID: "", Page: 0, PageSize: 1, OrderBy: 3, SortType: 1,
		ClientID: guangyaClientID,
	}, guangyaAPIOptions{auth: true, retryAuth: true, priority: PriorityBatch}); err2 == nil {
		return AccountStatus{OK: true, Configured: true, Message: "光鸭已登录（容量接口暂不可用）"}
	} else {
		return AccountStatus{Configured: true, Message: "光鸭状态异常：" + err2.Error(),
			NeedsLogin: KindOf(err2) == KindAuth, NeedsManual: KindOf(err2) == KindManual}
	}
}

// RawPostDebug is a temporary operator-debug helper (2026-12-21
// 动漫目录异常排查): POST an arbitrary JSON body and return the
// raw response object as JSON. Remove after the incident.
func (c *Guangya) RawPostDebug(ctx context.Context, path string, body map[string]any) (string, error) {
	if _, err := c.EnsureToken(ctx, PriorityBatch); err != nil {
		return "", err
	}
	payload, err := c.apiPost(ctx, path, body, guangyaAPIOptions{auth: true, retryAuth: true, priority: PriorityBatch})
	if err != nil {
		return "", err
	}
	b, _ := json.Marshal(payload)
	return string(b), nil
}
