package archiveexec

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/cpx8906115/Tesee/core/drives"
	"github.com/cpx8906115/Tesee/core/playback"
)

// cloudDrive is the executor's cloud surface: list, ensure/resolve
// directories by API path, move/rename/delete entries, and (115)
// rapid-upload a local file. Tests inject an in-memory mock; the
// adapters below wrap internal/drives. All listing/write calls use
// batch priority so playback keeps its lane.
type cloudDrive interface {
	// RootID is the drive's root directory id ("0" for 115, ""
	// for 光鸭）.
	RootID() string
	ListDir(ctx context.Context, dirID string) ([]drives.Entry, error)
	// EnsureDirPath locates or creates an API directory path
	// ("" = root) and returns its id.
	EnsureDirPath(ctx context.Context, apiPath string) (string, error)
	// EnsureDirUnder locates or creates relPath below an
	// existing directory id.
	EnsureDirUnder(ctx context.Context, parentID, relPath string) (string, error)
	// ResolveDirPath locates an API directory path without
	// creating anything; a missing segment is an error (the
	// watch/base directory must already exist).
	ResolveDirPath(ctx context.Context, apiPath string) (string, error)
	Move(ctx context.Context, fileID, targetDirID string) error
	Rename(ctx context.Context, fileID, newName string) error
	Delete(ctx context.Context, fileID string) error
	// Upload rapid-uploads/uploads a local file into dirID under
	// name. Only 115 supports it; 光鸭 returns an error.
	Upload(ctx context.Context, localPath, dirID, name string, size int64) error
}

// driveFor returns the (possibly mocked) drive for a kind,
// building the real client from settings secrets on first use.
// A missing login is an error, never a silent skip: the monitor
// surfaces it as a failed run instead of pretending to archive.
func (c *config) driveFor(kind string) (cloudDrive, error) {
	if c.drives != nil {
		if d, ok := c.drives[kind]; ok {
			return d, nil
		}
	}
	var minInterval time.Duration
	if c.settings != nil {
		raw, _ := c.settings.Get(context.Background(), "drive_min_interval_sec", "")
		minInterval = drives.ParseMinInterval(raw)
	}
	switch kind {
	case DriveP115:
		if c.p115Cookie == "" {
			return nil, fmt.Errorf("115 未登录（p115_cookie 未配置）")
		}
		return p115Drive{client: drives.NewP115(drives.P115Config{
			Config:    drives.Config{MinInterval: minInterval},
			Cookie:    c.p115Cookie,
			PathCache: playback.NewPathCacheStore(c.pool, c.log()),
		})}, nil
	case DriveGuangya:
		if c.gyAccess == "" && c.gyRefresh == "" {
			return nil, fmt.Errorf("光鸭未登录（guangya token 未配置）")
		}
		settings := c.settings
		return guangyaDrive{client: drives.NewGuangya(drives.GuangyaConfig{
			Config:      drives.Config{MinInterval: minInterval},
			AccessToken: c.gyAccess, RefreshToken: c.gyRefresh,
			PathCache: playback.NewPathCacheStore(c.pool, c.log()),
			// Post-cutover Tesea owns this session: persist
			// rotated tokens so the next run/restart does not
			// present a dead refresh token.
			OnTokens: func(access, refresh string, _ int64) {
				ctx, cancel := context.WithTimeout(
					context.Background(), 10*time.Second)
				defer cancel()
				if access != "" {
					_ = settings.SetSecret(ctx, "guangya_access_token", access)
				}
				if refresh != "" {
					_ = settings.SetSecret(ctx, "guangya_refresh_token", refresh)
				}
			},
		})}, nil
	}
	return nil, fmt.Errorf("未知网盘类型 %q", kind)
}

// --- 115 adapter -----------------------------------------------------

type p115Drive struct{ client *drives.P115 }

func (d p115Drive) RootID() string { return "0" }

func (d p115Drive) ListDir(ctx context.Context, dirID string) ([]drives.Entry, error) {
	return d.client.ListDir(ctx, dirID, drives.PriorityBatch)
}

func (d p115Drive) EnsureDirPath(ctx context.Context, apiPath string) (string, error) {
	return d.client.EnsureDirPath(ctx, apiPath)
}

func (d p115Drive) EnsureDirUnder(ctx context.Context, parentID, relPath string) (string, error) {
	current := parentID
	if current == "" {
		current = "0"
	}
	for _, seg := range splitSegs(relPath) {
		entries, err := d.ListDir(ctx, current)
		if err != nil {
			return "", err
		}
		found := ""
		for _, e := range entries {
			if e.IsDir && e.Name == seg {
				found = e.ID
				break
			}
		}
		if found == "" {
			found, err = d.client.Mkdir(ctx, current, seg)
			if err != nil {
				return "", err
			}
		}
		current = found
	}
	return current, nil
}

