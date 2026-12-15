// Package httpx re-exports teseecore/httpx.
//
// The implementation lives in the shared teseecore module
// (../teseecore relative to this repo) so Tesea and Teseo share
// one copy. This alias shim keeps existing httpx.* call sites
// unchanged; new code may import teseecore/httpx directly.
// Type aliases preserve identity (methods, interfaces, errors).
package httpx

import core "github.com/cpx8906115/teseecore/httpx"

var (
	DecodeJSON         = core.DecodeJSON
	DecodeJSONOptional = core.DecodeJSONOptional
	WriteJSON          = core.WriteJSON
)
