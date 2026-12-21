// Package ai is Tesea's AI assistant (batch 6): an OpenAI-compatible
// chat client with a strict tool whitelist.
//
// Configuration lives in settings: ai_base_url (e.g.
// https://api.openai.com/v1 or a local http://host:11434/v1),
// ai_model, and ai_api_key (secret, encrypted at rest, never echoed;
// may be empty for local endpoints that need no key).
//
// Tool safety model, mirroring the Python edition:
//   - Read tools run immediately. They are a fixed whitelist of
//     parameterized SELECTs; the model cannot reach settings,
//     secrets, file paths, or arbitrary SQL.
//   - Write tools never execute inside the chat loop. A write tool
//     call is validated, turned into a confirm card, and returned to
//     the UI. Only an explicit POST /api/ai/confirm from the logged
//     in admin executes it, once, within its expiry.
package ai

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/cpx8906115/Tesee/core/httpx"
	"github.com/cpx8906115/Tesee/internal/store"
)

// Setting keys (ai_api_key is stored as a secret).
const (
	KeyBaseURL = "ai_base_url"
	KeyModel   = "ai_model"
	KeyAPIKey  = "ai_api_key"
)

const (
	maxToolRounds   = 5
	maxHistory      = 20
	maxMessageChars = 8000
	confirmTTL      = 10 * time.Minute
)

// Options configures the service.
type Options struct {
	// HTTPClient overrides the upstream client (tests).
	HTTPClient *http.Client
	// ScanLibrary, when set, enables the propose_scan_library
	// confirm card. Wiring runs the scan asynchronously.
	ScanLibrary func(ctx context.Context, libraryID int64) error
	// Now is a test hook.
	Now func() time.Time
}

// Service is the AI assistant.
type Service struct {
	store    *store.Store
	settings *store.Settings
	client   *http.Client
	scan     func(ctx context.Context, libraryID int64) error
	now      func() time.Time

	mu      sync.Mutex
	pending map[string]*confirmCard
}

// New builds the assistant.
func New(st *store.Store, settings *store.Settings, opts Options) *Service {
	client := opts.HTTPClient
	if client == nil {
		client = httpx.NewClient(120 * time.Second)
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	return &Service{
		store: st, settings: settings, client: client,
		scan: opts.ScanLibrary, now: now,
		pending: map[string]*confirmCard{},
	}
}

// Config is the resolved upstream configuration (key never exposed).
type Config struct {
	BaseURL    string `json:"base_url"`
	Model      string `json:"model"`
	HasKey     bool   `json:"has_key"`
	Configured bool   `json:"configured"`
}

func (s *Service) config(ctx context.Context) (baseURL, model, key string, err error) {
	baseURL, err = s.settings.Get(ctx, KeyBaseURL, "")
	if err != nil {
		return "", "", "", err
	}
	model, err = s.settings.Get(ctx, KeyModel, "")
	if err != nil {
		return "", "", "", err
	}
	key, err = s.settings.Get(ctx, KeyAPIKey, "")
	if err != nil {
		return "", "", "", err
	}
	return strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		strings.TrimSpace(model), strings.TrimSpace(key), nil
}

// Status reports configuration without leaking the key.
func (s *Service) Status(ctx context.Context) (Config, error) {
	base, model, key, err := s.config(ctx)
	if err != nil {
		return Config{}, err
	}
	return Config{
		BaseURL: base, Model: model, HasKey: key != "",
		Configured: base != "" && model != "",
	}, nil
}

// ErrNotConfigured is returned when base URL or model is unset.
var ErrNotConfigured = errors.New("AI not configured: set ai_base_url and ai_model in settings")

// Message is one chat turn from the client.
type Message struct {
	Role    string `json:"role"` // user | assistant
	Content string `json:"content"`
}

// ToolTrace records one read-tool execution for UI transparency.
type ToolTrace struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail,omitempty"`
}

// Reply is the chat response: text, read-tool trace, and any confirm
// cards the model proposed (not executed).
type Reply struct {
	Content string        `json:"content"`
	Tools   []ToolTrace   `json:"tools,omitempty"`
	Cards   []ConfirmCard `json:"cards,omitempty"`
	Model   string        `json:"model"`
}

// --- OpenAI-compatible wire types --------------------------------------

type wireMessage struct {
	Role       string     `json:"role"`
	Content    string     `json:"content,omitempty"`
	ToolCalls  []toolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
}

type toolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type wireRequest struct {
	Model       string        `json:"model"`
	Messages    []wireMessage `json:"messages"`
	Tools       []toolDef     `json:"tools,omitempty"`
	Temperature *float64      `json:"temperature,omitempty"`
	MaxTokens   int           `json:"max_tokens,omitempty"`
}

type toolDef struct {
	Type     string `json:"type"`
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
	} `json:"function"`
}

