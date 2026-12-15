//go:build !drives_readonly

package drives

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// EnsureDir locates or creates a (possibly nested) directory via
// upload_request type=1, re-listing to confirm the new id.
func (c *P123) EnsureDir(ctx context.Context, name, parentID string) (Entry, error) {
	if err := c.ensureAuth(ctx, true); err != nil {
		return Entry{}, err
	}
	segments := splitCloudPath(name)
	current := parseIntOr(parentID, 0)
	currentEntry := Entry{ID: strconv.FormatInt(current, 10), IsDir: true}
	for _, seg := range segments {
		found, _, err := c.findEntry(ctx, strconv.FormatInt(current, 10), seg)
		if err != nil {
			return Entry{}, err
		}
		if found != nil && !found.IsDir {
			found = nil
		}
		if found != nil {
			currentEntry = *found
			current = parseIntOr(found.ID, current)
			continue
		}
		payload, err := c.request(ctx, http.MethodPost, "/file/upload_request", nil, p123UploadRequest{
			DriveID: 0, Etag: "", FileName: seg, ParentFileID: current,
			Size: 0, Type: 1, Duplicate: 0,
		})
		if err != nil {
			return Entry{}, err
		}
		var newID int64
		if data := payload.obj("data"); data != nil {
			newID = data.integer("FileId", "fileId", "DirID", "dirId", "id")
		}
		c.clearPathCache()
		if newID != 0 {
			currentEntry = Entry{ID: strconv.FormatInt(newID, 10), Name: seg,
				IsDir: true, ParentID: strconv.FormatInt(current, 10)}
			current = newID
			continue
		}
		found, _, err = c.findEntry(ctx, strconv.FormatInt(current, 10), seg)
		if err != nil {
			return Entry{}, err
		}
		if found != nil && !found.IsDir {
			found = nil
		}
		if found == nil {
			return Entry{}, newError("123", KindUnknown, "123 目录「%s」创建后未能确认（可重试）", seg)
		}
		currentEntry = *found
		current = parseIntOr(found.ID, current)
	}
	return currentEntry, nil
}

var (
	p123LinkRe = regexp.MustCompile(`/s/([A-Za-z0-9][A-Za-z0-9_-]*)`)
	p123CodeRe = regexp.MustCompile(`(?:提取码|访问码|密码)\s*[:：]\s*([A-Za-z0-9]{4,8})`)
)

// Parse123Link extracts (shareKey, code).
func Parse123Link(link string) (string, string, error) {
	text := strings.TrimSpace(link)
	if text == "" {
		return "", "", newError("123", KindInvalid, "123 链接为空")
	}
	shareKey, code := "", ""
	if m := p123LinkRe.FindStringSubmatch(text); m != nil {
		shareKey = m[1]
	}
	if u, err := url.Parse(text); err == nil {
		q := u.Query()
		for _, name := range []string{"pwd", "code", "passcode", "accesscode", "share_pwd"} {
			if v := q.Get(name); v != "" {
				code = v
			}
		}
	}
	if code == "" {
		if m := p123CodeRe.FindStringSubmatch(text); m != nil {
			code = m[1]
		}
	}
	if shareKey == "" {
		return "", "", newError("123", KindInvalid, "无法解析 123 分享链接")
	}
	return shareKey, code, nil
}

// ListShare lists one level of a share (limit 100/page, Next==-1
// stops). Page-cap truncation is an explicit error, never a
// silent partial share listing.
func (c *P123) ListShare(ctx context.Context, shareKey, code, parentID string) ([]Entry, error) {
	parent := parseIntOr(parentID, 0)
	var entries []Entry
	for page := 1; page <= p123ListPagesMax; page++ {
		params := url.Values{
			"shareKey": {shareKey}, "limit": {strconv.Itoa(p123ListLimit)},
			"next": {"0"}, "Page": {strconv.Itoa(page)},
			"parentFileId": {strconv.FormatInt(parent, 10)},
			"orderBy":      {"file_name"}, "orderDirection": {"asc"}, "event": {"homeListFile"},
		}
		if code != "" {
			params.Set("SharePwd", code)
		}
		payload, err := c.request(ctx, http.MethodGet, "/share/get", params, nil)
		if err != nil {
			return nil, err
		}
		data := payload.obj("data")
		var infoList []jobj
		next := "-1"
		if data != nil {
			infoList = data.list("InfoList")
			if _, ok := data.get("Next"); ok {
				next = data.str("Next")
			}
		}
		for _, item := range infoList {
			entries = append(entries, p123Entry(item, strconv.FormatInt(parent, 10)))
		}
		if len(infoList) == 0 || next == "-1" {
			return entries, nil
		}
	}
	return nil, newError("123", KindUnknown,
		"123 分享条目过多，超过分页上限，无法确认完整列表")
}

