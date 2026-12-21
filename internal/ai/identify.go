package ai

// AI-assisted archive identification: when the rule recognizer
// cannot match a file (typically an English release name whose
// TMDB entry carries a Chinese/original title, so title
// similarity stays under threshold), the model is asked to pick
// from the real TMDB candidates already searched, or to suggest
// alternative search titles. The model never invents an id: the
// caller validates the pick against the candidate list plus the
// same year/type vetoes the rule path uses, and only accepts at
// high confidence. Anything else stays unmatched.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/cpx8906115/Tesee/core/httpx"
	"github.com/cpx8906115/Tesee/internal/store"
)

// NewIdentifier builds an identify-only service (no store: the
// chat tools are unavailable on it). Configuration is read from
// settings on every call, like Chat.
func NewIdentifier(settings *store.Settings) *Service {
	return New(nil, settings, Options{
		// Local qwen cold starts can exceed 90s (2026-12-20
		// 攻壳机动队 AI fallback timed out); archive poll has a
		// 30-minute budget and verdicts cache per title.
		HTTPClient: httpx.NewClient(180 * time.Second),
	})
}

// IdentifyCandidate is one TMDB candidate offered to the model.
type IdentifyCandidate struct {
	ID            int64  `json:"tmdb_id"`
	Title         string `json:"title"`
	OriginalTitle string `json:"original_title,omitempty"`
	Year          int    `json:"year,omitempty"`
	MediaType     string `json:"media_type"`
	Overview      string `json:"overview,omitempty"`
}

// IdentifyRequest describes one unmatched file.
type IdentifyRequest struct {
	Filename    string
	ParsedTitle string
	Year        int
	IsEpisode   bool
	Season      int
	Episode     int
	Candidates  []IdentifyCandidate
}

// IdentifyResult is the model's verdict. TMDBID 0 means no pick;
// SearchTitles then carries alternative titles worth searching.
type IdentifyResult struct {
	TMDBID       int64    `json:"tmdb_id"`
	MediaType    string   `json:"media_type"`
	Confidence   float64  `json:"confidence"`
	SearchTitles []string `json:"search_titles"`
	Reason       string   `json:"reason"`
}

const identifySystemPrompt = `你是影视文件识别助手。文件名多为英文发布名，TMDB 候选的标题可能是中文译名或原名，同一作品的中英文名完全不同也正常（如 Stalker = 《潜行者》、Walnut Tree = 《胡桃树》、The Insect Woman = 《日本昆虫记》）。
重要：候选列表是拿解析标题在 TMDB 搜出来的，TMDB 本身已把这些候选与该英文名关联（英文名常是国际发行名/影展名，未必是中文名的直译）。所以「年份吻合 + 类型吻合 + 候选排在前面」本身就是强证据，不要因为中英文名对不上就拒绝。
任务：判断候选列表里哪一条就是这个文件对应的作品。
规则：
- 只能从候选列表里选，tmdb_id 必须来自候选；不要编造 id。
- 年份必须吻合（相差不超过 1 年；剧集的季播出年可晚于首播年）。年份明显不合的不要选。
- 文件是剧集（含 SxxExx）时只能选 tv；电影文件优先 movie。
- 年份与类型都吻合、且没有另一个同样吻合的候选时，confidence 给 0.85 以上；两个候选都同样吻合分不清时才给低分并 tmdb_id 填 0。
- 候选里确实没有对应作品（年份全不合）时 tmdb_id 填 0，并在 search_titles 给最多 3 个值得再搜的标题（中文译名、原名、英文名变体）。
只输出一个 JSON 对象，不要解释、不要 markdown、不要思考过程：
{"tmdb_id":0,"media_type":"movie","confidence":0.0,"search_titles":[],"reason":"一句话理由"}`

// Identify asks the configured model to pick a candidate (or
// suggest search titles) for one unmatched file.
func (s *Service) Identify(ctx context.Context, req IdentifyRequest) (IdentifyResult, error) {
	base, model, key, err := s.config(ctx)
	if err != nil {
		return IdentifyResult{}, err
	}
	if base == "" || model == "" {
		return IdentifyResult{}, ErrNotConfigured
	}
	var b strings.Builder
	fmt.Fprintf(&b, "文件名：%s\n解析标题：%s", req.Filename, req.ParsedTitle)
	if req.Year > 0 {
		fmt.Fprintf(&b, "\n年份：%d", req.Year)
	}
	if req.IsEpisode {
		fmt.Fprintf(&b, "\n类型：剧集 S%02dE%02d", req.Season, req.Episode)
	} else {
		b.WriteString("\n类型：电影（或整季包）")
	}
	if len(req.Candidates) == 0 {
		b.WriteString("\n候选列表：空（TMDB 按解析标题没搜到，请给 search_titles）")
	} else {
		raw, _ := json.Marshal(req.Candidates)
		fmt.Fprintf(&b, "\n候选列表（JSON）：%s", raw)
	}
	zero := 0.0
	messages := []wireMessage{
		{Role: "system", Content: identifySystemPrompt},
		// /no_think: qwen3 soft switch; a long think block can
		// eat the token budget before the JSON verdict.
		{Role: "user", Content: b.String() + "\n/no_think"},
	}
	for attempt := 0; attempt < 2; attempt++ {
		resp, err := s.doCall(ctx, base, model, key, wireRequest{
			Model: model, Messages: messages,
			Temperature: &zero, MaxTokens: 2048,
		})
		if err != nil {
			// One retry on transient upstream failure (timeout /
			// cold model): the second call usually lands warm.
			if attempt == 0 && ctx.Err() == nil {
				continue
			}
			return IdentifyResult{}, err
		}
		if len(resp.Choices) == 0 {
			return IdentifyResult{}, errors.New("AI upstream returned no choices")
		}
		res, perr := parseIdentifyResult(resp.Choices[0].Message.Content)
		if perr == nil {
			return res, nil
		}
		if attempt == 1 {
			return IdentifyResult{}, perr
		}
		messages = append(messages,
			wireMessage{Role: "assistant", Content: resp.Choices[0].Message.Content},
			wireMessage{Role: "user", Content: "只输出那个 JSON 对象，不要任何其他文字。/no_think"})
	}
	return IdentifyResult{}, errors.New("AI 识别回复不是 JSON")
}

// parseIdentifyResult extracts the JSON verdict, tolerating
// <think> blocks (qwen3) and markdown fences around it.
func parseIdentifyResult(content string) (IdentifyResult, error) {
	text := content
	for {
		start := strings.Index(text, "<think>")
		if start < 0 {
			break
		}
		end := strings.Index(text[start:], "</think>")
		if end < 0 {
			text = text[:start]
			break
		}
		text = text[:start] + text[start+end+len("</think>"):]
	}
	open := strings.Index(text, "{")
	close := strings.LastIndex(text, "}")
	if open < 0 || close <= open {
		return IdentifyResult{}, errors.New("AI 识别回复不是 JSON")
	}
	var res IdentifyResult
	if err := json.Unmarshal([]byte(text[open:close+1]), &res); err != nil {
		return IdentifyResult{}, fmt.Errorf("AI 识别回复解析失败：%w", err)
	}
	if res.Confidence < 0 {
		res.Confidence = 0
	}
	if res.Confidence > 1 {
		res.Confidence = 1
	}
	res.MediaType = strings.ToLower(strings.TrimSpace(res.MediaType))
	if len(res.SearchTitles) > 3 {
		res.SearchTitles = res.SearchTitles[:3]
	}
	if len([]rune(res.Reason)) > 120 {
		res.Reason = string([]rune(res.Reason)[:120])
	}
	return res, nil
}
