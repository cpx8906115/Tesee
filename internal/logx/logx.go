// Package logx re-exports core/logx (shared redacting logger).
package logx

import core "github.com/cpx8906115/Tesee/core/logx"

var (
	New     = core.New
	Redact  = core.Redact
	Recover = core.Recover
	Go      = core.Go
)
