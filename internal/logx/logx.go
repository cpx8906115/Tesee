// Package logx re-exports teseecore/logx (shared redacting logger).
package logx

import core "github.com/cpx8906115/teseecore/logx"

var (
	New    = core.New
	Redact = core.Redact
)
