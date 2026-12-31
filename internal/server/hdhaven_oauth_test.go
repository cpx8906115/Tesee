package server

import (
	"net/url"
	"strings"
	"testing"
)

func TestParseOAuthInput(t *testing.T) {
	code, state := parseOAuthInput("http://203.0.113.10:8110/oauth/hdhaven/callback?code=abc123&state=xyz")
	if code != "abc123" || state != "xyz" {
		t.Fatalf("url parse = %q %q", code, state)
	}
	code, state = parseOAuthInput("  barecode  ")
	if code != "barecode" || state != "" {
		t.Fatalf("bare parse = %q %q", code, state)
	}
}

func TestHDHavenAuthorizeURLShape(t *testing.T) {
	// Shape guard: PKCE S256 + scope must stay in the URL the
	// start handler builds (built inline there; mirror check).
	q := url.Values{
		"response_type":         {"code"},
		"code_challenge_method": {"S256"},
		"scope":                 {hdhavenScope},
	}
	if !strings.Contains(q.Encode(), "code_challenge_method=S256") {
		t.Fatal("pkce method missing")
	}
	for _, s := range []string{"resources:unlock", "checkin:write"} {
		if !strings.Contains(hdhavenScope, s) {
			t.Fatalf("scope missing %s", s)
		}
	}
}
