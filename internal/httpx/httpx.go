// Package httpx re-exports core/httpx.
//
// The implementation lives in the shared core module
// (../teseo relative to this repo) so Tesea and Teseo share
// one copy. This alias shim keeps existing httpx.* call sites
// unchanged; new code may import core/httpx directly.
// Type aliases preserve identity (methods, interfaces, errors).
package httpx

import core "github.com/cpx8906115/Tesee/core/httpx"

var (
	DecodeJSON         = core.DecodeJSON
	DecodeJSONOptional = core.DecodeJSONOptional
	WriteJSON          = core.WriteJSON
	Gzip               = core.Gzip
	Recover            = core.Recover
	SecurityHeaders    = core.SecurityHeaders
)