type p123Walked struct {
	entry     Entry
	relParent string
}

func (c *P123) walkShare(ctx context.Context, shareKey, code string, parentID int64, relParent string) ([]p123Walked, error) {
	var out []p123Walked
	entries, err := c.ListShare(ctx, shareKey, code, strconv.FormatInt(parentID, 10))
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		out = append(out, p123Walked{entry, relParent})
		if entry.IsDir {
			childRel := entry.Name
			if relParent != "" {
				childRel = relParent + "/" + entry.Name
			}
			children, err := c.walkShare(ctx, shareKey, code, parseIntOr(entry.ID, 0), childRel)
			if err != nil {
				return nil, err
			}
			out = append(out, children...)
		}
	}
	return out, nil
}

// instantTransfer materializes a file by etag (upload_request).
func (c *P123) instantTransfer(ctx context.Context, entry Entry, targetID int64) bool {
	if entry.Etag == "" {
		return false
	}
	payload, err := c.request(ctx, http.MethodPost, "/file/upload_request", nil, p123UploadRequest{
		DriveID: 0, Etag: entry.Etag, FileName: entry.Name,
		ParentFileID: targetID, Size: entry.Size, Type: 0, Duplicate: 0,
	})
	if err != nil {
		return false
	}
	if data := payload.obj("data"); data != nil {
		if strings.EqualFold(data.str("Reuse", "reuse"), "true") {
			return true
		}
	}
	return payload.integer("code") == 0
}

