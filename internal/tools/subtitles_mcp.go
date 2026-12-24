package tools

// OpenSubtitles hosted MCP (https://mcp.opensubtitles.com/mcp,
// streamable HTTP / JSON-RPC): search_subtitles is free and
// works without login or an API key; download_subtitle uses
// one daily download on the configured account (free
// account 20/day, VIP more; own Api-Key alone counts as
// anonymous 5/day per IP; no credentials = login-required
// refusal, verified live 2026-12-23; hosted rate limit
// 120 requests/minute per client — verified 2026-12-23 from
// the official MCP docs). Credentials, when configured in
// settings, travel only as X-OpenSubtitles-* / Api-Key headers
// and are never logged or returned. Only the /mcp path is
// used (the legacy /message and /json paths sunset
// 2027-03-01).

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/cpx8906115/Tesee/core/httpx"
)

const openSubtitlesMCPURL = "https://mcp.opensubtitles.com/mcp"

type mcpSearchArgs struct {
	Query    string   `json:"query,omitempty"`
	Filename string   `json:"filename,omitempty"`
	TMDBID   int64    `json:"tmdb_id,omitempty"`
	Season   *int     `json:"season_number,omitempty"`
	Episode  *int     `json:"episode_number,omitempty"`
	Langs    []string `json:"languages,omitempty"`
	PerPage  int      `json:"per_page,omitempty"`
}

