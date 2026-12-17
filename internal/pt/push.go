package pt

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/cpx8906115/Tesee/internal/archive"
	"github.com/cpx8906115/Tesee/internal/store"
)

// QBAdder is the qBittorrent add surface Push needs.
// archive.QBClient satisfies it modulo the 409 sentinel, which
// QBAdapter / SettingsQBAdder translate to ErrAlreadyPushed.
type QBAdder interface {
	AddTorrentURL(ctx context.Context, torrentURL, category string) error
	AddTorrentFile(ctx context.Context, filename string, data []byte, category string) error
}

// DownloadTorrent fetches a .torrent from a site with its cookie,
// validating the bencode header so an error page is never pushed
// to qB as a torrent (Tesee口径).
func (s *Service) DownloadTorrent(ctx context.Context, site Site, torrentID string) ([]byte, error) {
	status, data, err := s.siteRequest(ctx, site, http.MethodGet,
		"download.php?id="+url.QueryEscape(torrentID), nil)
	if err != nil {
		return nil, err
	}
	if status >= 400 {
		return nil, fmt.Errorf("种子下载返回 HTTP %d", status)
	}
	if len(data) == 0 || data[0] != 'd' || !bytes.Contains(data[:min(len(data), 4096)], []byte("info")) {
		return nil, errors.New("站点返回的不是种子文件（可能触发下载限制或登录态失效）")
	}
	return data, nil
}

// PushRequest describes one torrent to push. Resolution order:
// FileData → Site+TorrentID (download .torrent with the site
// cookie, then add as file — download.php needs the cookie, so qB
// fetching the URL itself would fail auth) → DownloadURL (qB
// fetches it; for public/magnet-style URLs).
type PushRequest struct {
	Site        *Site
	TorrentID   string
	DownloadURL string
	Title       string
	FileName    string
	FileData    []byte
	Category    string // default archive.TeseeCategory ("tesee")
}

// PushResult reports the outcome; Status is "pushed" or "already"
// (qB already had it — success, not an error).
type PushResult struct {
	Status   string `json:"status"`
	Category string `json:"category"`
	Title    string `json:"title,omitempty"`
}

// Push sends one torrent to qBittorrent. enabled is the caller-side
// write gate (cloud_write_enabled); when false it returns
// ErrWriteDisabled before any network or qB traffic.
func (s *Service) Push(ctx context.Context, enabled bool, req PushRequest) (PushResult, error) {
	if !s.Enabled(ctx) {
		return PushResult{}, ErrDisabled
	}
	if !enabled {
		return PushResult{}, ErrWriteDisabled
	}
	if s.QB == nil {
		return PushResult{}, errors.New("pt: qBittorrent 未配置")
	}
	category := strings.TrimSpace(req.Category)
	if category == "" {
		category = archive.TeseeCategory
	}
	res := PushResult{Status: "pushed", Category: category, Title: req.Title}
	var err error
	switch {
	case len(req.FileData) > 0:
		name := req.FileName
		if name == "" {
			name = "pt.torrent"
		}
		err = s.QB.AddTorrentFile(ctx, name, req.FileData, category)
	case req.Site != nil && req.TorrentID != "":
		var data []byte
		data, err = s.DownloadTorrent(ctx, *req.Site, req.TorrentID)
		if err == nil {
			err = s.QB.AddTorrentFile(ctx,
				fmt.Sprintf("pt-%d-%s.torrent", req.Site.ID, req.TorrentID),
				data, category)
		}
	case req.DownloadURL != "":
		err = s.QB.AddTorrentURL(ctx, req.DownloadURL, category)
	default:
		return PushResult{}, errors.New("pt: 推送缺少种子（文件/站点+种子 id/下载链接）")
	}
	if errors.Is(err, ErrAlreadyPushed) {
		res.Status = "already"
		return res, nil
	}
	if err != nil {
		return PushResult{}, err
	}
	return res, nil
}

// QBAdapter adapts an archive.QBClient to QBAdder, translating
// archive.ErrTorrentExists (HTTP 409) to ErrAlreadyPushed. The
// add/login/multipart mechanics live in archive.QBClient — one
// qBittorrent client implementation, not two.
type QBAdapter struct {
	QB *archive.QBClient
	// HTTPClient may be injected (tests); nil uses the QBClient's
	// own cookie-jar client.
	HTTPClient *http.Client

	mu     sync.Mutex
	client *archive.QBClient
}

func (a *QBAdapter) qbClient() *archive.QBClient {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.client == nil {
		if a.QB == nil {
			return &archive.QBClient{}
		}
		a.client = &archive.QBClient{
			BaseURL: a.QB.BaseURL, Username: a.QB.Username,
			Password: a.QB.Password, HTTPClient: a.HTTPClient,
		}
	}
	return a.client
}

func translateQBErr(err error) error {
	if errors.Is(err, archive.ErrTorrentExists) {
		return ErrAlreadyPushed
	}
	return err
}

// AddTorrentURL adds a torrent by URL/magnet under category.
func (a *QBAdapter) AddTorrentURL(ctx context.Context, torrentURL, category string) error {
	return translateQBErr(a.qbClient().AddTorrentURL(ctx, torrentURL, category))
}

// AddTorrentFile adds a .torrent file under category.
func (a *QBAdapter) AddTorrentFile(ctx context.Context, filename string, data []byte, category string) error {
	return translateQBErr(a.qbClient().AddTorrentFile(ctx, filename, data, category))
}

// SettingsQBAdder is a QBAdder that builds a fresh QBClient from
// settings (qb_url / qb_username / qb_password) on every call, so
// a settings change applies without restart — the same pattern
// the qB archive monitor uses. The password only travels in the
// qB login request body; errors never contain it.
type SettingsQBAdder struct {
	Settings *store.Settings
}

func (a *SettingsQBAdder) client(ctx context.Context) *archive.QBClient {
	get := func(key string) string {
		if a.Settings == nil {
			return ""
		}
		v, _ := a.Settings.Get(ctx, key, "")
		return strings.TrimSpace(v)
	}
	return &archive.QBClient{
		BaseURL:  get("qb_url"),
		Username: get("qb_username"),
		Password: get("qb_password"),
	}
}

// Configured reports whether qb_url is set.
func (a *SettingsQBAdder) Configured(ctx context.Context) bool {
	return a.client(ctx).Configured()
}

func (a *SettingsQBAdder) AddTorrentURL(ctx context.Context, torrentURL, category string) error {
	return translateQBErr(a.client(ctx).AddTorrentURL(ctx, torrentURL, category))
}

func (a *SettingsQBAdder) AddTorrentFile(ctx context.Context, filename string, data []byte, category string) error {
	return translateQBErr(a.client(ctx).AddTorrentFile(ctx, filename, data, category))
}
