package mediaweb

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/cpx8906115/Tesee/core/httpx"
	"github.com/cpx8906115/Tesee/internal/auth"
	"github.com/cpx8906115/Tesee/internal/mediaserver"
)

// C per surface (8320 media web / 8360 music): the real
// handler constructors carry the CSP, including on /healthz
// and on the HTML shells (inline theme boot must keep
// working under script-src 'unsafe-inline').
func TestWebAndMusicHandlersCarryCSP(t *testing.T) {
	deps := Deps{
		Version: "test",
		Auth:    auth.New(nil, false),
		Media:   &mediaserver.Service{},
		Log:     slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	for name, h := range map[string]http.Handler{
		"web:8320":   WebHandler(deps),
		"music:8360": MusicHandler(deps),
	} {
		for _, path := range []string{"/healthz", "/"} {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
			if rec.Code != http.StatusOK {
				t.Errorf("%s %s status = %d", name, path, rec.Code)
			}
			if got := rec.Header().Get("Content-Security-Policy"); got != httpx.ContentSecurityPolicy {
				t.Errorf("%s %s CSP = %q", name, path, got)
			}
		}
	}
}