func (d p115Drive) ResolveDirPath(ctx context.Context, apiPath string) (string, error) {
	return d.client.GetDirIDPath(ctx, apiPath)
}

func (d p115Drive) Move(ctx context.Context, fileID, targetDirID string) error {
	return d.client.MoveFiles(ctx, []string{fileID}, targetDirID)
}

func (d p115Drive) Rename(ctx context.Context, fileID, newName string) error {
	return d.client.RenameFile(ctx, fileID, newName)
}

func (d p115Drive) Delete(ctx context.Context, fileID string) error {
	return d.client.DeleteItems(ctx, []string{fileID})
}

func (d p115Drive) Upload(ctx context.Context, localPath, dirID, name string, _ int64) error {
	// Rapid-upload when the hash is known to 115, OSS upload on a
	// miss (Tesee upload_file semantics). Landing is verified by
	// the caller listing the target directory.
	_, err := d.client.UploadFile(ctx, localPath, dirID,
		drives.UploadOptions{Filename: name})
	return err
}

// --- 光鸭 adapter ----------------------------------------------------

type guangyaDrive struct{ client *drives.Guangya }

func (d guangyaDrive) RootID() string { return "" }

func (d guangyaDrive) ListDir(ctx context.Context, dirID string) ([]drives.Entry, error) {
	return d.client.ListDir(ctx, dirID, drives.PriorityBatch)
}

func (d guangyaDrive) EnsureDirPath(ctx context.Context, apiPath string) (string, error) {
	// EnsureDir walks/creates each segment under the parent; the
	// API base segment is part of apiPath and is located (not
	// created) by the caller when it must pre-exist — see
	// ensureTargetDir, which resolves the base first.
	entry, err := d.client.EnsureDir(ctx, apiPath, "")
	if err != nil {
		return "", err
	}
	return entry.ID, nil
}

func (d guangyaDrive) EnsureDirUnder(ctx context.Context, parentID, relPath string) (string, error) {
	entry, err := d.client.EnsureDir(ctx, relPath, parentID)
	if err != nil {
		return "", err
	}
	return entry.ID, nil
}

func (d guangyaDrive) ResolveDirPath(ctx context.Context, apiPath string) (string, error) {
	current := ""
	for _, seg := range splitSegs(apiPath) {
		entries, err := d.ListDir(ctx, current)
		if err != nil {
			return "", err
		}
		found := ""
		for _, e := range entries {
			if e.IsDir && e.Name == seg {
				found = e.ID
				break
			}
		}
		if found == "" {
			return "", &drives.Error{Kind: drives.KindNotFound,
				Provider: "guangya",
				Message:  fmt.Sprintf("光鸭目录「%s」不存在（路径 %s）", seg, apiPath)}
		}
		current = found
	}
	return current, nil
}

func (d guangyaDrive) Move(ctx context.Context, fileID, targetDirID string) error {
	// parentId field inside the client (targetParentId is ignored
	// by the API and would land the file in root).
	return d.client.MoveFile(ctx, fileID, targetDirID)
}

func (d guangyaDrive) Rename(ctx context.Context, fileID, newName string) error {
	return d.client.RenameFile(ctx, fileID, newName)
}

func (d guangyaDrive) Delete(ctx context.Context, fileID string) error {
	return d.client.DeleteFile(ctx, fileID)
}

func (d guangyaDrive) Upload(_ context.Context, _, _, _ string, _ int64) error {
	return fmt.Errorf("光鸭无小文件/秒传上传接口，不支持 qB 先上云")
}

// ensureTargetDir ensures the target API directory exists. For
// 光鸭 the API base (e.g. media/) must pre-exist — Tesee resolves
// the base first and only creates below it, so a typo'd base can
// never silently create a parallel media tree. For 115 the whole
// path is ensured (媒体/ is created on demand in Tesee too).
func ensureTargetDir(ctx context.Context, c *config, kind, base string,
	drv cloudDrive, targetAPIPath string) (string, error) {
	if kind == DriveGuangya {
		if base != "" {
			baseID, err := drv.ResolveDirPath(ctx, base)
			if err != nil {
				return "", fmt.Errorf("光鸭 API 基底「%s」定位失败: %w", base, err)
			}
			rest := strings.TrimPrefix(targetAPIPath, base)
			rest = strings.Trim(rest, "/")
			if rest == "" {
				return baseID, nil
			}
			// Ensure below the resolved base via a path walk
			// that creates missing segments.
			return drv.EnsureDirUnder(ctx, baseID, rest)
		}
	}
	return drv.EnsureDirPath(ctx, targetAPIPath)
}