// mcpCall invokes one hosted MCP tool and returns its
// structuredContent plus any text content. isError results
// become errors carrying the upstream message (truncated).
func (s *Service) mcpCall(ctx context.Context, name string, args any) (json.RawMessage, string, error) {
	endpoint := s.opts.OpenSubtitlesMCPURL
	if endpoint == "" {
		endpoint = openSubtitlesMCPURL
	}
	client := s.opts.HTTPClient
	if client == nil {
		client = httpx.NewClient(30 * time.Second)
	}
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": name, "arguments": args},
	})
	if err != nil {
		return nil, "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("User-Agent", "Tesea v1.0")
	if u := s.setting(ctx, KeyOpenSubtitlesUser, ""); u != "" {
		req.Header.Set("X-OpenSubtitles-Username", u)
	}
	if pw := s.setting(ctx, KeyOpenSubtitlesPass, ""); pw != "" {
		req.Header.Set("X-OpenSubtitles-Password", pw)
	}
	if key := s.setting(ctx, KeyOpenSubtitlesAPIKey, ""); key != "" {
		req.Header.Set("Api-Key", key)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("OpenSubtitles MCP 网络请求失败")
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 12<<20))
	if err != nil || resp.StatusCode >= 400 {
		return nil, "", fmt.Errorf("OpenSubtitles MCP 请求失败（HTTP %d）", resp.StatusCode)
	}
	payload := raw
	if !bytes.HasPrefix(bytes.TrimSpace(raw), []byte("{")) {
		for _, line := range strings.Split(string(raw), "\n") {
			if strings.HasPrefix(line, "data:") {
				payload = []byte(strings.TrimSpace(strings.TrimPrefix(line, "data:")))
			}
		}
	}
	var rpc struct {
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
		Result struct {
			IsError           bool            `json:"isError"`
			StructuredContent json.RawMessage `json:"structuredContent"`
			Content           []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal(payload, &rpc); err != nil {
		return nil, "", fmt.Errorf("OpenSubtitles MCP 返回了非 JSON 响应")
	}
	var texts []string
	for _, c := range rpc.Result.Content {
		if c.Text != "" {
			texts = append(texts, c.Text)
		}
	}
	text := strings.Join(texts, "\n")
	if rpc.Error != nil {
		msg := rpc.Error.Message
		if msg == "" {
			msg = text
		}
		return nil, text, fmt.Errorf("OpenSubtitles MCP 失败：%s", truncate(msg, 300))
	}
	if rpc.Result.IsError {
		return nil, text, fmt.Errorf("OpenSubtitles MCP 失败：%s", truncate(text, 300))
	}
	return rpc.Result.StructuredContent, text, nil
}

func (s *Service) mcpSearch(ctx context.Context, args mcpSearchArgs) ([]subtitleCandidate, int, error) {
	if args.PerPage <= 0 || args.PerPage > 100 {
		args.PerPage = 20
	}
	structured, _, err := s.mcpCall(ctx, "search_subtitles", args)
	if err != nil {
		return nil, 0, err
	}
	var sc struct {
		TotalCount int `json:"total_count"`
		Results    []struct {
			FileID        *int64 `json:"file_id"`
			Language      string `json:"language"`
			Release       string `json:"release"`
			DownloadCount int    `json:"download_count"`
			Files         []struct {
				FileName string `json:"file_name"`
			} `json:"files"`
			Feature *struct {
				Title   string `json:"title"`
				Season  *int   `json:"season_number"`
				Episode *int   `json:"episode_number"`
			} `json:"feature"`
		} `json:"results"`
	}
	if err := json.Unmarshal(structured, &sc); err != nil {
		return nil, 0, fmt.Errorf("OpenSubtitles MCP 返回了非 JSON 响应")
	}
	out := []subtitleCandidate{}
	for _, r := range sc.Results {
		if r.FileID == nil {
			continue
		}
		c := subtitleCandidate{
			FileID: strconv.FormatInt(*r.FileID, 10), Language: r.Language,
			Release: r.Release, DownloadCount: r.DownloadCount,
		}
		if len(r.Files) > 0 {
			c.FileName = r.Files[0].FileName
		}
		if r.Feature != nil {
			c.FeatureTitle, c.Season, c.Episode = r.Feature.Title, r.Feature.Season, r.Feature.Episode
		}
		out = append(out, c)
	}
	return out, sc.TotalCount, nil
}

// mcpSearchForItem builds search args for a missing item the
// same way the preview does.
func (s *Service) mcpSearchForItem(ctx context.Context, it missingItem, wanted []string) ([]subtitleCandidate, error) {
	args := mcpSearchArgs{TMDBID: it.TMDBID, Season: it.Season, Episode: it.Episode, Langs: wanted}
	if args.TMDBID == 0 {
		args.Filename = filepath.Base(it.MediaPath)
		args.Query = it.SeriesTitle
		if args.Query == "" {
			args.Query = it.Title
		}
	}
	cands, _, err := s.mcpSearch(ctx, args)
	return cands, err
}

// mcpDownload downloads one subtitle via download_subtitle
// (one daily-quota unit). Content may come back inline or as
// a temporary link; quota info is returned for reporting.
func (s *Service) mcpDownload(ctx context.Context, cand subtitleCandidate) ([]byte, string, error) {
	fileID, err := strconv.ParseInt(cand.FileID, 10, 64)
	if err != nil {
		return nil, "", fmt.Errorf("字幕 file_id 无效")
	}
	structured, text, err := s.mcpCall(ctx, "download_subtitle", map[string]any{"file_id": fileID})
	if err != nil {
		low := strings.ToLower(err.Error() + " " + text)
		if strings.Contains(low, "login") || strings.Contains(low, "unauthorized") ||
			strings.Contains(low, "authentication") || strings.Contains(low, "quota") {
			return nil, "", fmt.Errorf("OpenSubtitles 下载需要账号登录或已达每日配额，请在设置填写 opensubtitles_username/password（%s）", truncate(text, 200))
		}
		return nil, "", err
	}
	var sc struct {
		Content string          `json:"content"`
		Link    string          `json:"link"`
		Format  string          `json:"format"`
		Quota   json.RawMessage `json:"quota"`
	}
	_ = json.Unmarshal(structured, &sc)
	quota := strings.TrimSpace(string(sc.Quota))
	if sc.Content != "" {
		return []byte(sc.Content), quota, nil
	}
	if sc.Link == "" {
		// Some deliveries put the text only in content blocks.
		if strings.Contains(text, "-->") {
			return []byte(text), quota, nil
		}
		return nil, quota, fmt.Errorf("OpenSubtitles 未返回字幕内容或下载链接")
	}
	client := s.opts.HTTPClient
	if client == nil {
		client = httpx.NewClient(30 * time.Second)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, sc.Link, nil)
	if err != nil {
		return nil, quota, fmt.Errorf("字幕文件下载失败")
	}
	req.Header.Set("User-Agent", "Tesea v1.0")
	resp, err := client.Do(req)
	if err != nil {
		return nil, quota, fmt.Errorf("字幕文件下载失败")
	}
	defer resp.Body.Close()
	content, err := io.ReadAll(io.LimitReader(resp.Body, maxSubtitleBytes+1))
	if err != nil || resp.StatusCode >= 400 || len(content) == 0 || len(content) > maxSubtitleBytes {
		return nil, quota, fmt.Errorf("字幕文件下载失败")
	}
	if bytes.Contains(bytes.ToLower(content[:min(len(content), 512)]), []byte("<html")) {
		return nil, quota, fmt.Errorf("字幕文件下载失败（返回了网页而非字幕）")
	}
	return content, quota, nil
}

// subtitleSearchPreview is the read-only MCP trial: by missing
// item_id, or ad-hoc query/filename/tmdb_id. No API key, no
// download, no records written.
func (s *Service) subtitleSearchPreview(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ItemID   int64    `json:"item_id"`
		Query    string   `json:"query"`
		Filename string   `json:"filename"`
		TMDBID   int64    `json:"tmdb_id"`
		Season   *int     `json:"season"`
		Episode  *int     `json:"episode"`
		Langs    []string `json:"languages"`
	}
	if !httpx.DecodeJSONOptional(w, r, &body) {
		return
	}
	ctx := r.Context()
	args := mcpSearchArgs{Query: strings.TrimSpace(body.Query),
		Filename: strings.TrimSpace(body.Filename), TMDBID: body.TMDBID,
		Season: body.Season, Episode: body.Episode, Langs: body.Langs}
	var target *missingItem
	if body.ItemID > 0 {
		_, missing, err := s.scanMissing(ctx)
		if err != nil {
			writeErr(w, 500, "缺字幕扫描失败")
			return
		}
		for i := range missing {
			if missing[i].ItemID == body.ItemID {
				target = &missing[i]
				break
			}
		}
		if target == nil {
			writeErr(w, 404, "条目不在缺字幕清单中")
			return
		}
		args.TMDBID, args.Season, args.Episode = target.TMDBID, target.Season, target.Episode
		if args.TMDBID == 0 {
			// No TMDB anchor: filename parsing is the MCP's
			// strongest signal, title as fallback query.
			args.Filename = filepath.Base(target.MediaPath)
			args.Query = target.SeriesTitle
			if args.Query == "" {
				args.Query = target.Title
			}
		}
	}
	if args.Query == "" && args.Filename == "" && args.TMDBID == 0 {
		writeErr(w, 400, "item_id / query / filename / tmdb_id 至少填一个")
		return
	}
	if len(args.Langs) == 0 {
		args.Langs = s.desiredLanguages(ctx)
	}
	cands, total, err := s.mcpSearch(ctx, args)
	if err != nil {
		writeErr(w, 502, err.Error())
		return
	}
	resp := map[string]any{
		"provider": "opensubtitles-mcp", "total": total,
		"candidates": cands, "download": "正式下载已接通（download_subtitle，1 次/集）",
	}
	if target != nil {
		if best := pickCandidate(cands, *target, s.desiredLanguages(ctx)); best != nil {
			resp["best"] = best
		}
	}
	httpx.WriteJSON(w, 200, resp)
}
