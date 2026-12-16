// Package config is the tesea shim over core/config: env
// prefix TESEA_*, default DSN/ports for this app. Business settings
// live in the settings store, not here.
package config

import core "github.com/cpx8906115/Tesee/core/config"

// Config is the process-level configuration (core type alias).
type Config = core.Config

var defaults = core.Defaults{
	DatabaseURL: "postgres://tesea:tesea@127.0.0.1:5432/tesea?sslmode=disable",
	AdminAddr:   ":8220",
	MediaAddr:   ":8240",
	WebAddr:     ":8320",
	Media2Addr:  ":8340",
}

// Default returns this app's defaults (beside Tesee/Tesea/Teseo
// without port conflicts; compose overrides via the environment).
func Default() Config {
	return Config{
		DataDir:     "./data",
		DatabaseURL: defaults.DatabaseURL,
		DBMaxConns:  10,
		AdminAddr:   defaults.AdminAddr,
		MediaAddr:   defaults.MediaAddr,
		LogLevel:    "info",
	}
}

// Load reads TESEA_* configuration from the environment.
func Load() (Config, error) { return core.Load("TESEA", defaults) }
