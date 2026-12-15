// Package logx provides structured logging with secret redaction,
// mirroring Tesee's rule that tokens/cookies never reach the log.
// Shared by Tesea/Teseo (extracted 2026-12-15 stage-3 B; the two
// copies differed only in comments).
package logx

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"strings"
)

type redactPattern struct {
	re *regexp.Regexp
	// tmpl, when set, is the ReplaceAllString template;
	// otherwise the generic key=*** / *** rule applies.
	tmpl string
}

var redactPatterns = []redactPattern{
	// URL userinfo: postgres://user:pass@host (DSNs in errors)
	{regexp.MustCompile(`(://[^:/@\s]+:)[^@\s]+(@)`), "${1}***${2}"},
	// key=value / key: value for sensitive keys
	{regexp.MustCompile(`(?i)\b(password|passwd|pwd|token|cookie|secret|api[_-]?key|authorization|refresh_token|access_token)"?\s*[:=]\s*("[^"]*"|'[^']*'|\S+)`), ""},
	// Bearer tokens
	{regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._\-+/=]+`), ""},
	// Telegram bot tokens
	{regexp.MustCompile(`\b\d{6,}:[A-Za-z0-9_\-]{30,}\b`), ""},
}

// Redact masks secrets in a string. Exported for reuse in error paths.
func Redact(s string) string {
	// Fast path: every pattern needs a ':' or '=' (key=value, TG
	// token) or the word "bearer". Most log strings (methods,
	// paths, job names) have neither, so skip three regexp scans
	// per attribute on the hot logging path.
	if !strings.ContainsAny(s, "=:") && !containsFold(s, "bearer") {
		return s
	}
	for _, p := range redactPatterns {
		if p.tmpl != "" {
			s = p.re.ReplaceAllString(s, p.tmpl)
			continue
		}
		s = p.re.ReplaceAllStringFunc(s, func(m string) string {
			if i := strings.IndexAny(m, "=:"); i >= 0 && !strings.HasPrefix(strings.ToLower(m), "bearer") {
				return m[:i+1] + "***"
			}
			return "***"
		})
	}
	return s
}

// containsFold reports whether s contains sub, ASCII
// case-insensitively, without allocating a lowered copy.
func containsFold(s, sub string) bool {
	if len(sub) > len(s) {
		return false
	}
	for i := 0; i+len(sub) <= len(s); i++ {
		ok := true
		for j := 0; j < len(sub); j++ {
			c := s[i+j]
			if 'A' <= c && c <= 'Z' {
				c += 'a' - 'A'
			}
			if c != sub[j] {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

type redactHandler struct{ inner slog.Handler }

func (h redactHandler) Enabled(ctx context.Context, l slog.Level) bool {
	return h.inner.Enabled(ctx, l)
}

// redactAttr redacts one attribute recursively. The common leak
// was "err": slog stores error values as KindAny, not KindString,
// so a TMDB *url.Error carrying ?api_key=... sailed through the
// old string-only check straight into the log. Any values that
// are errors or strings are redacted; groups recurse; LogValuer
// values are resolved first so a valuer cannot smuggle a secret.
func redactAttr(a slog.Attr) slog.Attr {
	v := a.Value.Resolve()
	switch v.Kind() {
	case slog.KindString:
		a.Value = slog.StringValue(Redact(v.String()))
	case slog.KindGroup:
		attrs := v.Group()
		out := make([]slog.Attr, len(attrs))
		for i, ga := range attrs {
			out[i] = redactAttr(ga)
		}
		a.Value = slog.GroupValue(out...)
	case slog.KindAny:
		switch val := v.Any().(type) {
		case error:
			a.Value = slog.StringValue(Redact(val.Error()))
		case string:
			a.Value = slog.StringValue(Redact(val))
		case fmt.Stringer:
			a.Value = slog.StringValue(Redact(val.String()))
		}
	}
	return a
}

func (h redactHandler) Handle(ctx context.Context, r slog.Record) error {
	r.Message = Redact(r.Message)
	attrs := make([]slog.Attr, 0, r.NumAttrs())
	r.Attrs(func(a slog.Attr) bool {
		attrs = append(attrs, redactAttr(a))
		return true
	})
	nr := slog.NewRecord(r.Time, r.Level, r.Message, r.PC)
	nr.AddAttrs(attrs...)
	return h.inner.Handle(ctx, nr)
}

func (h redactHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	out := make([]slog.Attr, len(attrs))
	for i, a := range attrs {
		out[i] = redactAttr(a)
	}
	return redactHandler{h.inner.WithAttrs(out)}
}

func (h redactHandler) WithGroup(name string) slog.Handler {
	return redactHandler{h.inner.WithGroup(name)}
}

// New returns a redacting slog logger writing text to stderr.
func New(level string) *slog.Logger {
	var lv slog.Level
	switch level {
	case "debug":
		lv = slog.LevelDebug
	case "warn":
		lv = slog.LevelWarn
	case "error":
		lv = slog.LevelError
	default:
		lv = slog.LevelInfo
	}
	h := slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: lv})
	return slog.New(redactHandler{h})
}
