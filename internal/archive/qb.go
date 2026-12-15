package archive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"sync"
	"time"
)

// QBError is a qBittorrent request failure. Messages never contain
// credentials.
type QBError struct{ Msg string }

func (e *QBError) Error() string { return e.Msg }

// ErrTorrentExists marks an add qBittorrent refused with HTTP 409
// because the torrent is already in the client. Callers treat it
// as success ("already"), never as a failure to retry.
var ErrTorrentExists = errors.New("archive: torrent already in qBittorrent")

// completedStates are qB states that imply the download finished
// (seeding / paused-after-complete / checking upload side).
var completedStates = map[string]bool{
	"uploading": true, "stalledUP": true, "queuedUP": true,
	"forcedUP": true, "pausedUP": true, "stoppedUP": true,
	"checkingUP": true,
}

// Torrent is one normalized qBittorrent task.
type Torrent struct {
	Hash        string  `json:"hash"`
	Name        string  `json:"name"`
	Progress    float64 `json:"progress"`
	State       string  `json:"state"`
	Category    string  `json:"category"`
	SavePath    string  `json:"save_path"`
	ContentPath string  `json:"content_path"`
	Size        int64   `json:"size"`
}

// Completed reports whether the download is done: progress 100% or a
// seeding-side state.
func (t Torrent) Completed() bool {
	return t.Progress >= 1.0 || completedStates[t.State]
}

// IsTesee reports whether the torrent carries the tesee category.
func (t Torrent) IsTesee() bool { return t.Category == TeseeCategory }

// Group buckets the state for list UIs: downloading / completed /
// paused / queued / error. Unknown states land in "error" so no task
// silently disappears.
func (t Torrent) Group() string {
	switch t.State {
	case "downloading", "stalledDL", "metaDL", "forcedDL":
		return "downloading"
	case "uploading", "stalledUP", "queuedUP", "forcedUP", "pausedUP", "stoppedUP":
		return "completed"
	case "pausedDL", "stoppedDL":
		return "paused"
	case "queuedDL", "checkingDL", "checkingUP", "checkingResumeData", "moving":
		return "queued"
	default:
		return "error"
	}
}

// QBClient is a qBittorrent WebUI API (/api/v2) client with cookie
// session login. Credentials come from settings via the caller and
// only ever travel in the login request body.
type QBClient struct {
	BaseURL  string
	Username string
	Password string
	// HTTPClient may be injected (tests); nil builds one with a
	// cookie jar and a 15s timeout.
	HTTPClient *http.Client

	http     *http.Client
	loggedIn bool
	// addMu serializes Add* calls: the login session state above
	// is not safe for concurrent adds on one client.
	addMu sync.Mutex
}

func (c *QBClient) client() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	if c.http == nil {
		jar, _ := cookiejar.New(nil)
		c.http = &http.Client{Jar: jar, Timeout: 15 * time.Second}
	}
	return c.http
}

func (c *QBClient) base() string { return strings.TrimRight(strings.TrimSpace(c.BaseURL), "/") }

// Configured reports whether a base URL is set.
func (c *QBClient) Configured() bool { return c.base() != "" }

func (c *QBClient) raw(ctx context.Context, method, path string, form url.Values) (int, []byte, error) {
	var body io.Reader
	contentType := ""
	if form != nil {
		body = strings.NewReader(form.Encode())
		contentType = "application/x-www-form-urlencoded"
	}
	return c.rawBody(ctx, method, path, contentType, body)
}

