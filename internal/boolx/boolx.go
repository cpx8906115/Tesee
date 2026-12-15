// Package boolx re-exports teseecore/boolx.
//
// The implementation lives in the shared teseecore module
// (../teseecore relative to this repo) so Tesea and Teseo share
// one copy. This alias shim keeps existing boolx.* call sites
// unchanged; new code may import teseecore/boolx directly.
// Type aliases preserve identity (methods, interfaces, errors).
package boolx

import core "github.com/cpx8906115/teseecore/boolx"

var (
	Parse    = core.Parse
	ParseAny = core.ParseAny
)