// TransferShare transfers a share into targetDir (default
// 来自：分享): recursive enumerate -> mirror folders ->
// file/copy/async (snake_case file_list, per-entry
// parent_file_id) -> verify by name+size, with etag instant
// transfer as fallback for failed copy chunks.
func (c *P123) TransferShare(ctx context.Context, link, targetDir string) (TransferResult, error) {
	shareKey, code, err := Parse123Link(link)
	if err != nil {
		return TransferResult{}, err
	}
	if err := c.ensureAuth(ctx, true); err != nil {
		return TransferResult{}, err
	}
	walked, err := c.walkShare(ctx, shareKey, code, 0, "")
	if err != nil {
		return TransferResult{}, err
	}
	var files []p123Walked
	for _, w := range walked {
		if !w.entry.IsDir {
			files = append(files, w)
		}
	}
	if len(files) == 0 {
		return TransferResult{}, newError("123", KindInvalid, "123 分享内没有可转存的文件")
	}
	targetText := strings.TrimSpace(targetDir)
	if targetText == "" {
		targetText = "来自：分享"
	}
	var targetRootID int64
	if isAllDigits(targetText) {
		targetRootID = parseIntOr(targetText, 0)
	} else {
		entry, err := c.EnsureDir(ctx, targetText, "0")
		if err != nil {
			return TransferResult{}, err
		}
		targetRootID = parseIntOr(entry.ID, 0)
	}
	folderIDs := map[string]int64{"": targetRootID}
	for _, w := range walked {
		if !w.entry.IsDir {
			continue
		}
		childRel := w.entry.Name
		if w.relParent != "" {
			childRel = w.relParent + "/" + w.entry.Name
		}
		if _, ok := folderIDs[childRel]; ok {
			continue
		}
		parentTarget, ok := folderIDs[w.relParent]
		if !ok {
			parentTarget = targetRootID
		}
		created, err := c.EnsureDir(ctx, w.entry.Name, strconv.FormatInt(parentTarget, 10))
		if err != nil {
			return TransferResult{}, err
		}
		folderIDs[childRel] = parseIntOr(created.ID, parentTarget)
	}

	listings := map[int64][]Entry{}
	listing := func(folderID int64) ([]Entry, error) {
		if items, ok := listings[folderID]; ok {
			return items, nil
		}
		items, err := c.ListDir(ctx, strconv.FormatInt(folderID, 10))
		if err != nil {
			return nil, err
		}
		listings[folderID] = items
		return items, nil
	}

	type pendingItem struct {
		entry    Entry
		folderID int64
	}
	var pending, expected []pendingItem
	for _, w := range files {
		folderID, ok := folderIDs[w.relParent]
		if !ok {
			folderID = targetRootID
		}
		expected = append(expected, pendingItem{w.entry, folderID})
		existing, err := listing(folderID)
		if err != nil {
			return TransferResult{}, err
		}
		found := false
		for _, e := range existing {
			if e.Name == w.entry.Name && e.Size == w.entry.Size {
				found = true
				break
			}
		}
		if !found {
			pending = append(pending, pendingItem{w.entry, folderID})
		}
	}
	expectedNames := make([]string, len(expected))
	for i, e := range expected {
		expectedNames[i] = e.entry.Name
	}
	if len(pending) == 0 {
		return TransferResult{OK: true, Status: "exists", Detail: "目标目录已有同名文件，跳过转存",
			TargetDir: targetText, LandedNames: expectedNames}, nil
	}

	byFolder := map[int64][]Entry{}
	var folderOrder []int64
	for _, p := range pending {
		if _, ok := byFolder[p.folderID]; !ok {
			folderOrder = append(folderOrder, p.folderID)
		}
		byFolder[p.folderID] = append(byFolder[p.folderID], p.entry)
	}
	var failed []pendingItem
	for _, folderID := range folderOrder {
		group := byFolder[folderID]
		for start := 0; start < len(group); start += 50 {
			end := start + 50
			if end > len(group) {
				end = len(group)
			}
			chunk := group[start:end]
			fileList := make([]p123CopyFile, len(chunk))
			for i, entry := range chunk {
				fileList[i] = p123CopyFile{
					DriveID:      0,
					FileID:       parseIntOr(entry.ID, 0),
					FileName:     entry.Name,
					Etag:         entry.Etag,
					ParentFileID: folderID,
				}
			}
			payload := p123CopyRequest{
				ShareKey:     shareKey,
				CurrentLevel: 1,
				Event:        "transfer",
				FileList:     fileList,
				SharePwd:     code,
			}
			if _, err := c.request(ctx, http.MethodPost, "/file/copy/async", nil, payload); err != nil {
				switch KindOf(err) {
				case KindAuth, KindThrottle, KindManual:
					return TransferResult{}, err
				}
				for _, entry := range chunk {
					failed = append(failed, pendingItem{entry, folderID})
				}
			}
		}
	}
	for _, f := range failed {
		c.instantTransfer(ctx, f.entry, f.folderID)
	}

	delay := c.cfg.VerifyDelay
	if delay == 0 {
		delay = time.Second
	}
	var landed []string
	for attempt := 0; attempt < 3; attempt++ {
		listings = map[int64][]Entry{}
		landed = landed[:0]
		for _, e := range expected {
			existing, err := listing(e.folderID)
			if err != nil {
				return TransferResult{}, err
			}
			for _, item := range existing {
				if item.Name == e.entry.Name && item.Size == e.entry.Size {
					landed = append(landed, e.entry.Name)
					break
				}
			}
		}
		if len(landed) == len(expected) {
			c.clearPathCache()
			return TransferResult{OK: true, Status: "ok", Detail: "转存成功",
				TargetDir: targetText, LandedNames: landed}, nil
		}
		if attempt < 2 {
			if err := c.sleep(ctx, delay); err != nil {
				return TransferResult{}, err
			}
		}
	}
	if len(landed) > 0 {
		return TransferResult{OK: false, Status: "failed",
			Detail:      fmt.Sprintf("部分文件已落盘（%d/%d）", len(landed), len(expected)),
			TargetDir:   targetText,
			LandedNames: landed}, nil
	}
	return TransferResult{}, newError("123", KindUnknown, "123 转存后未在目标目录确认到文件（可重试）")
}

// Status probes account state via user/info.
func (c *P123) Status(ctx context.Context) AccountStatus {
	if !c.Configured() {
		return AccountStatus{Configured: false, Message: "123 未登录", NeedsLogin: true}
	}
	payload, err := c.request(ctx, http.MethodGet, "/user/info", nil, nil)
	if err != nil {
		return AccountStatus{Configured: true, Message: "123 状态异常：" + err.Error(),
			NeedsLogin: KindOf(err) == KindAuth, NeedsManual: KindOf(err) == KindManual}
	}
	c.mu.Lock()
	c.probeAt = c.now()
	c.mu.Unlock()
	msg := "123 已登录"
	if data := payload.obj("data"); data != nil {
		if nickname := data.str("Nickname", "nickname", "NickName", "username"); nickname != "" {
			msg += "（" + nickname + "）"
		}
	}
	return AccountStatus{OK: true, Configured: true, Message: msg}
}