func (c *QBClient) rawBody(ctx context.Context, method, path, contentType string, body io.Reader) (int, []byte, error) {
	if !c.Configured() {
		return 0, nil, &QBError{"qBittorrent 地址未配置"}
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base()+path, body)
	if err != nil {
		return 0, nil, &QBError{"qBittorrent 网络请求失败"}
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	// qBittorrent rejects requests whose Referer/Origin host differs
	// from its own; sending the base as Referer keeps proxied setups
	// working.
	req.Header.Set("Referer", c.base())
	resp, err := c.client().Do(req)
	if err != nil {
		return 0, nil, &QBError{"qBittorrent 网络请求失败"}
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	return resp.StatusCode, data, nil
}

// Login establishes the session cookie. qBittorrent 4.x answers
// 200 "Ok.", 5.x answers 204 with an empty body; both are success.
// A 403 means the IP may be temporarily banned for failed logins.
func (c *QBClient) Login(ctx context.Context) error {
	if c.loggedIn {
		return nil
	}
	status, data, err := c.raw(ctx, http.MethodPost, "/api/v2/auth/login", url.Values{
		"username": {c.Username},
		"password": {c.Password},
	})
	if err != nil {
		return err
	}
	if status == http.StatusForbidden {
		return &QBError{"qBittorrent 登录被拒绝（IP 可能被临时封禁）"}
	}
	text := strings.TrimSpace(string(data))
	if status >= 400 || (text != "Ok." && text != "") {
		return &QBError{"qBittorrent 登录失败，请检查用户名/密码"}
	}
	c.loggedIn = true
	return nil
}

// call performs an authenticated request, re-logging in once if the
// session expired (403).
func (c *QBClient) call(ctx context.Context, method, path string, form url.Values) ([]byte, error) {
	if err := c.Login(ctx); err != nil {
		return nil, err
	}
	status, data, err := c.raw(ctx, method, path, form)
	if err != nil {
		return nil, err
	}
	if status == http.StatusForbidden {
		c.loggedIn = false
		if err := c.Login(ctx); err != nil {
			return nil, err
		}
		status, data, err = c.raw(ctx, method, path, form)
		if err != nil {
			return nil, err
		}
	}
	if status >= 400 {
		return nil, &QBError{fmt.Sprintf("qBittorrent 接口错误（HTTP %d）", status)}
	}
	return data, nil
}

// ListTorrents lists torrents, optionally filtered by category.
func (c *QBClient) ListTorrents(ctx context.Context, category string) ([]Torrent, error) {
	path := "/api/v2/torrents/info"
	if category != "" {
		path += "?category=" + url.QueryEscape(category)
	}
	data, err := c.call(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	var rows []Torrent
	if err := json.Unmarshal(data, &rows); err != nil {
		return nil, &QBError{"qBittorrent 返回了非 JSON 响应"}
	}
	if rows == nil {
		rows = []Torrent{}
	}
	return rows, nil
}

// ListTesee lists only Tesea-managed (tesee category) torrents — the
// archive monitor's working set.
func (c *QBClient) ListTesee(ctx context.Context) ([]Torrent, error) {
	return c.ListTorrents(ctx, TeseeCategory)
}

// GetTorrent returns one torrent by hash, or nil if absent.
func (c *QBClient) GetTorrent(ctx context.Context, hash string) (*Torrent, error) {
	rows, err := c.ListTorrents(ctx, "")
	if err != nil {
		return nil, err
	}
	for i := range rows {
		if rows[i].Hash == hash {
			return &rows[i], nil
		}
	}
	return nil, nil
}

// postRenamed handles the qB 5.x endpoint rename (pause→stop,
// resume→start; old names 404 on 5.x): try the new endpoint first,
// fall back to the 4.x name on 404.
func (c *QBClient) postRenamed(ctx context.Context, newPath, oldPath, hash string) error {
	form := url.Values{"hashes": {hash}}
	_, err := c.call(ctx, http.MethodPost, newPath, form)
	if err == nil {
		return nil
	}
	if qe, ok := err.(*QBError); ok && strings.Contains(qe.Msg, "HTTP 404") {
		_, err = c.call(ctx, http.MethodPost, oldPath, form)
		return err
	}
	return err
}

// Pause stops a torrent (5.x stop, 4.x pause fallback).
func (c *QBClient) Pause(ctx context.Context, hash string) error {
	return c.postRenamed(ctx, "/api/v2/torrents/stop", "/api/v2/torrents/pause", hash)
}

// Resume starts a torrent (5.x start, 4.x resume fallback).
func (c *QBClient) Resume(ctx context.Context, hash string) error {
	return c.postRenamed(ctx, "/api/v2/torrents/start", "/api/v2/torrents/resume", hash)
}

// Delete removes torrents; deleteFiles=false keeps downloaded data
// (the archive pipeline never deletes qB sources).
func (c *QBClient) Delete(ctx context.Context, hashes []string, deleteFiles bool) error {
	if len(hashes) == 0 {
		return nil
	}
	df := "false"
	if deleteFiles {
		df = "true"
	}
	_, err := c.call(ctx, http.MethodPost, "/api/v2/torrents/delete", url.Values{
		"hashes":      {strings.Join(hashes, "|")},
		"deleteFiles": {df},
	})
	return err
}

// Version returns the qBittorrent version string.
func (c *QBClient) Version(ctx context.Context) (string, error) {
	data, err := c.call(ctx, http.MethodGet, "/api/v2/app/version", nil)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

// add posts the multipart /torrents/add form; build is re-invoked
// on the re-login retry because request bodies are single-use.
// qBittorrent answers 200 "Ok." on success and 200 "Fails." when
// it refuses the torrent (invalid link/file), 409 when the
// torrent already exists (ErrTorrentExists) and 415 for an
// invalid .torrent file — the body check matters, a bare 200 is
// not success.
func (c *QBClient) add(ctx context.Context, build func() (string, io.Reader, error)) error {
	c.addMu.Lock()
	defer c.addMu.Unlock()
	for attempt := 0; attempt < 2; attempt++ {
		if err := c.Login(ctx); err != nil {
			return err
		}
		contentType, body, err := build()
		if err != nil {
			return err
		}
		status, data, err := c.rawBody(ctx, http.MethodPost,
			"/api/v2/torrents/add", contentType, body)
		if err != nil {
			return err
		}
		switch {
		case status == http.StatusConflict:
			return ErrTorrentExists
		case status == http.StatusForbidden && attempt == 0:
			c.loggedIn = false // session expired; re-login once
			continue
		case status == http.StatusUnsupportedMediaType:
			return &QBError{"qBittorrent 拒绝该种子（文件无效）"}
		case status >= 400:
			return &QBError{fmt.Sprintf("qBittorrent 接口错误（HTTP %d）", status)}
		case strings.TrimSpace(string(data)) == "Fails.":
			return &QBError{"qBittorrent 拒绝添加（链接无效或种子已存在）"}
		default:
			return nil
		}
	}
	return &QBError{"qBittorrent 登录失败，请检查用户名/密码"}
}

// AddTorrentURL adds a torrent by magnet/torrent URL under
// category (empty category = qBittorrent default; Tesea callers
// pass TeseeCategory). ErrTorrentExists means it was already there.
func (c *QBClient) AddTorrentURL(ctx context.Context, torrentURL, category string) error {
	return c.add(ctx, func() (string, io.Reader, error) {
		var buf bytes.Buffer
		w := multipart.NewWriter(&buf)
		_ = w.WriteField("urls", torrentURL)
		if category != "" {
			_ = w.WriteField("category", category)
		}
		if err := w.Close(); err != nil {
			return "", nil, err
		}
		return w.FormDataContentType(), &buf, nil
	})
}

// AddTorrentFile adds a .torrent file under category.
func (c *QBClient) AddTorrentFile(ctx context.Context, filename string, data []byte, category string) error {
	return c.add(ctx, func() (string, io.Reader, error) {
		var buf bytes.Buffer
		w := multipart.NewWriter(&buf)
		part, err := w.CreateFormFile("torrents", filename)
		if err != nil {
			return "", nil, err
		}
		if _, err := part.Write(data); err != nil {
			return "", nil, err
		}
		if category != "" {
			_ = w.WriteField("category", category)
		}
		if err := w.Close(); err != nil {
			return "", nil, err
		}
		return w.FormDataContentType(), &buf, nil
	})
}
