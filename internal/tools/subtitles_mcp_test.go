package tools

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSubtitleSearchPreviewMCPNoKey(t *testing.T) {
	var gotAuth, gotBody string
	mcp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization") + r.Header.Get("Api-Key")
		raw, _ := io.ReadAll(r.Body)
		gotBody = string(raw)
		fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":{"structuredContent":{"total_count":1,"results":[{"file_id":8536767,"language":"zh-CN","release":"BluRay-CMCT","download_count":49112,"files":[{"file_name":"The.Matrix.srt"}],"feature":{"title":"The Matrix"}}]}}}`)
	}))
	t.Cleanup(mcp.Close)
	h := newHarness(t, Options{OpenSubtitlesMCPURL: mcp.URL})
	// No API key, write gate closed: preview still works, no records.
	code, raw := h.do(t, "POST", "/api/subtitles/search-preview",
		`{"query":"The Matrix","languages":["zh-CN"]}`)
	if code != 200 {
		t.Fatalf("preview = %d %s", code, raw)
	}
	var resp struct {
		Total      int                 `json:"total"`
		Candidates []subtitleCandidate `json:"candidates"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil || resp.Total != 1 ||
		len(resp.Candidates) != 1 || resp.Candidates[0].FileID != "8536767" {
		t.Fatalf("resp = %s err=%v", raw, err)
	}
	if gotAuth != "" || !strings.Contains(gotBody, `"search_subtitles"`) {
		t.Fatalf("auth=%q body=%s", gotAuth, gotBody)
	}
	code, raw = h.do(t, "GET", "/api/subtitles/status", "")
	if code != 200 || !strings.Contains(string(raw), `"search_configured":true`) {
		t.Fatalf("status = %d %s", code, raw)
	}
}
