// Package config loads process-level configuration from
// environment variables (TESEA_* prefix; defaults supplied by
// internal/config). Business settings (cloud-drive accounts,
// unlock gates, schedules, ...) live in the settings store, not
// here; this package only covers process-level wiring.
package config

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Config is the process-level configuration.
type Config struct {
	// DataDir holds the secret key and caches (images, snapshots).
	// The database itself lives in PostgreSQL, not here.
	DataDir string
	// DatabaseURL is the PostgreSQL DSN.
	DatabaseURL string
	// DBMaxConns caps the pgx connection pool.
	DBMaxConns int
	// AdminAddr is the listen address of the admin/web UI server.
	AdminAddr string
	// MediaAddr is the listen address of the Emby-compatible media server.
	MediaAddr string
	// WebAddr is the media web UI (:8320).
	WebAddr string
	// Media2Addr is the second Emby listener (:8340).
	Media2Addr string
	// LogLevel: debug, info, warn, error.
	LogLevel string
	// SecretKeyB64 optionally supplies the settings-encryption key
	// (base64, 32 bytes). When empty, a key file in DataDir is used.
	SecretKeyB64 string
	// CookieSecure marks session cookies Secure (enable behind HTTPS).
	CookieSecure bool
}

// Defaults are the per-app values Load starts from.
type Defaults struct {
	DatabaseURL string
	AdminAddr   string
	MediaAddr   string
	WebAddr     string
	Media2Addr  string
}

// Default is the single source of process defaults: Load
// starts from it and the app shim's Default() returns it, so
// the two cannot drift (healthcheck reads Default().AdminAddr
// and must agree with the listener Load configures).
func Default(d Defaults) Config {
	return Config{
		DataDir:     "./data",
		DatabaseURL: d.DatabaseURL,
		DBMaxConns:  10,
		AdminAddr:   d.AdminAddr,
		MediaAddr:   d.MediaAddr,
		WebAddr:     d.WebAddr,
		Media2Addr:  d.Media2Addr,
		LogLevel:    "info",
	}
}

// Load reads <PREFIX>_* environment variables over the defaults.
// Error messages name the prefixed variable, as before extraction.
func Load(prefix string, d Defaults) (Config, error) {
	c := Default(d)
	env := func(name string) string { return os.Getenv(prefix + "_" + name) }
	if v := env("DATA_DIR"); v != "" {
		c.DataDir = v
	}
	if v := env("DATABASE_URL"); v != "" {
		c.DatabaseURL = v
	}
	if v := env("DB_MAX_CONNS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 100 {
			return c, fmt.Errorf("%s_DB_MAX_CONNS %q: want 1-100", prefix, v)
		}
		c.DBMaxConns = n
	}
	if v := env("ADMIN_ADDR"); v != "" {
		c.AdminAddr = v
	}
	if v := env("MEDIA_ADDR"); v != "" {
		c.MediaAddr = v
	}
	if v := env("WEB_ADDR"); v != "" {
		c.WebAddr = v
	}
	if v := env("MEDIA2_ADDR"); v != "" {
		c.Media2Addr = v
	}
	if v := env("LOG_LEVEL"); v != "" {
		c.LogLevel = strings.ToLower(v)
	}
	c.SecretKeyB64 = env("SECRET_KEY")
	if v := env("COOKIE_SECURE"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return c, fmt.Errorf("%s_COOKIE_SECURE: %w", prefix, err)
		}
		c.CookieSecure = b
	}
	switch c.LogLevel {
	case "debug", "info", "warn", "error":
	default:
		return c, fmt.Errorf("%s_LOG_LEVEL %q: want debug/info/warn/error", prefix, c.LogLevel)
	}
	seen := map[string]bool{}
	for _, a := range []string{c.AdminAddr, c.MediaAddr, c.WebAddr, c.Media2Addr} {
		if a == "" {
			continue
		}
		if seen[a] {
			return c, fmt.Errorf("listen addresses must differ (duplicate %s)", a)
		}
		seen[a] = true
	}
	if err := validateDatabaseURL(prefix, c.DatabaseURL); err != nil {
		return c, err
	}
	return c, nil
}

// validateDatabaseURL checks the DSN shape without ever echoing it
// back (it contains a password).
func validateDatabaseURL(prefix, raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") || u.Host == "" {
		return fmt.Errorf("%s_DATABASE_URL: want postgres://user:pass@host:5432/dbname?sslmode=disable", prefix)
	}
	return nil
}

// RedactedDatabaseURL is the DSN safe for logs: scheme, user, host
// and database only — never the password or query string.
func (c Config) RedactedDatabaseURL() string {
	u, err := url.Parse(c.DatabaseURL)
	if err != nil {
		return "postgres://<invalid>"
	}
	user := ""
	if u.User != nil {
		user = u.User.Username() + "@"
	}
	return fmt.Sprintf("%s://%s%s%s", u.Scheme, user, u.Host, u.Path)
}

// SecretKeyPath is the auto-generated settings-encryption key file.
func (c Config) SecretKeyPath() string { return filepath.Join(c.DataDir, "secret.key") }
