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

// Default returns this app's defaults (single app, four
// ports; compose overrides via the environment). Single
// source: core.Default over the defaults above.
func Default() Config { return core.Default(defaults) }

// Load reads TESEA_* configuration from the environment.
func Load() (Config, error) { return core.Load("TESEA", defaults) }
