package logx

import (
	"errors"
	"log/slog"
	"strings"
	"testing"
)

func TestRedact(t *testing.T) {
	cases := []string{
		"login password=hunter2 ok",
		"cookie: session=abc123",
		"Authorization: Bearer abc.def-123",
		"bot 123456789:AAEabcdefghijklmnopqrstuvwxyz0123456789 failed",
		"api_key=sk-live-12345",
	}
	for _, c := range cases {
		out := Redact(c)
		for _, leak := range []string{"hunter2", "Bearer abc", "AAEabc", "sk-live"} {
			if strings.Contains(out, leak) {
				t.Errorf("Redact(%q) = %q, leaks %q", c, out, leak)
			}
		}
	}
	// Fast-path guards: bearer without ':'/'=' must still redact,
	// and trigger-free strings pass through untouched.
	if got := Redact("auth bearer abcdefghijklmnopqrstuvwxyz0123456789"); strings.Contains(got, "abcdefghij") {
		t.Errorf("bearer without separator leaked: %q", got)
	}
	if got := Redact("GET /api/media/items"); got != "GET /api/media/items" {
		t.Errorf("plain path mangled: %q", got)
	}
	if got := Redact("scan finished items=123"); got != "scan finished items=123" {
		t.Errorf("plain message mangled: %q", got)
	}
}

// err attributes are KindAny, not KindString: a TMDB url.Error
// with ?api_key= must still be redacted, incl. via With/group.
func TestRedactErrAttr(t *testing.T) {
	var buf strings.Builder
	_ = buf
	h := redactHandler{inner: slog.NewTextHandler(&buf, nil)}
	log := slog.New(h)
	log.Error("tmdb failed", "err", errors.New(
		`Get "https://api.themoviedb.org/3/search/movie?api_key=SECRETKEY&query=x": dial timeout`))
	log.With("err", errors.New("token=SECRETKEY")).Info("with")
	log.Info("group", slog.Group("g", slog.Any("err", errors.New("api_key=SECRETKEY"))))
	out := buf.String()
	if strings.Contains(out, "SECRETKEY") {
		t.Fatalf("err attr leaked secret: %s", out)
	}
	if !strings.Contains(out, "api_key=***") {
		t.Fatalf("expected redacted api_key in: %s", out)
	}
}

// Stage-3 B additions: DSN userinfo, JSON-ish and query forms,
// LogValuer smuggling, WithGroup nesting.
func TestRedactMoreForms(t *testing.T) {
	leaks := []struct{ in, secret string }{
		{"connect postgres://tesea:s3cret@db:5432/tesea failed", "s3cret"},
		{`{"password": "hunter2", "user": "a"}`, "hunter2"},
		{"GET /cb?access_token=tok123&x=1", "tok123"},
		{"refresh_token='rt-secret' rotated", "rt-secret"},
		{"Cookie: session=abc123", "abc123"},
	}
	for _, c := range leaks {
		if out := Redact(c.in); strings.Contains(out, c.secret) {
			t.Errorf("Redact(%q)=%q leaks %q", c.in, out, c.secret)
		}
	}
	if out := Redact("postgres://tesea:s3cret@db:5432/tesea"); out != "postgres://tesea:***@db:5432/tesea" {
		t.Errorf("userinfo redaction shape: %q", out)
	}
	// Non-secret userinfo-less URLs and plain text pass through.
	if out := Redact("GET https://example.com/a:b"); out != "GET https://example.com/a:b" {
		t.Errorf("plain URL mangled: %q", out)
	}
}

type secretValuer struct{}

func (secretValuer) LogValue() slog.Value { return slog.StringValue("token=valuer-secret") }

func TestRedactLogValuerAndGroup(t *testing.T) {
	var buf strings.Builder
	log := slog.New(redactHandler{inner: slog.NewTextHandler(&buf, nil)})
	log.Info("x", "v", secretValuer{})
	log.WithGroup("g").Info("y", "err", errors.New("api_key=group-secret"))
	out := buf.String()
	if strings.Contains(out, "valuer-secret") || strings.Contains(out, "group-secret") {
		t.Fatalf("valuer/group leaked: %s", out)
	}
}

func BenchmarkRedactPlain(b *testing.B) {
	for i := 0; i < b.N; i++ {
		_ = Redact("GET /api/media/items limit 60")
	}
}

func BenchmarkRedactSecret(b *testing.B) {
	for i := 0; i < b.N; i++ {
		_ = Redact("tmdb failed api_key=secret123 query=x")
	}
}

func FuzzRedact(f *testing.F) {
	f.Add("password=hunter2")
	f.Add("postgres://u:s3cret@h/db")
	f.Add("plain log line")
	f.Fuzz(func(t *testing.T, s string) {
		out := Redact(s) // must never panic
		// Idempotent: redacting twice changes nothing further.
		if Redact(out) != out {
			t.Fatalf("Redact not idempotent: %q -> %q -> %q", s, out, Redact(out))
		}
	})
}
