package tools

// OpenSubtitles hosted MCP (https://mcp.opensubtitles.com/mcp,
// streamable HTTP / JSON-RPC) search trial: search_subtitles is
// free and works without login or an API key (verified
// 2026-12-16). Only search is wired here; download still goes
// through the REST provider (API key + account quota), so a
// preview never consumes download quota.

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

func (s *Service) mcpSearch(ctx context.Context, args mcpSearchArgs) ([]subtitleCandidate, int, error) {
	if args.PerPage <= 0 || args.PerPage > 100 {
		args.PerPage = 20
	}
	endpoint := s.opts.OpenSubtitlesMCPURL
	if endpoint == "" {
		endpoint = openSubtitlesMCPURL
	}
	client := s.opts.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": "search_subtitles", "arguments": args},
	})
	if err != nil {
		return nil, 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("User-Agent", "Tesea v1.0")
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("OpenSubtitles MCP 网络请求失败")
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil || resp.StatusCode >= 400 {
		return nil, 0, fmt.Errorf("OpenSubtitles MCP 搜索失败（HTTP %d）", resp.StatusCode)
	}
	// Streamable HTTP may answer plain JSON or SSE data: lines.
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
			IsError           bool `json:"isError"`
			StructuredContent struct {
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
			} `json:"structuredContent"`
		} `json:"result"`
	}
	if err := json.Unmarshal(payload, &rpc); err != nil {
		return nil, 0, fmt.Errorf("OpenSubtitles MCP 返回了非 JSON 响应")
	}
	if rpc.Error != nil || rpc.Result.IsError {
		return nil, 0, fmt.Errorf("OpenSubtitles MCP 搜索失败")
	}
	var out []subtitleCandidate
	for _, r := range rpc.Result.StructuredContent.Results {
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
	if out == nil {
		out = []subtitleCandidate{}
	}
	return out, rpc.Result.StructuredContent.TotalCount, nil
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
		"candidates": cands, "download": "未下载（配额确认后再接）",
	}
	if target != nil {
		if best := pickCandidate(cands, *target, s.desiredLanguages(ctx)); best != nil {
			resp["best"] = best
		}
	}
	httpx.WriteJSON(w, 200, resp)
}
