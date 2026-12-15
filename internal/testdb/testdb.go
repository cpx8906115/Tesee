// Package testdb re-exports core/testdb (shared module,
// ../teseo). Kept as a shim so existing test imports and the
// TESEA_TEST_DATABASE_URL spelling keep working.
package testdb

import core "github.com/cpx8906115/Tesee/core/testdb"

// DSN creates a fresh throwaway PostgreSQL database for the test.
var DSN = core.DSN