type wireResponse struct {
	Choices []struct {
		Message wireMessage `json:"message"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

const systemPrompt = `你是 Tesea 媒体服务的管理助手。用中文简洁回答。
你只能通过提供的只读工具查询媒体库、订阅、签到与最近记录；不要编造库中数据，查不到就明说。
涉及写操作（暂停/恢复订阅、标记已看、扫描库）时调用对应的 propose_* 工具生成确认卡，不要声称已经执行；执行与否由管理员在界面上确认。`

// Chat runs one assistant turn: model call, whitelisted read tools,
// confirm-card proposals, bounded rounds.
func (s *Service) Chat(ctx context.Context, history []Message) (Reply, error) {
	base, model, key, err := s.config(ctx)
	if err != nil {
		return Reply{}, err
	}
	if base == "" || model == "" {
		return Reply{}, ErrNotConfigured
	}
	if len(history) == 0 {
		return Reply{}, errors.New("empty conversation")
	}
	if len(history) > maxHistory {
		history = history[len(history)-maxHistory:]
	}
	messages := []wireMessage{{Role: "system", Content: systemPrompt}}
	for _, m := range history {
		if m.Role != "user" && m.Role != "assistant" {
			return Reply{}, fmt.Errorf("invalid role %q", m.Role)
		}
		content := m.Content
		if len(content) > maxMessageChars {
			content = content[:maxMessageChars]
		}
		messages = append(messages, wireMessage{Role: m.Role, Content: content})
	}

	reply := Reply{Model: model}
	for round := 0; round < maxToolRounds; round++ {
		resp, err := s.callModel(ctx, base, model, key, messages)
		if err != nil {
			return Reply{}, err
		}
		if len(resp.Choices) == 0 {
			return Reply{}, errors.New("AI upstream returned no choices")
		}
		msg := resp.Choices[0].Message
		if len(msg.ToolCalls) == 0 {
			reply.Content = strings.TrimSpace(msg.Content)
			if reply.Content == "" && len(reply.Cards) > 0 {
				reply.Content = "已生成确认卡，确认后才会执行。"
			}
			return reply, nil
		}
		messages = append(messages, msg)
		for _, call := range msg.ToolCalls {
			result, trace, card := s.dispatchTool(ctx, call)
			reply.Tools = append(reply.Tools, trace)
			if card != nil {
				reply.Cards = append(reply.Cards, card.Public())
			}
			messages = append(messages, wireMessage{
				Role: "tool", ToolCallID: call.ID, Content: result,
			})
		}
	}
	// Rounds exhausted: one last call without tools for a summary.
	resp, err := s.callModelNoTools(ctx, base, model, key, messages)
	if err != nil {
		return Reply{}, err
	}
	if len(resp.Choices) > 0 {
		reply.Content = strings.TrimSpace(resp.Choices[0].Message.Content)
	}
	if reply.Content == "" {
		reply.Content = "工具调用轮次已达上限，请缩小问题范围。"
	}
	return reply, nil
}

func (s *Service) callModel(ctx context.Context, base, model, key string, messages []wireMessage) (wireResponse, error) {
	return s.doCall(ctx, base, model, key, wireRequest{
		Model: model, Messages: messages, Tools: s.toolDefs(),
	})
}

func (s *Service) callModelNoTools(ctx context.Context, base, model, key string, messages []wireMessage) (wireResponse, error) {
	return s.doCall(ctx, base, model, key, wireRequest{Model: model, Messages: messages})
}

func (s *Service) doCall(ctx context.Context, base, model, key string, req wireRequest) (wireResponse, error) {
	raw, err := json.Marshal(req)
	if err != nil {
		return wireResponse{}, err
	}
	url := base + "/chat/completions"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		return wireResponse{}, fmt.Errorf("ai_base_url: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if key != "" {
		httpReq.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := s.client.Do(httpReq)
	if err != nil {
		// Do not echo the URL query or key; host-level detail only.
		return wireResponse{}, fmt.Errorf("AI upstream unreachable: %w", unwrapURLError(err))
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return wireResponse{}, err
	}
	var parsed wireResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return wireResponse{}, fmt.Errorf("AI upstream returned non-JSON (HTTP %d)", resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		msg := ""
		if parsed.Error != nil {
			msg = parsed.Error.Message
		}
		if key != "" {
			msg = strings.ReplaceAll(msg, key, "***")
		}
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return wireResponse{}, fmt.Errorf("AI upstream HTTP %d: %s", resp.StatusCode, msg)
	}
	return parsed, nil
}

func unwrapURLError(err error) error {
	type unwrapper interface{ Unwrap() error }
	for {
		u, ok := err.(unwrapper)
		if !ok || u.Unwrap() == nil {
			return err
		}
		err = u.Unwrap()
	}
}

func randomID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
