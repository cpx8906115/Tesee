// Package boolx re-exports core/boolx.
//
// The implementation lives in the shared core module
// (../teseo relative to this repo) so Tesea and Teseo share
// one copy. This alias shim keeps existing boolx.* call sites
// unchanged; new code may import core/boolx directly.
// Type aliases preserve identity (methods, interfaces, errors).
package boolx

import core "github.com/cpx8906115/Tesee/core/boolx"

var (
	Parse    = core.Parse
	ParseAny = core.ParseAny
)
