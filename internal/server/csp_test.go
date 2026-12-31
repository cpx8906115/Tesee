package server

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/cpx8906115/Tesee/core/httpx"
	"github.com/cpx8906115/Tesee/internal/auth"
)

// C per surface (8220 admin / 8240 Emby): the real handler
// constructors carry the CSP, including on /healthz.
func TestAdminAndEmbyHandlersCarryCSP(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	deps := Deps{Auth: auth.New(nil, false), Log: log}
	for name, h := range map[string]http.Handler{
		"admin:8220": AdminHandler(deps),
		"emby:8240":  MediaHandler(deps),
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", "/healthz", nil))
		if rec.Code != http.StatusOK {
			t.Errorf("%s /healthz status = %d", name, rec.Code)
		}
		if got := rec.Header().Get("Content-Security-Policy"); got != httpx.ContentSecurityPolicy {
			t.Errorf("%s CSP = %q", name, got)
		}
	}
}
